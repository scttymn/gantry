package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/scttymn/gantry/internal/pins"
)

func execCommand(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd
}

func appFlags() (fs *flag.FlagSet, local *bool) {
	fs = flagSet("app")
	local = fs.Bool("local", false, "on this machine, not in the app's container")
	return fs, local
}

func appCommand(command string) func(root string, args []string, out, errOut io.Writer) error {
	return func(root string, args []string, _, errOut io.Writer) error {
		if len(args) > 0 && helpFlag(args[0]) {
			return flag.ErrHelp
		}
		fs, local := appFlags()
		rest := []string{command}
		for _, a := range args {
			if name, ok := strings.CutPrefix(a, "--"); ok && fs.Lookup(name) != nil {
				if err := fs.Set(name, "true"); err != nil {
					return err
				}
				continue
			}
			rest = append(rest, a)
		}
		return runApp(root, rest, *local, errOut)
	}
}

func appLine(root string, args []string, local bool, errOut io.Writer) ([]string, error) {
	name, err := appBinary(root)
	if err != nil {
		return nil, err
	}
	run := append([]string{"go", "run", "./cmd/" + name}, args...)
	if local {
		goEnv, err := localGoEnv(root, os.Environ())
		if err != nil {
			return nil, err
		}
		return slices.Concat([]string{"env"}, goEnv, []string{"GANTRY_ENV=development"}, run), nil
	}
	if err := needHouston(errOut); err != nil {
		return nil, err
	}
	return append([]string{"houston", "exec"}, run...), nil
}

func runApp(root string, args []string, local bool, errOut io.Writer) error {
	line, err := appLine(root, args, local, errOut)
	if err != nil {
		return err
	}
	return exitError(runIn(root, line[0], line[1:]...))
}

var outputIn = func(dir, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Stdin, cmd.Stderr = dir, os.Stdin, os.Stderr
	return cmd.Output()
}

func houston(root string, args []string, errOut io.Writer) error {
	if err := needHouston(errOut); err != nil {
		return err
	}
	return exitError(runIn(root, "houston", args...))
}

func needHouston(errOut io.Writer) error {
	if _, err := lookPath("houston"); err != nil {
		fmt.Fprintln(errOut, "gantry runs apps with Houston, which isn't installed (or isn't on PATH).\n"+
			"Install it: https://github.com/scttymn/houston#install, then run this again.")
		return errExit(1)
	}
	return nil
}

var lookPath = exec.LookPath

func appBinary(root string) (string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "cmd"))
	if err != nil {
		return "", errors.New("no cmd/ here: run gantry at the app's root")
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) != 1 {
		return "", fmt.Errorf("cmd/ has %s: gantry runs the app's one command there", strings.Join(dirs, ", "))
	}
	return dirs[0], nil
}

type errExit int

func (e errExit) Error() string { return fmt.Sprintf("exit %d", int(e)) }

func exitError(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return errExit(exit.ExitCode())
	}
	return err
}

type goEnvValues struct {
	CGOFlags string `json:"CGO_CFLAGS"`
	GoFlags  string `json:"GOFLAGS"`
}

var readGoEnv = func(dir string, env []string) (goEnvValues, error) {
	cmd := exec.Command("go", "env", "-json", "GOFLAGS", "CGO_CFLAGS")
	cmd.Dir = dir
	if env == nil {
		env = []string{}
	}
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return goEnvValues{}, fmt.Errorf("go env: %w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		}
		return goEnvValues{}, fmt.Errorf("go env: %w", err)
	}
	var vals goEnvValues
	if err := json.Unmarshal(out, &vals); err != nil {
		return goEnvValues{}, fmt.Errorf("go env: %w", err)
	}
	return vals, nil
}

func localGoEnv(root string, base []string) ([]string, error) {
	vals, err := readGoEnv(root, base)
	if err != nil {
		return nil, err
	}
	return []string{
		"CGO_ENABLED=1",
		"CGO_CFLAGS=" + mergeCGOFlags(vals.CGOFlags),
		"GOFLAGS=" + mergeGoFlags(vals.GoFlags),
	}, nil
}

func mergeCGOFlags(existing string) string {
	existing = strings.TrimSpace(existing)
	if existing == "" {
		return pins.SQLiteCFlags
	}
	tokens := splitQuotedRaw(existing)
	have := make(map[string]bool, len(tokens))
	for _, tok := range tokens {
		have[tok.val] = true
	}
	var missing []string
	for _, f := range strings.Fields(pins.SQLiteCFlags) {
		if strings.HasPrefix(f, "-DSQLITE_") && !have[f] {
			missing = append(missing, f)
		}
	}
	if len(missing) == 0 {
		return existing
	}
	return existing + " " + strings.Join(missing, " ")
}

func mergeGoFlags(existing string) string {
	tokens := splitQuotedRaw(existing)
	var kept []string
	var tags []string
	addTags := func(v string) {
		for _, tag := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
			if !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
	}
	for i := 0; i < len(tokens); i++ {
		val := tokens[i].val
		switch {
		case strings.HasPrefix(val, "-tags="):
			addTags(strings.TrimPrefix(val, "-tags="))
		case strings.HasPrefix(val, "--tags="):
			addTags(strings.TrimPrefix(val, "--tags="))
		case val == "-tags" || val == "--tags":
			if i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1].val, "-") {
				i++
				addTags(tokens[i].val)
			}
		default:
			kept = append(kept, tokens[i].raw)
		}
	}
	addTags(pins.SQLiteTags)
	kept = append(kept, "-tags="+strings.Join(tags, ","))
	return strings.Join(kept, " ")
}

type quotedToken struct {
	raw string
	val string
}

func splitQuotedRaw(s string) []quotedToken {
	var out []quotedToken
	for len(s) > 0 {
		i := 0
		for i < len(s) && isASCIISpace(s[i]) {
			i++
		}
		s = s[i:]
		if len(s) == 0 {
			break
		}
		if s[0] == '"' || s[0] == '\'' {
			quote := s[0]
			end := strings.IndexByte(s[1:], quote)
			if end < 0 {
				out = append(out, quotedToken{raw: s, val: s})
				break
			}
			end++
			out = append(out, quotedToken{raw: s[:end+1], val: s[1:end]})
			s = s[end+1:]
			continue
		}
		end := 0
		for end < len(s) && !isASCIISpace(s[end]) {
			end++
		}
		out = append(out, quotedToken{raw: s[:end], val: s[:end]})
		s = s[end:]
	}
	return out
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

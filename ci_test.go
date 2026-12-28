package gantry_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/scttymn/gantry/internal/ciplan"
	"github.com/scttymn/gantry/internal/pins"
)

func TestBinCIRunsTheCIWorkflow(t *testing.T) {
	read := func(file string) string {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	workflow, script := read(".github/workflows/ci.yml"), read("bin/ci")
	names := func(text, re string) (found []string) {
		for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(text, -1) {
			found = append(found, m[1])
		}
		return found
	}
	steps := names(workflow, `(?m)^\s+- name: (.+)$`)
	ran := names(script, `(?m)^\s*step "(.+)"$`)
	if len(steps) == 0 || len(ran) == 0 {
		t.Fatalf("ci.yml has %d steps and bin/ci %d: neither should be none", len(steps), len(ran))
	}
	for _, s := range steps {
		if !slices.Contains(ran, s) {
			t.Errorf("ci.yml's step %q isn't in bin/ci: run it there too, as step %q", s, s)
		}
	}
	for _, s := range ran {
		if !slices.Contains(steps, s) {
			t.Errorf("bin/ci's step %q isn't one of ci.yml's", s)
		}
	}

	for what, re := range map[string]string{
		"tool version":           `go run ([\w.-]+(?:/[\w.-]+)+@v[\d.]+)`,
		"linker flags":           `-ldflags "[^"]+"`,
		"race detector":          `go test -race`,
		"bench module":           `GANTRY_DIR=\S+`,
		"modules tidied":         `for module in [^;]+; do`,
		"release tag":            `(?m)^\s+VERSION: (\S+)$`,
		"release target":         `--target release\b`,
		"new app probe":          `new probe --skip-houston`,
		"Houston's digests":      `houston-release --sha256`,
		"vulnerabilities' check": `jq -rs ('[^']+')`,
		"shellcheck's script":    `bin/shellcheck`,
		"TLA+ script":            `bin/tlc`,
		"ciplan command":         `./internal/ciplan/cmd/ciplan`,
		"ws's other systems":     `for goos in ([\w ]+); do`,
		"Autobahn's script":      `ws/internal/autobahn/run\.sh`,
		"JS tests":               `node --test assets/js/ws\.test\.mjs`,
	} {
		found := regexp.MustCompile(re).FindAllStringSubmatch(workflow, -1)
		if len(found) == 0 {
			t.Errorf("ci.yml has no %s any more (%s): take it out of TestBinCIRunsTheCIWorkflow", what, re)
		}
		for _, m := range found {
			want := m[len(m)-1]
			if !regexp.MustCompile(regexp.QuoteMeta(want) + `([^\w./-]|$)`).MatchString(script) {
				t.Errorf("ci.yml's %s %s isn't in bin/ci", what, want)
			}
		}
	}
}

const fakeDocker = `#!/bin/sh
echo "$*" >>"$FAKE_DOCKER_LOG"
case "$*" in *"${FAKE_FAIL:-no such call}"*) echo "=== RUN   TestBinCIStopsTheRest"; exit 1 ;; esac
case "$*" in *"${FAKE_HANG:-no such call}"*) exec sleep 60 ;; esac
case "$*" in *"${FAKE_STOP:-no such call}"*) for run in "$HOME"/.cache/gantry/runs/*; do kill -TERM "${run##*/}"; done; exec sleep 60 ;; esac
case "$*" in *internal/ciplan/cmd/ciplan*) cat "$FAKE_PLAN"; exit 0 ;; esac
case "$*" in *tlc2.TLC*)
	while [ "$1" != tlc ]; do shift; done
	shift 3
	for cfg; do
		read -r expect <"spec/$cfg"
		[ -z "${FAKE_TLC_PASSES:-}" ] || expect=pass
		echo "@@ start $cfg 1000000000"
		[ -z "${FAKE_TLC_SILENT:-}" ] || { echo "@@ end $cfg 255 1500000000"; continue; }
		case "$expect" in
		*violates*) echo "Error: Invariant ${expect##* } is violated."; echo "9 states generated, 5 distinct states found, 2 states left on queue."; echo "@@ end $cfg 12 1500000000" ;;
		*) echo "7 states generated, 5 distinct states found, 0 states left on queue."; echo "@@ end $cfg 0 1500000000" ;;
		esac
	done
	exit 0 ;;
esac
case "$1 $2" in
"ps -aq") echo "$FAKE_LEFT" ;;
"ps "*) exit "${FAKE_DOCKER_PS:-0}" ;;
"network create") exit "${FAKE_POSTGRES:-1}" ;;
"build "*) echo "built sha256:fake$$" >>"$FAKE_DOCKER_LOG"; echo "sha256:fake$$" ;;
esac
`

func writePlan(t *testing.T, p ciplan.Result) string {
	t.Helper()
	var b strings.Builder
	if err := ciplan.WriteShell(&b, p); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "plan.sh")
	if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

func binCI(t *testing.T, env []string, without ...string) (string, []string, error) {
	t.Helper()
	return binCIWith(t, []string{"--fast"}, append([]string{"FAKE_PLAN=" + writePlan(t, ciplan.FullPlan(nil, nil))}, env...), without...)
}

func binCIWith(t *testing.T, args, env []string, without ...string) (string, []string, error) {
	t.Helper()
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(home, "docker.log")
	stubs := map[string]string{
		"docker":    fakeDocker,
		"df":        "#!/bin/sh\nprintf 'Filesystem 1024-blocks Used Available Capacity Mounted\\nfake 1 1 %s 1%% /\\n' \"${FAKE_FREE_KB:-104857600}\"\n",
		"jq":        "#!/bin/sh\n",
		"du":        "#!/bin/sh\nprintf '%s\\t%s\\n' \"${FAKE_DU_KB:-0}\" \"$2\"\n",
		"git":       "#!/bin/sh\ncase \"$1\" in rev-parse) echo \"$PWD/.git\" ;; *) printf 'bin/ci\\0' ;; esac\n",
		"curl":      "#!/bin/sh\nwhile [ $# -gt 0 ]; do case \"$1\" in -o) : >\"$2\"; shift ;; esac; shift; done\n",
		"sha256sum": "#!/bin/sh\nprintf '" + pins.TLASHA256 + "  %s\\n' \"$1\"\n",
		"node":      "#!/bin/sh\necho \"node $*\" >>\"$FAKE_DOCKER_LOG\"\n",
	}
	for _, tool := range []string{"docker", "df", "git", "jq", "curl", "sha256sum", "node", "bash", "sh", "awk", "basename", "cat", "cut", "dirname", "du", "mkdir", "mktemp", "mv", "rm", "seq", "sleep", "timeout", "tr", "uname"} {
		if slices.Contains(without, tool) {
			continue
		}
		dst := filepath.Join(bin, tool)
		if stub, ok := stubs[tool]; ok {
			if err := os.WriteFile(dst, []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		src, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s here to run bin/ci with", tool)
		}
		if err := os.Symlink(src, dst); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bin/ci", args...)
	cmd.Env = append([]string{"PATH=" + bin, "HOME=" + home, "FAKE_DOCKER_LOG=" + log}, env...)
	out, err := cmd.CombinedOutput()
	calls, _ := os.ReadFile(log)
	return string(out), strings.Split(strings.TrimSpace(string(calls)), "\n"), err
}

func TestCIRepeatsNoPush(t *testing.T) {
	raw, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("bin/ci")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Env  map[string]string
		Jobs map[string]struct {
			Steps []struct{ Name, If string }
		}
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	if got, want := workflow.Env["CHECKED"], "${{ github.event.pull_request.user.login == github.repository_owner }}"; got != want {
		t.Errorf("CHECKED is %q, want %q: only the owner pushes through the hook", got, want)
	}
	pushed, slow, ok := strings.Cut(string(script), "\nrace() {")
	if !ok {
		t.Fatal("bin/ci has no race(), the first step --fast leaves out")
	}
	seen := 0
	for name, job := range workflow.Jobs {
		for _, s := range job.Steps {
			if s.Name == "" || s.Name == "Plan" || s.Name == "Postgres" {
				continue
			}
			step := `step "` + s.Name + `"`
			repeats, skipped := strings.Contains(pushed, step), strings.HasPrefix(s.If, "env.CHECKED != 'true' && ")
			if repeats == strings.Contains(slow, step) {
				t.Errorf("job %s's step %q: bin/ci has it on both sides of --fast, or neither", name, s.Name)
			}
			if repeats != skipped {
				t.Errorf("job %s's step %q: bin/ci --fast runs it is %v, and skipped on a checked push is %v", name, s.Name, repeats, skipped)
			}
			seen++
		}
	}
	if seen == 0 {
		t.Fatal("ci.yml has no steps")
	}
}

func TestBinCIRunsCIPlansPlan(t *testing.T) {
	plan := writePlan(t, ciplan.Result{
		NeedVet:      true,
		Packages:     []string{"./a"},
		LintPackages: []string{"./a"},
		Runs:         []ciplan.Run{{Package: "./b", Pattern: "^Bee$"}},
		FuzzTargets:  []ciplan.FuzzTarget{{Package: "./a", Name: "^FuzzA$"}},
	})
	for name, c := range map[string]struct {
		args  []string
		plans string
	}{
		"bin/ci":                {[]string{"--fast"}, "ciplan -full -format sh"},
		"bin/ci --changed":      {[]string{"--fast", "--changed"}, "ciplan -base origin/main -worktree -format sh"},
		"bin/ci --changed BASE": {[]string{"--fast", "--changed", "abc123"}, "ciplan -base abc123 -worktree -format sh"},
	} {
		t.Run(name, func(t *testing.T) {
			out, calls, err := binCIWith(t, c.args, []string{"FAKE_PLAN=" + plan})
			if err != nil {
				t.Fatalf("bin/ci: %v\n%s", err, out)
			}
			if len(called(calls, c.plans)) != 1 {
				t.Errorf("bin/ci didn't plan with %q: %q", c.plans, calls)
			}
			for _, want := range []string{"go test -ldflags -linkmode external -extldflags -static ./a", "go test -run ^Bee$ ./b", "go test -run=^$ -fuzz=^FuzzA$ -fuzztime=1s ./a", "go vet ./a"} {
				if len(called(calls, want)) == 0 {
					t.Errorf("bin/ci didn't run the plan's %q:\n%s", want, out)
				}
			}
			for _, never := range []string{"go test ./...", "FuzzSignVerify", "go mod tidy", "govulncheck", "node --test"} {
				if got := called(calls, never); len(got) > 0 {
					t.Errorf("bin/ci ran %q, which the plan hasn't: %q", never, got)
				}
			}
		})
	}

	t.Run("JS tests when NeedJS is set", func(t *testing.T) {
		jsPlan := writePlan(t, ciplan.Result{NeedJS: true})
		out, calls, err := binCIWith(t, []string{"--fast", "--changed"}, []string{"FAKE_PLAN=" + jsPlan})
		if err != nil {
			t.Fatalf("bin/ci: %v\n%s", err, out)
		}
		if len(called(calls, "node --test assets/js/ws.test.mjs")) != 1 {
			t.Errorf("bin/ci didn't run JS tests: %q\n%s", calls, out)
		}
	})
}

func TestBinCIStopsWithoutAPlan(t *testing.T) {
	for name, env := range map[string][]string{
		"ciplan fails":          {"FAKE_FAIL=internal/ciplan/cmd/ciplan"},
		"ciplan prints nothing": {"FAKE_PLAN=" + os.DevNull},
	} {
		t.Run(name, func(t *testing.T) {
			out, calls, err := binCIWith(t, []string{"--fast", "--changed"}, env)
			if err == nil || len(called(calls, "go test")) > 0 {
				t.Errorf("bin/ci without a plan: err %v, tests %q\n%s", err, called(calls, "go test"), out)
			}
		})
	}
}

func TestCIPlansInEveryJob(t *testing.T) {
	raw, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	type step struct {
		Name, ID, Run, Shell, Uses string
		If                         *string
		Env                        map[string]string
		With                       map[string]any
		ContinueOnError            any `yaml:"continue-on-error"`
	}
	type ciJob struct {
		Name            string            `yaml:"name"`
		RunsOn          string            `yaml:"runs-on"`
		TimeoutMinutes  int               `yaml:"timeout-minutes"`
		Needs           any               `yaml:"needs"`
		If              string            `yaml:"if"`
		ContinueOnError any               `yaml:"continue-on-error"`
		Outputs         map[string]string `yaml:"outputs"`
		Steps           []step            `yaml:"steps"`
	}
	var workflow struct {
		Jobs map[string]ciJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	if len(workflow.Jobs) == 0 {
		t.Fatal("ci.yml has no jobs")
	}

	stripExpr := func(s string) string {
		s = strings.TrimSpace(s)
		if inner, ok := strings.CutPrefix(s, "${{"); ok {
			if inner, ok := strings.CutSuffix(inner, "}}"); ok {
				return strings.TrimSpace(inner)
			}
		}
		return s
	}
	needsList := func(raw any) []string {
		switch v := raw.(type) {
		case nil:
			return nil
		case string:
			return []string{v}
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				if s, ok := item.(string); ok {
					out = append(out, s)
				}
			}
			return out
		default:
			return []string{"<invalid>"}
		}
	}
	stepIf := func(s step) string {
		if s.If == nil {
			return ""
		}
		return *s.If
	}
	stepUsesPlan := func(s step) bool {
		if strings.Contains(stepIf(s), "steps.plan.") || strings.Contains(s.Run, "steps.plan.") {
			return true
		}
		for _, v := range s.Env {
			if strings.Contains(v, "steps.plan.") {
				return true
			}
		}
		return false
	}
	hasContinueOnError := func(v any) bool {
		if v == nil {
			return false
		}
		b, ok := v.(bool)
		return !ok || b
	}
	const wantPlanBase = `${{ github.event_name == 'pull_request' && format('origin/{0}', github.base_ref) || '' }}`
	planResultExpr := regexp.MustCompile(`\$\{\{\s*needs\.plan\.result\s*\}\}`)
	fakeGoBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeGoBin, "go"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >\"$FAKE_GO_ARGS\"\nprintf 'need_ws=true\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	checkPlanStep := func(name string, steps []step) int {
		plan := slices.IndexFunc(steps, func(s step) bool { return s.ID == "plan" })
		if plan < 0 {
			t.Errorf("job %s has no step with id plan", name)
			return -1
		}
		p := steps[plan]
		if p.Name != "Plan" || p.Shell != "bash" || !strings.Contains(p.Run, "./internal/ciplan/cmd/ciplan") {
			t.Errorf("job %s's plan step: name %q, shell %q; want Plan, bash (-o pipefail), running ciplan", name, p.Name, p.Shell)
		}
		if p.If != nil {
			t.Errorf("job %s's plan step sets if %q: planning must not be conditional", name, *p.If)
		}
		if hasContinueOnError(p.ContinueOnError) {
			t.Errorf("job %s's plan step sets continue-on-error: a planning failure must fail the job", name)
		}
		if got := p.Env["BASE"]; got != wantPlanBase {
			t.Errorf("job %s's plan step env BASE is %q, want %q", name, got, wantPlanBase)
		}
		if !strings.Contains(p.Run, `-base "$BASE"`) || !strings.Contains(p.Run, "-full") {
			t.Errorf("job %s's plan step must include both -base \"$BASE\" and -full branches:\n%s", name, p.Run)
		}
		if p.Shell == "bash" {
			for _, c := range []struct {
				base string
				full bool
			}{
				{base: "origin/main", full: false},
				{base: "", full: true},
			} {
				dir := t.TempDir()
				argsFile := filepath.Join(dir, "go.args")
				ghOut := filepath.Join(dir, "github_output")
				cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", p.Run)
				cmd.Dir = dir
				cmd.Env = []string{
					"PATH=" + fakeGoBin + string(os.PathListSeparator) + os.Getenv("PATH"),
					"RUNNER_TEMP=" + dir,
					"GITHUB_OUTPUT=" + ghOut,
					"FAKE_GO_ARGS=" + argsFile,
					"BASE=" + c.base,
				}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Errorf("job %s's plan step with BASE=%q failed: %v\n%s", name, c.base, err, out)
					continue
				}
				rawArgs, err := os.ReadFile(argsFile)
				if err != nil {
					t.Errorf("job %s's plan step with BASE=%q did not invoke go: %v", name, c.base, err)
					continue
				}
				gotArgs := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
				hasBase := false
				for i := 0; i+1 < len(gotArgs); i++ {
					if gotArgs[i] == "-base" && gotArgs[i+1] == c.base {
						hasBase = true
					}
				}
				hasFull := slices.Contains(gotArgs, "-full")
				if !slices.Contains(gotArgs, "./internal/ciplan/cmd/ciplan") {
					t.Errorf("job %s's plan step with BASE=%q ran %q, want ./internal/ciplan/cmd/ciplan", name, c.base, gotArgs)
				}
				if c.full && (!hasFull || slices.Contains(gotArgs, "-base")) {
					t.Errorf("job %s's plan step with empty BASE ran %q, want -full without -base", name, gotArgs)
				}
				if !c.full && (!hasBase || hasFull) {
					t.Errorf("job %s's plan step with BASE=%q ran %q, want -base %q without -full", name, c.base, gotArgs, c.base)
				}
				outBytes, err := os.ReadFile(ghOut)
				if err != nil || !strings.Contains(string(outBytes), "need_ws=true") {
					t.Errorf("job %s's plan step with BASE=%q did not write plan outputs to GITHUB_OUTPUT", name, c.base)
				}
			}
		}
		for i, s := range steps {
			if i != plan && (s.ID == "plan" || s.Name == "Plan") {
				t.Errorf("job %s has a second plan step %q", name, s.Name)
			}
			if i < plan && stepUsesPlan(s) {
				t.Errorf("job %s's step %q reads the plan before it's made", name, s.Name)
			}
			if strings.Contains(s.Run, "GITHUB_OUTPUT") && strings.Contains(s.Run, "|") {
				t.Errorf("job %s's step %q pipes into its outputs: a pipe's status is its last command's", name, s.Name)
			}
		}
		return plan
	}
	failsUnlessPlanSucceeded := func(s step) bool {
		if stripExpr(stepIf(s)) != "needs.plan.result != 'success'" {
			return false
		}
		if s.Uses != "" || strings.TrimSpace(s.Run) == "" || hasContinueOnError(s.ContinueOnError) {
			return false
		}
		var shell string
		var args []string
		switch s.Shell {
		case "", "bash":
			shell, args = "bash", []string{"--noprofile", "--norc", "-eo", "pipefail", "-c"}
		case "sh":
			shell, args = "sh", []string{"-e", "-c"}
		default:
			return false
		}
		dir := t.TempDir()
		for _, result := range []string{"failure", "cancelled", "skipped"} {
			script := planResultExpr.ReplaceAllString(s.Run, result)
			cmd := exec.Command(shell, append(slices.Clone(args), script)...)
			cmd.Dir = dir
			env := []string{"PATH=" + os.Getenv("PATH")}
			for k, v := range s.Env {
				env = append(env, k+"="+planResultExpr.ReplaceAllString(v, result))
			}
			cmd.Env = env
			var exitErr *exec.ExitError
			if err := cmd.Run(); !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				return false
			}
		}
		return true
	}

	for name, job := range workflow.Jobs {
		if strings.TrimSpace(job.Name) != "" {
			t.Errorf("job %s sets name %q: omit job-level name so the check name stays %q", name, job.Name, name)
		}
	}

	planJob, ok := workflow.Jobs["plan"]
	if !ok {
		t.Errorf("ci.yml has no plan job")
	} else {
		if planJob.RunsOn != "ubuntu-24.04" {
			t.Errorf("job plan runs-on %q, want ubuntu-24.04", planJob.RunsOn)
		}
		if planJob.Needs != nil || strings.TrimSpace(planJob.If) != "" {
			t.Errorf("job plan has needs %v or if %q: plan must never be skipped", planJob.Needs, planJob.If)
		}
		if hasContinueOnError(planJob.ContinueOnError) {
			t.Errorf("job plan sets continue-on-error: plan failures must not appear as success")
		}
		planIdx := checkPlanStep("plan", planJob.Steps)
		checkoutIdx := slices.IndexFunc(planJob.Steps, func(s step) bool {
			if !strings.HasPrefix(s.Uses, "actions/checkout@") {
				return false
			}
			depth, ok := s.With["fetch-depth"]
			return ok && (depth == 0 || depth == "0")
		})
		if checkoutIdx < 0 || (planIdx >= 0 && checkoutIdx >= planIdx) {
			t.Errorf("job plan must check out with fetch-depth: 0 before running ciplan")
		}
		if strings.TrimSpace(planJob.Outputs["need_ws"]) != "${{ steps.plan.outputs.need_ws }}" {
			t.Errorf("job plan output need_ws is %q, want ${{ steps.plan.outputs.need_ws }}", planJob.Outputs["need_ws"])
		}
	}

	gatedWS := map[string]struct {
		runsOn     string
		minTimeout int
	}{
		"autobahn": {runsOn: "ubuntu-24.04", minTimeout: 30},
	}
	for name, want := range gatedWS {
		job, ok := workflow.Jobs[name]
		if !ok {
			t.Errorf("ci.yml has no %s job", name)
			continue
		}
		if got := needsList(job.Needs); !slices.Equal(got, []string{"plan"}) {
			t.Errorf("job %s needs %v, want [plan]", name, got)
		}
		if got := stripExpr(job.If); got != "needs.plan.outputs.need_ws == 'true'" {
			t.Errorf("job %s if is %q, want needs.plan.outputs.need_ws == 'true'", name, job.If)
		}
		if job.RunsOn != want.runsOn {
			t.Errorf("job %s runs-on %q, want %q", name, job.RunsOn, want.runsOn)
		}
		if job.TimeoutMinutes < want.minTimeout {
			t.Errorf("job %s timeout-minutes is %d, want >= %d", name, job.TimeoutMinutes, want.minTimeout)
		}
		for _, s := range job.Steps {
			if s.ID == "plan" || s.Name == "Plan" {
				t.Errorf("job %s has its own plan step; it should rely on the plan job", name)
			}
			if stepUsesPlan(s) {
				t.Errorf("job %s step %q references steps.plan after removing its plan step", name, s.Name)
			}
			if name == "autobahn" && strings.HasPrefix(s.Uses, "actions/upload-artifact@") {
				if got := stripExpr(stepIf(s)); got != "failure()" {
					t.Errorf("job autobahn upload step if is %q, want failure()", stepIf(s))
				}
			}
		}
	}

	required := []string{"test", "check", "release-build"}
	for _, name := range required {
		job, ok := workflow.Jobs[name]
		if !ok {
			t.Errorf("ci.yml has no required job %s", name)
			continue
		}
		if !slices.Contains(needsList(job.Needs), "plan") {
			t.Errorf("required job %s must need plan so a plan failure fails it", name)
		}
	}

	const wantRequiredIf = "!cancelled() || needs.plan.result != 'success'"
	for name, job := range workflow.Jobs {
		if name == "plan" {
			continue
		}
		if _, gated := gatedWS[name]; gated {
			continue
		}
		if hasContinueOnError(job.ContinueOnError) {
			t.Errorf("job %s sets continue-on-error: a required job must not swallow failures", name)
		}
		planIdx := checkPlanStep(name, job.Steps)
		needs := needsList(job.Needs)
		if len(needs) == 0 {
			if strings.TrimSpace(job.If) != "" {
				t.Errorf("job %s has if %q without gating approval: a skipped required check passes", name, job.If)
			}
			continue
		}
		if !slices.Equal(needs, []string{"plan"}) {
			t.Errorf("job %s needs %v: only plan may be needed so no other failure skips it", name, needs)
		}
		if got := stripExpr(job.If); got != wantRequiredIf {
			t.Errorf("job %s needs plan with if %q: must be ${{ %s }} so superseded runs cancel once plan succeeds while a failed or cancelled plan does not skip it", name, job.If, wantRequiredIf)
		}
		guardIdx := slices.IndexFunc(job.Steps, failsUnlessPlanSucceeded)
		if guardIdx < 0 || (planIdx >= 0 && guardIdx >= planIdx) {
			t.Errorf("job %s needs plan without an early step that fails unless needs.plan.result == 'success'", name)
		}
	}
}

func called(calls []string, part string) (found []string) {
	for _, c := range calls {
		if strings.Contains(c, part) {
			found = append(found, c)
		}
	}
	return found
}

func TestBinCIPostgres(t *testing.T) {
	t.Run("a throwaway one, removed after a failure too", func(t *testing.T) {
		out, calls, err := binCI(t, []string{"FAKE_POSTGRES=0", "FAKE_FAIL=go test -ldflags"})
		if err == nil {
			t.Fatalf("bin/ci passed with its tests failing:\n%s", out)
		}
		tests := called(calls, "go test -ldflags")
		if len(tests) == 0 {
			t.Fatalf("bin/ci ran no tests:\n%s", out)
		}
		for _, c := range tests {
			if !strings.Contains(c, "GANTRY_TEST_POSTGRES_URL=postgres://") {
				t.Errorf("a test ran without the throwaway Postgres: docker %s", c)
			}
		}
		if len(called(calls, "rm -f gantry-ci-pg-")) == 0 || len(called(calls, "network rm gantry-ci-")) == 0 {
			t.Errorf("bin/ci left its Postgres or its network: %q", calls)
		}
	})
	t.Run("none: the tests skip, even with CI set", func(t *testing.T) {
		out, calls, err := binCI(t, []string{"CI=true"})
		if err != nil {
			t.Fatalf("bin/ci failed without a Postgres: %v\n%s", err, out)
		}
		if !strings.Contains(out, "NO POSTGRES") {
			t.Errorf("bin/ci didn't say it has no Postgres:\n%s", out)
		}
		for _, c := range called(calls, "go test") {
			if !strings.Contains(c, " CI= ") {
				t.Errorf("a test without Postgres ran with CI set, so it fails rather than skips: docker %s", c)
			}
		}
	})
	t.Run("none, in GitHub Actions: a failure", func(t *testing.T) {
		out, calls, err := binCI(t, []string{"CI=true", "GITHUB_ACTIONS=true"})
		if err == nil || len(called(calls, "go test")) > 0 {
			t.Errorf("bin/ci in GitHub Actions without a Postgres: err %v, tests %q\n%s", err, called(calls, "go test"), out)
		}
	})
}

func TestBinCIStopsTheRest(t *testing.T) {
	full := "FAKE_PLAN=" + writePlan(t, ciplan.FullPlan(nil, nil))
	for name, c := range map[string]struct {
		env  []string
		says string
	}{
		"a step fails":      {[]string{"FAKE_FAIL=go vet ./...", "FAKE_HANG=golangci-lint"}, "s: go vet\n"},
		"bin/ci is stopped": {[]string{"FAKE_STOP=golangci-lint"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			began := time.Now()
			out, calls, err := binCIWith(t, nil, append([]string{full, "FAKE_POSTGRES=0", "FAKE_LEFT=left behind"}, c.env...))
			if err == nil || !strings.Contains(out, c.says) || strings.Contains(out, "passed") {
				t.Errorf("bin/ci: err %v, want a failure that says %q:\n%s", err, c.says, out)
			}
			if took := time.Since(began); took > 30*time.Second {
				t.Errorf("bin/ci waited %s for a step that hangs", took)
			}
			for _, never := range []string{"go test -race", "--target release"} {
				if got := called(calls, never); len(got) > 0 {
					t.Errorf("bin/ci went on to %q", got)
				}
			}
			for _, want := range []string{"rm -f left behind", "rm -f gantry-ci-pg-", "network rm gantry-ci-"} {
				if len(called(calls, want)) == 0 {
					t.Errorf("bin/ci didn't %q: %q", want, calls)
				}
			}
		})
	}
}

func TestBinCICleansTheCacheAlone(t *testing.T) {
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		other  int
		cleans bool
	}{
		{"alone", 0, true},
		{"beside a run that has gone", gone.Process.Pid, true},
		{"beside another running", os.Getpid(), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			cache := filepath.Join(home, ".cache/gantry")
			if runtime.GOOS == "darwin" {
				cache = filepath.Join(home, "Library/Caches/gantry")
			}
			for _, dir := range []string{"build", "runs"} {
				if err := os.MkdirAll(filepath.Join(cache, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if c.other != 0 {
				if err := os.WriteFile(filepath.Join(cache, "runs", strconv.Itoa(c.other)), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, calls, err := binCI(t, []string{"HOME=" + home, "FAKE_DU_KB=6000000"})
			if err != nil {
				t.Fatalf("bin/ci: %v\n%s", err, out)
			}
			if cleaned := len(called(calls, "go clean -cache")) > 0; cleaned != c.cleans {
				t.Errorf("bin/ci cleaned the cache: %v, want %v\n%s", cleaned, c.cleans, out)
			}
			marks, _ := os.ReadDir(filepath.Join(cache, "runs"))
			if want := map[bool]int{true: 0, false: 1}[c.cleans]; len(marks) != want {
				t.Errorf("%d marks left in runs/, want %d (its own and a gone run's removed)", len(marks), want)
			}
			if _, err := os.Stat(filepath.Join(cache, "cleaning")); err == nil {
				t.Error("bin/ci left the cleaning lock")
			}
		})
	}
}

func TestBinCIStopsFirst(t *testing.T) {
	for name, c := range map[string]struct {
		env     []string
		without []string
		says    string
	}{
		"Docker down":      {env: []string{"FAKE_DOCKER_PS=1"}, says: "Docker"},
		"no jq":            {without: []string{"jq"}, says: "jq"},
		"under 20 GB free": {env: []string{"FAKE_FREE_KB=1048576"}, says: "20 GB"},
	} {
		t.Run(name, func(t *testing.T) {
			out, calls, err := binCI(t, c.env, c.without...)
			if err == nil || !strings.Contains(out, c.says) {
				t.Errorf("bin/ci: err %v, and it should have said %q:\n%s", err, c.says, out)
			}
			if b := called(calls, "build"); len(b) > 0 {
				t.Errorf("bin/ci built anyway: %q", b)
			}
		})
	}
}

func TestScriptsRunTheirOwnBuild(t *testing.T) {
	ownBuild := func(t *testing.T, out string, calls []string) {
		t.Helper()
		var built []string
		for _, c := range calls {
			if id, ok := strings.CutPrefix(c, "built "); ok {
				built = append(built, id)
			}
		}
		runs := 0
		for _, c := range calls {
			if !strings.HasPrefix(c, "run ") {
				continue
			}
			runs++
			if !slices.ContainsFunc(strings.Fields(c), func(w string) bool { return slices.Contains(built, w) || strings.Contains(w, "@sha256:") }) {
				t.Errorf("docker %s\nruns neither an image its build made (%q) nor one by its digest", c, built)
			}
		}
		if len(built) == 0 || runs == 0 {
			t.Fatalf("%d builds and %d runs, want both:\n%s", len(built), runs, out)
		}
	}
	t.Run("bin/ci", func(t *testing.T) {
		out, calls, err := binCI(t, []string{"FAKE_POSTGRES=0"})
		if err != nil {
			t.Fatalf("bin/ci: %v\n%s", err, out)
		}
		ownBuild(t, out, calls)
	})
	for script, args := range map[string][]string{"bin/go": {"go", "version"}, "bin/bench": {"-quick"}} {
		t.Run(script, func(t *testing.T) {
			root, bin := t.TempDir(), t.TempDir()
			body, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			for path, text := range map[string]string{filepath.Join(root, script): string(body), filepath.Join(bin, "docker"): fakeDocker} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			log := filepath.Join(bin, "docker.log")
			cmd := exec.Command(filepath.Join(root, script), args...)
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE_DOCKER_LOG="+log, "FAKE_POSTGRES=0")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", script, err, out)
			}
			calls, _ := os.ReadFile(log)
			ownBuild(t, string(out), strings.Split(strings.TrimSpace(string(calls)), "\n"))
		})
	}
}

var specExpect = regexp.MustCompile(`^\\\* expect: (pass|violates ([A-Za-z_][A-Za-z0-9_]*))$`)

func TestSpecConfigsSayWhatTheyExpect(t *testing.T) {
	cfgs, err := filepath.Glob("spec/*.cfg")
	if err != nil || len(cfgs) == 0 {
		t.Fatalf("no spec/*.cfg: %v", err)
	}
	for _, cfg := range cfgs {
		text, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		base, variant, _ := strings.Cut(strings.TrimSuffix(filepath.Base(cfg), ".cfg"), ".")
		variant, _, _ = strings.Cut(variant, ".")
		spec, err := os.ReadFile(filepath.Join("spec", base+".tla"))
		if err != nil {
			t.Errorf("%s has no spec: bin/tlc runs spec/<Name>.cfg and spec/<Name>.*.cfg with spec/<Name>.tla, and there's no spec/%s.tla", cfg, base)
			continue
		}
		first, _, _ := strings.Cut(string(text), "\n")
		m := specExpect.FindStringSubmatch(first)
		if m == nil {
			t.Errorf("%s's first line is %q; bin/tlc wants \\* expect: pass or \\* expect: violates <Invariant>", cfg, first)
			continue
		}
		violated := m[2]
		switch {
		case strings.HasPrefix(variant, "Mut") && (violated == "" || !regexp.MustCompile(`(?m)^\s+`+variant+` = TRUE$`).Match(text)):
			t.Errorf("%s is a control: it sets %s = TRUE and expects the invariant that catches it violated", cfg, variant)
		case strings.HasPrefix(variant, "Reach") && violated != variant:
			t.Errorf("%s is a reachability witness: it expects %s violated", cfg, variant)
		case violated != "" && !regexp.MustCompile(`(?m)^INVARIANT `+violated+`$`).Match(text):
			t.Errorf("%s expects %s violated, so that's its one invariant (INVARIANT %s): TLC stops at the first it finds", cfg, violated, violated)
		case violated != "" && !regexp.MustCompile(`(?m)^`+violated+` ==`).Match(spec):
			t.Errorf("%s expects %s violated, and spec/%s.tla doesn't define it", cfg, violated, base)
		}
	}
}

func TestBinTLC(t *testing.T) {
	script, err := os.ReadFile("bin/tlc")
	if err != nil {
		t.Fatal(err)
	}
	spec := map[string]string{
		"M.tla":      "---- MODULE M ----\n====\n",
		"M.cfg":      "\\* expect: pass\nSPECIFICATION Spec\n",
		"M.MutX.cfg": "\\* expect: violates Safe\nSPECIFICATION Spec\nINVARIANT Safe\n",
		"N.tla":      "---- MODULE N ----\n====\n",
		"N.cfg":      "\\* expect: pass\nSPECIFICATION Spec\n",
	}
	tlc := func(t *testing.T, extra map[string]string, env []string, args ...string) (string, []string, error) {
		t.Helper()
		root, bin, home := t.TempDir(), t.TempDir(), t.TempDir()
		files := map[string]string{"bin/tlc": string(script)}
		for name, text := range spec {
			files["spec/"+name] = text
		}
		for name, text := range extra {
			files["spec/"+name] = text
		}
		for name, text := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		stubs := map[string]string{
			"docker":    fakeDocker,
			"curl":      "#!/bin/sh\nwhile [ $# -gt 0 ]; do case \"$1\" in -o) : >\"$2\"; shift ;; esac; shift; done\n",
			"sha256sum": "#!/bin/sh\nprintf '" + pins.TLASHA256 + "  %s\\n' \"$1\"\n",
		}
		for _, tool := range []string{"docker", "curl", "sha256sum", "bash", "sh", "awk", "basename", "dirname", "mkdir", "mktemp", "mv", "rm", "timeout", "uname"} {
			dst := filepath.Join(bin, tool)
			if stub, ok := stubs[tool]; ok {
				if err := os.WriteFile(dst, []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
				continue
			}
			src, err := exec.LookPath(tool)
			if err != nil {
				t.Skipf("no %s here to run bin/tlc with", tool)
			}
			if err := os.Symlink(src, dst); err != nil {
				t.Fatal(err)
			}
		}
		log := filepath.Join(home, "docker.log")
		cmd := exec.Command(filepath.Join(root, "bin/tlc"), args...)
		cmd.Env = append([]string{"PATH=" + bin, "HOME=" + home, "FAKE_DOCKER_LOG=" + log}, env...)
		out, err := cmd.CombinedOutput()
		calls, _ := os.ReadFile(log)
		return string(out), strings.Split(strings.TrimSpace(string(calls)), "\n"), err
	}
	t.Run("each config as it expects", func(t *testing.T) {
		out, calls, err := tlc(t, nil, nil)
		if err != nil {
			t.Fatalf("bin/tlc: %v\n%s", err, out)
		}
		for _, cfg := range []string{"M.cfg", "M.MutX.cfg", "N.cfg"} {
			if !regexp.MustCompile(`(?m)^ok +` + regexp.QuoteMeta(cfg) + ` .* 5 states +0\.5s$`).MatchString(out) {
				t.Errorf("no line saying %s did as it expects, with its states and time:\n%s", cfg, out)
			}
		}
		if runs, m := called(calls, "--name gantry-tlc-"), called(calls, ".jar M.tla M.cfg M.MutX.cfg"); len(runs) != 2 || len(m) != 1 {
			t.Errorf("want one named container a spec, M's with both its configs: runs %q, M's %q", runs, m)
		}
	})
	t.Run("a control that passes fails", func(t *testing.T) {
		out, _, err := tlc(t, nil, []string{"FAKE_TLC_PASSES=1"})
		if err == nil || !regexp.MustCompile(`(?m)^MISMATCH +M\.MutX\.cfg +expect violates Safe +got pass`).MatchString(out) {
			t.Errorf("bin/tlc with a control that found nothing: err %v\n%s", err, out)
		}
	})
	t.Run("TLC that prints nothing", func(t *testing.T) {
		out, _, err := tlc(t, nil, []string{"FAKE_TLC_SILENT=1"})
		if err == nil || !regexp.MustCompile(`(?m)^MISMATCH +M\.cfg +expect pass +got exit 255`).MatchString(out) || !strings.Contains(out, "in TLC") {
			t.Errorf("bin/tlc whose TLC said nothing: err %v\n%s", err, out)
		}
	})
	t.Run("a config with no expect line", func(t *testing.T) {
		out, calls, err := tlc(t, map[string]string{"M.Bad.cfg": "SPECIFICATION Spec\n"}, nil)
		if err == nil || !strings.Contains(out, "M.Bad.cfg's first line") || len(called(calls, "tlc2.TLC")) > 0 {
			t.Errorf("bin/tlc with a config that says nothing: err %v, runs %q\n%s", err, called(calls, "tlc2.TLC"), out)
		}
	})
	t.Run("a config without its spec", func(t *testing.T) {
		out, _, err := tlc(t, map[string]string{"Gone.Reach.cfg": "\\* expect: pass\n"}, nil)
		if err == nil || !strings.Contains(out, "has no spec (spec/Gone.tla)") {
			t.Errorf("bin/tlc with a config whose spec isn't there: err %v\n%s", err, out)
		}
	})
	t.Run("a failed run's container is removed", func(t *testing.T) {
		out, calls, err := tlc(t, nil, []string{"FAKE_FAIL=tlc2.TLC"})
		if err == nil || len(called(calls, "rm -f gantry-tlc-")) == 0 {
			t.Errorf("bin/tlc whose TLC container failed: err %v, calls %q\n%s", err, calls, out)
		}
	})
	t.Run("SPEC... checks only those", func(t *testing.T) {
		out, calls, err := tlc(t, nil, nil, "spec/N.tla")
		if runs := called(calls, "--name gantry-tlc-"); err != nil || len(runs) != 1 || len(called(calls, ".jar N.tla N.cfg")) != 1 {
			t.Errorf("bin/tlc spec/N.tla: err %v, runs %q\n%s", err, runs, out)
		}
	})
	t.Run("--list", func(t *testing.T) {
		out, _, err := tlc(t, nil, nil, "--list")
		if err != nil || out != "spec/M.tla\nspec/N.tla\n" {
			t.Errorf("bin/tlc --list: %v\n%s", err, out)
		}
	})
}

func TestPrePushHook(t *testing.T) {
	hook, err := filepath.Abs(".githooks/pre-push")
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.MkdirAll(filepath.Join(repo, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(repo, "bin/ci"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >\""+ran+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "one")
	first := git("rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "two")
	head := git("rev-parse", "HEAD")
	zero := strings.Repeat("0", len(head))
	ahead := git("commit-tree", head+"^{tree}", "-p", head, "-m", "three, since reset away")

	push := func(t *testing.T, lines string) (string, string, bool, error) {
		t.Helper()
		os.Remove(ran)
		cmd := exec.Command(hook, "origin", "url")
		cmd.Dir = repo
		cmd.Stdin = strings.NewReader(lines)
		out, err := cmd.CombinedOutput()
		args, readErr := os.ReadFile(ran)
		return string(out), strings.TrimSpace(string(args)), readErr == nil, err
	}
	for _, c := range []struct {
		name     string
		dirty    bool
		lines    string
		passes   bool
		runs     bool
		wantArgs string
	}{
		{"HEAD, clean: bin/ci", false, "refs/heads/main " + head + " refs/heads/main " + zero + "\n", true, true, ""},
		{"HEAD, incremental remote base: bin/ci --fast --changed", false, "refs/heads/feat " + head + " refs/heads/feat " + first + "\n", true, true, "--fast --changed " + first},
		{"HEAD behind its remote branch (reset, force-pushed): not --changed from it", false, "refs/heads/feat " + head + " refs/heads/feat " + ahead + "\n", true, true, "--fast"},
		{"HEAD to main, which has a commit: bin/ci", false, "refs/heads/main " + head + " refs/heads/main " + first + "\n", true, true, ""},
		{"HEAD to a branch and main: bin/ci", false, "refs/heads/feat " + head + " refs/heads/feat " + first + "\nrefs/heads/main " + head + " refs/heads/main " + first + "\n", true, true, ""},
		{"deletes only: nothing to check", true, "(delete) " + zero + " refs/heads/gone " + head + "\n", true, false, ""},
		{"another commit: refused", false, "refs/heads/old " + first + " refs/heads/old " + zero + "\n", false, false, ""},
		{"changes in the tree: refused", true, "refs/heads/main " + head + " refs/heads/main " + zero + "\n", false, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			untracked := filepath.Join(repo, "stray.go")
			if c.dirty {
				if err := os.WriteFile(untracked, []byte("package stray\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(untracked)
			}
			out, gotArgs, runs, err := push(t, c.lines)
			if (err == nil) != c.passes || runs != c.runs || (c.runs && gotArgs != c.wantArgs) {
				t.Errorf("hook: err %v, ran bin/ci %v (args %q); want passes %v, runs %v, args %q\n%s", err, runs, gotArgs, c.passes, c.runs, c.wantArgs, out)
			}
		})
	}
}

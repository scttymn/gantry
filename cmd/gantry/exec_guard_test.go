package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

type execGuardConfig struct {
	allowedExecCommand map[string]string
	allowedLookPath    map[string]string
	allowedHelperCalls map[string]string
	allowedExecCmd     map[string]bool
}

func defaultExecGuardConfig() execGuardConfig {
	return execGuardConfig{
		allowedExecCommand: map[string]string{
			"changed.go:changedFiles": "git",
			"hooks.go:git":            "git",
			"houston.go:execCommand":  "",
			"houston.go:outputIn":     "",
			"houston.go:readGoEnv":    "go",
			"new.go:runQuietlyIn":     "",
			"new.go:houstonVersion":   "houston",
			"new.go:pinnedHouston":    "",
		},
		allowedLookPath: map[string]string{
			"houston.go:lookPath":                  "",
			"houston.go:needHouston":               "houston",
			"generated.go:generatedContainerReady": "houston",
			"generated.go:generatedLocalReady":     "",
		},
		allowedHelperCalls: map[string]string{
			"features.go:generateFeatures:outputIn":           "",
			"generated.go:generatedContainerRun:runQuietlyIn": "houston",
			"generated.go:generatedLocalRun:runQuietlyIn":     "",
			"houston.go:houston:runIn":                        "houston",
			"houston.go:runApp:runIn":                         "",
			"new.go:newApp:runIn":                             "",
			"new.go:newApp:runQuietlyIn":                      "",
			"new.go:runIn:execCommand":                        "",
			"routes.go:routes:outputIn":                       "",
			"test.go:testCommand:runIn":                       "env",
			"verify.go:runVerifyJSON:runQuietlyIn":            "",
			"verify.go:verify:runIn":                          "env",
		},
		allowedExecCmd: map[string]bool{
			"houston.go:execCommand": true,
		},
	}
}

var forbiddenSyscall = map[string]bool{
	"Exec":         true,
	"ForkExec":     true,
	"StartProcess": true,
}

var helperCmdArgIndex = map[string]int{
	"runIn":        1,
	"runQuietlyIn": 1,
	"outputIn":     1,
	"execCommand":  0,
}

func inspectExecGuard(fset *token.FileSet, files map[string]*ast.File, cfg execGuardConfig, checkAllSeen bool) []string {
	var violations []string
	seenExec := map[string]bool{}
	seenLookPath := map[string]bool{}
	seenHelper := map[string]bool{}
	seenExecCmd := map[string]bool{}

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		file := files[name]
		execAliases := map[string]bool{}
		osAliases := map[string]bool{}
		syscallAliases := map[string]bool{}
		dotExec := false
		dotOS := false
		dotSyscall := false

		for _, imp := range file.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			recordImport := func(defaultName string, aliases map[string]bool, dot *bool) {
				switch {
				case imp.Name == nil:
					aliases[defaultName] = true
				case imp.Name.Name == ".":
					*dot = true
				case imp.Name.Name != "_":
					aliases[imp.Name.Name] = true
				}
			}
			switch impPath {
			case "os/exec":
				recordImport("exec", execAliases, &dotExec)
			case "os":
				recordImport("os", osAliases, &dotOS)
			case "syscall":
				recordImport("syscall", syscallAliases, &dotSyscall)
			}
		}

		isExecCmdType := func(expr ast.Expr) bool {
			switch t := expr.(type) {
			case *ast.SelectorExpr:
				id, ok := t.X.(*ast.Ident)
				return ok && execAliases[id.Name] && t.Sel.Name == "Cmd"
			case *ast.Ident:
				return dotExec && t.Name == "Cmd"
			}
			return false
		}

		checkCallArg := func(pos token.Pos, key, what, wantLiteral string, args []ast.Expr, argIndex int) {
			if wantLiteral == "" {
				return
			}
			if len(args) <= argIndex {
				violations = append(violations, fmt.Sprintf("%s: %s in %s has no literal %q argument", fset.Position(pos), what, key, wantLiteral))
				return
			}
			lit, ok := args[argIndex].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				violations = append(violations, fmt.Sprintf("%s: %s in %s must pass literal %q", fset.Position(pos), what, key, wantLiteral))
				return
			}
			got, err := strconv.Unquote(lit.Value)
			if err != nil || got != wantLiteral {
				violations = append(violations, fmt.Sprintf("%s: %s in %s passed %q, want %q", fset.Position(pos), what, key, got, wantLiteral))
			}
		}

		inspectDecl := func(declName string, node ast.Node) {
			if node == nil {
				return
			}
			key := name + ":" + declName
			callFuns := map[ast.Expr]*ast.CallExpr{}
			skipIdents := map[*ast.Ident]bool{}
			skipExecCmdNodes := map[ast.Node]bool{}
			ast.Inspect(node, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.FuncDecl:
					skipIdents[x.Name] = true
				case *ast.TypeSpec:
					skipIdents[x.Name] = true
				case *ast.ValueSpec:
					for _, id := range x.Names {
						skipIdents[id] = true
					}
				case *ast.CompositeLit:
					if isExecCmdType(x.Type) {
						skipExecCmdNodes[x.Type] = true
					}
				case *ast.CallExpr:
					callFuns[x.Fun] = x
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" && len(x.Args) == 1 && isExecCmdType(x.Args[0]) {
						skipExecCmdNodes[x.Args[0]] = true
					}
				case *ast.SelectorExpr:
					skipIdents[x.Sel] = true
				case *ast.KeyValueExpr:
					if id, ok := x.Key.(*ast.Ident); ok {
						skipIdents[id] = true
					}
				case *ast.Field:
					for _, id := range x.Names {
						skipIdents[id] = true
					}
				}
				return true
			})
			ast.Inspect(node, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CompositeLit:
					if isExecCmdType(x.Type) {
						violations = append(violations, fmt.Sprintf("%s: exec.Cmd composite literal in %s is not allowed; app tools must run in the app container via houston exec", fset.Position(x.Pos()), key))
					}
				case *ast.SelectorExpr:
					id, ok := x.X.(*ast.Ident)
					if !ok {
						return true
					}
					if osAliases[id.Name] && x.Sel.Name == "StartProcess" {
						violations = append(violations, fmt.Sprintf("%s: os.StartProcess in %s is not allowed", fset.Position(x.Pos()), key))
						return true
					}
					if syscallAliases[id.Name] && forbiddenSyscall[x.Sel.Name] {
						violations = append(violations, fmt.Sprintf("%s: syscall.%s in %s is not allowed", fset.Position(x.Pos()), x.Sel.Name, key))
						return true
					}
					if !execAliases[id.Name] {
						return true
					}
					switch x.Sel.Name {
					case "Cmd":
						if skipExecCmdNodes[x] {
							return true
						}
						if !cfg.allowedExecCmd[key] {
							violations = append(violations, fmt.Sprintf("%s: exec.Cmd in %s is not allowed; app tools must run in the app container via houston exec", fset.Position(x.Pos()), key))
							return true
						}
						seenExecCmd[key] = true
					case "Command", "CommandContext":
						want, allowed := cfg.allowedExecCommand[key]
						if !allowed {
							violations = append(violations, fmt.Sprintf("%s: direct exec.%s in %s is not allowlisted; app tools must run in the app container via houston exec", fset.Position(x.Pos()), x.Sel.Name, key))
							return true
						}
						seenExec[key] = true
						if call := callFuns[x]; call != nil {
							idx := 0
							if x.Sel.Name == "CommandContext" {
								idx = 1
							}
							checkCallArg(x.Pos(), key, "exec."+x.Sel.Name, want, call.Args, idx)
						} else if want != "" {
							violations = append(violations, fmt.Sprintf("%s: exec.%s in %s must be called directly with %q", fset.Position(x.Pos()), x.Sel.Name, key, want))
						}
					case "LookPath":
						want, allowed := cfg.allowedLookPath[key]
						if !allowed {
							violations = append(violations, fmt.Sprintf("%s: direct exec.LookPath in %s is not allowlisted; app tools must run in the app container via houston exec", fset.Position(x.Pos()), key))
							return true
						}
						seenLookPath[key] = true
						if call := callFuns[x]; call != nil {
							checkCallArg(x.Pos(), key, "exec.LookPath", want, call.Args, 0)
						} else if want != "" {
							violations = append(violations, fmt.Sprintf("%s: exec.LookPath in %s must be called directly with %q", fset.Position(x.Pos()), key, want))
						}
					}
				case *ast.CallExpr:
					id, ok := x.Fun.(*ast.Ident)
					if !ok {
						return true
					}
					if dotExec && (id.Name == "Command" || id.Name == "CommandContext") {
						violations = append(violations, fmt.Sprintf("%s: dot-imported %s in %s is not allowed", fset.Position(x.Pos()), id.Name, key))
						return true
					}
					if dotOS && id.Name == "StartProcess" {
						violations = append(violations, fmt.Sprintf("%s: dot-imported StartProcess in %s is not allowed", fset.Position(x.Pos()), key))
						return true
					}
					if dotSyscall && forbiddenSyscall[id.Name] {
						violations = append(violations, fmt.Sprintf("%s: dot-imported %s in %s is not allowed", fset.Position(x.Pos()), id.Name, key))
						return true
					}
					if id.Name == "new" && len(x.Args) == 1 && isExecCmdType(x.Args[0]) {
						violations = append(violations, fmt.Sprintf("%s: new(exec.Cmd) in %s is not allowed", fset.Position(x.Pos()), key))
						return true
					}
					if id.Name == "lookPath" || (dotExec && id.Name == "LookPath") {
						want, allowed := cfg.allowedLookPath[key]
						if !allowed {
							violations = append(violations, fmt.Sprintf("%s: lookPath call in %s is not allowlisted; app tools must run in the app container via houston exec", fset.Position(x.Pos()), key))
							return true
						}
						seenLookPath[key] = true
						checkCallArg(x.Pos(), key, id.Name, want, x.Args, 0)
						return true
					}
					if argIdx, isHelper := helperCmdArgIndex[id.Name]; isHelper {
						helperKey := key + ":" + id.Name
						want, allowed := cfg.allowedHelperCalls[helperKey]
						if !allowed {
							violations = append(violations, fmt.Sprintf("%s: %s call in %s is not allowlisted; app tools must run in the app container via houston exec", fset.Position(x.Pos()), id.Name, key))
							return true
						}
						seenHelper[helperKey] = true
						checkCallArg(x.Pos(), helperKey, id.Name, want, x.Args, argIdx)
					}
				case *ast.Ident:
					if skipIdents[x] {
						return true
					}
					if dotExec && x.Name == "Cmd" && !skipExecCmdNodes[x] {
						if !cfg.allowedExecCmd[key] {
							violations = append(violations, fmt.Sprintf("%s: dot-imported Cmd in %s is not allowed; app tools must run in the app container via houston exec", fset.Position(x.Pos()), key))
							return true
						}
						seenExecCmd[key] = true
						return true
					}
					if callFuns[x] != nil {
						return true
					}
					if dotExec && (x.Name == "Command" || x.Name == "CommandContext" || x.Name == "LookPath") {
						violations = append(violations, fmt.Sprintf("%s: dot-imported %s in %s is not allowed", fset.Position(x.Pos()), x.Name, key))
						return true
					}
					if dotOS && x.Name == "StartProcess" {
						violations = append(violations, fmt.Sprintf("%s: dot-imported StartProcess in %s is not allowed", fset.Position(x.Pos()), key))
						return true
					}
					if dotSyscall && forbiddenSyscall[x.Name] {
						violations = append(violations, fmt.Sprintf("%s: dot-imported %s in %s is not allowed", fset.Position(x.Pos()), x.Name, key))
						return true
					}
					if x.Name == "lookPath" {
						violations = append(violations, fmt.Sprintf("%s: non-call reference to lookPath in %s is not allowed", fset.Position(x.Pos()), key))
						return true
					}
					if _, isHelper := helperCmdArgIndex[x.Name]; isHelper {
						violations = append(violations, fmt.Sprintf("%s: non-call reference to %s in %s is not allowed", fset.Position(x.Pos()), x.Name, key))
					}
				}
				return true
			})
		}

		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				inspectDecl(d.Name.Name, d)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.ValueSpec:
						for i, ident := range s.Names {
							if s.Type != nil {
								inspectDecl(ident.Name, s.Type)
							}
							if i < len(s.Values) {
								inspectDecl(ident.Name, s.Values[i])
							}
						}
					case *ast.TypeSpec:
						inspectDecl(s.Name.Name, s)
					}
				}
			}
		}
	}

	if checkAllSeen {
		for key := range cfg.allowedExecCommand {
			if !seenExec[key] {
				violations = append(violations, fmt.Sprintf("allowlisted exec.Command helper %s was not found in %s", key, filepath.Clean(".")))
			}
		}
		for key := range cfg.allowedLookPath {
			if !seenLookPath[key] {
				violations = append(violations, fmt.Sprintf("allowlisted lookPath helper %s was not found in %s", key, filepath.Clean(".")))
			}
		}
		for key := range cfg.allowedHelperCalls {
			if !seenHelper[key] {
				violations = append(violations, fmt.Sprintf("allowlisted helper call %s was not found in %s", key, filepath.Clean(".")))
			}
		}
		for key := range cfg.allowedExecCmd {
			if !seenExecCmd[key] {
				violations = append(violations, fmt.Sprintf("allowlisted exec.Cmd reference %s was not found in %s", key, filepath.Clean(".")))
			}
		}
	}

	sort.Strings(violations)
	return violations
}

func TestExecAndLookPathAllowlist(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = file
	}
	for _, v := range inspectExecGuard(fset, files, defaultExecGuardConfig(), true) {
		t.Error(v)
	}
}

func TestExecGuardRejectsForbiddenPatterns(t *testing.T) {
	cfg := defaultExecGuardConfig()
	cases := []struct {
		name string
		file string
		src  string
		want string
	}{
		{
			name: "unallowlisted runIn",
			file: "bad.go",
			src:  "package main\nfunc f() { _ = runIn(\".\", \"templ\", \"generate\") }\n",
			want: "runIn call in bad.go:f is not allowlisted",
		},
		{
			name: "unallowlisted runQuietlyIn",
			file: "bad.go",
			src:  "package main\nfunc f() { _, _ = runQuietlyIn(\".\", \"sqlc\", \"generate\") }\n",
			want: "runQuietlyIn call in bad.go:f is not allowlisted",
		},
		{
			name: "unallowlisted outputIn",
			file: "bad.go",
			src:  "package main\nfunc f() { _, _ = outputIn(\".\", \"templ\", \"version\") }\n",
			want: "outputIn call in bad.go:f is not allowlisted",
		},
		{
			name: "unallowlisted execCommand",
			file: "bad.go",
			src:  "package main\nfunc f() { _ = execCommand(\"templ\", \"generate\") }\n",
			want: "execCommand call in bad.go:f is not allowlisted",
		},
		{
			name: "indirect helper alias",
			file: "bad.go",
			src:  "package main\nfunc f() { fn := runQuietlyIn; _, _ = fn(\".\", \"templ\") }\n",
			want: "non-call reference to runQuietlyIn in bad.go:f is not allowed",
		},
		{
			name: "wrong literal in allowlisted container runner",
			file: "generated.go",
			src:  "package main\nfunc generatedContainerRun() { _, _ = runQuietlyIn(\".\", \"templ\", \"generate\") }\n",
			want: `passed "templ", want "houston"`,
		},
		{
			name: "dynamic command in literal-only allowlisted container runner",
			file: "generated.go",
			src:  "package main\nfunc generatedContainerRun(tool string) { _, _ = runQuietlyIn(\".\", tool, \"generate\") }\n",
			want: `must pass literal "houston"`,
		},
		{
			name: "pointer to exec.Cmd composite literal",
			file: "bad.go",
			src:  "package main\nimport \"os/exec\"\nfunc f() { _ = &exec.Cmd{Path: \"templ\"} }\n",
			want: "exec.Cmd composite literal in bad.go:f is not allowed",
		},
		{
			name: "aliased exec.Cmd composite literal",
			file: "bad.go",
			src:  "package main\nimport e \"os/exec\"\nfunc f() { _ = e.Cmd{Path: \"templ\"} }\n",
			want: "exec.Cmd composite literal in bad.go:f is not allowed",
		},
		{
			name: "new exec.Cmd",
			file: "bad.go",
			src:  "package main\nimport \"os/exec\"\nfunc f() { _ = new(exec.Cmd) }\n",
			want: "new(exec.Cmd) in bad.go:f is not allowed",
		},
		{
			name: "os.StartProcess call",
			file: "bad.go",
			src:  "package main\nimport \"os\"\nfunc f() { _, _ = os.StartProcess(\"templ\", nil, nil) }\n",
			want: "os.StartProcess in bad.go:f is not allowed",
		},
		{
			name: "aliased os.StartProcess reference",
			file: "bad.go",
			src:  "package main\nimport myos \"os\"\nfunc f() { _ = myos.StartProcess }\n",
			want: "os.StartProcess in bad.go:f is not allowed",
		},
		{
			name: "syscall.Exec call",
			file: "bad.go",
			src:  "package main\nimport \"syscall\"\nfunc f() { _ = syscall.Exec(\"templ\", nil, nil) }\n",
			want: "syscall.Exec in bad.go:f is not allowed",
		},
		{
			name: "aliased syscall.Exec reference",
			file: "bad.go",
			src:  "package main\nimport sys \"syscall\"\nfunc f() { _ = sys.Exec }\n",
			want: "syscall.Exec in bad.go:f is not allowed",
		},
		{
			name: "dot-imported os.StartProcess",
			file: "bad.go",
			src:  "package main\nimport . \"os\"\nfunc f() { _, _ = StartProcess(\"templ\", nil, nil) }\n",
			want: "dot-imported StartProcess in bad.go:f is not allowed",
		},
		{
			name: "dot-imported syscall.Exec",
			file: "bad.go",
			src:  "package main\nimport . \"syscall\"\nfunc f() { _ = Exec(\"templ\", nil, nil) }\n",
			want: "dot-imported Exec in bad.go:f is not allowed",
		},
		{
			name: "var exec.Cmd inside function",
			file: "bad.go",
			src:  "package main\nimport \"os/exec\"\nfunc f() { var c exec.Cmd; _ = c }\n",
			want: "exec.Cmd in bad.go:f is not allowed",
		},
		{
			name: "package-level var exec.Cmd",
			file: "bad.go",
			src:  "package main\nimport \"os/exec\"\nvar c exec.Cmd\n",
			want: "exec.Cmd in bad.go:c is not allowed",
		},
		{
			name: "struct field pointer to exec.Cmd",
			file: "bad.go",
			src:  "package main\nimport \"os/exec\"\ntype runner struct { cmd *exec.Cmd }\n",
			want: "exec.Cmd in bad.go:runner is not allowed",
		},
		{
			name: "function param pointer to exec.Cmd",
			file: "bad.go",
			src:  "package main\nimport \"os/exec\"\nfunc f(c *exec.Cmd) {}\n",
			want: "exec.Cmd in bad.go:f is not allowed",
		},
		{
			name: "function return pointer to exec.Cmd",
			file: "bad.go",
			src:  "package main\nimport \"os/exec\"\nfunc f() *exec.Cmd { return nil }\n",
			want: "exec.Cmd in bad.go:f is not allowed",
		},
		{
			name: "dot-imported var Cmd",
			file: "bad.go",
			src:  "package main\nimport . \"os/exec\"\nfunc f() { var c Cmd; _ = c }\n",
			want: "dot-imported Cmd in bad.go:f is not allowed",
		},
		{
			name: "syscall.ForkExec call",
			file: "bad.go",
			src:  "package main\nimport \"syscall\"\nfunc f() { _, _ = syscall.ForkExec(\"templ\", nil, nil) }\n",
			want: "syscall.ForkExec in bad.go:f is not allowed",
		},
		{
			name: "aliased syscall.ForkExec reference",
			file: "bad.go",
			src:  "package main\nimport sys \"syscall\"\nfunc f() { _ = sys.ForkExec }\n",
			want: "syscall.ForkExec in bad.go:f is not allowed",
		},
		{
			name: "dot-imported syscall.ForkExec",
			file: "bad.go",
			src:  "package main\nimport . \"syscall\"\nfunc f() { _, _ = ForkExec(\"templ\", nil, nil) }\n",
			want: "dot-imported ForkExec in bad.go:f is not allowed",
		},
		{
			name: "dot-imported syscall.ForkExec reference",
			file: "bad.go",
			src:  "package main\nimport . \"syscall\"\nfunc f() { _ = ForkExec }\n",
			want: "dot-imported ForkExec in bad.go:f is not allowed",
		},
		{
			name: "syscall.StartProcess call",
			file: "bad.go",
			src:  "package main\nimport \"syscall\"\nfunc f() { _, _, _ = syscall.StartProcess(\"templ\", nil, nil) }\n",
			want: "syscall.StartProcess in bad.go:f is not allowed",
		},
		{
			name: "aliased syscall.StartProcess reference",
			file: "bad.go",
			src:  "package main\nimport sys \"syscall\"\nfunc f() { _ = sys.StartProcess }\n",
			want: "syscall.StartProcess in bad.go:f is not allowed",
		},
		{
			name: "dot-imported syscall.StartProcess",
			file: "bad.go",
			src:  "package main\nimport . \"syscall\"\nfunc f() { _, _, _ = StartProcess(\"templ\", nil, nil) }\n",
			want: "dot-imported StartProcess in bad.go:f is not allowed",
		},
		{
			name: "dot-imported syscall.StartProcess reference",
			file: "bad.go",
			src:  "package main\nimport . \"syscall\"\nfunc f() { _ = StartProcess }\n",
			want: "dot-imported StartProcess in bad.go:f is not allowed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, tc.file, tc.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			got := inspectExecGuard(fset, map[string]*ast.File{tc.file: file}, cfg, false)
			joined := strings.Join(got, "\n")
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("got violations %q, want substring %q", joined, tc.want)
			}
		})
	}
}

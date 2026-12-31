package checks

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// StubCheckViolation records a single G3 compile-time-only stub smoke-test violation
// or Stage-0 Go AST safety violation.
type StubCheckViolation struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Rule   string `json:"rule"`
	Detail string `json:"detail"`
}

// StubCheckReport is the structured result of scanning Go files for G3 & Stage-0 AST compliance.
type StubCheckReport struct {
	Passed       bool                 `json:"passed"`
	FilesScanned int                  `json:"files_scanned"`
	Violations   []StubCheckViolation `json:"violations"`
}

// StubCheckOptions controls G3 stub smoke-test and Stage-0 AST scanning.
type StubCheckOptions struct {
	// AllowErrDefPackages lists package names or path prefixes where ErrNotImplemented
	// itself is defined and unit-tested (e.g. "pkg/httpsigerr", "errdef").
	AllowErrDefPackages []string
	// CheckGoSafety also enforces Stage-0 Go safety rules (no init(), //go:linkname, cgo, var IIFE, native .s/.c/.h/.syso).
	CheckGoSafety bool
	// AllowInitFiles lists relative paths permitted to define func init().
	AllowInitFiles []string
}

var forbiddenNativeExts = map[string]bool{
	".s":    true,
	".S":    true,
	".c":    true,
	".h":    true,
	".cc":   true,
	".cpp":  true,
	".cxx":  true,
	".syso": true,
}

// IsForbiddenNativeFile returns true if p has a prohibited native assembly, C/C++, or .syso extension.
func IsForbiddenNativeFile(p string) bool {
	ext := path.Ext(path.Base(strings.ReplaceAll(p, "\\", "/")))
	return forbiddenNativeExts[ext]
}

// CheckStubSmokeTestSource inspects a single Go source file for G3 compliance:
//   - Rejects runtime ErrNotImplemented references/assertions in *_test.go files
//     (design/shape stub smoke tests must use compile-time-only signature assertions
//     such as `var _ func(...) = pkg.Fn`).
//   - Optionally checks Stage-0 Go AST safety rules when opts.CheckGoSafety is true.
func CheckStubSmokeTestSource(filePath string, src []byte, opts StubCheckOptions) []StubCheckViolation {
	slashPath := strings.ReplaceAll(filePath, "\\", "/")
	var violations []StubCheckViolation

	if opts.CheckGoSafety && IsForbiddenNativeFile(slashPath) {
		violations = append(violations, StubCheckViolation{
			File:   slashPath,
			Line:   1,
			Rule:   "go_native_asm_or_c_file_forbidden",
			Detail: fmt.Sprintf("native assembly/C/object file %q is forbidden in untrusted PR code", slashPath),
		})
		return violations
	}

	if !strings.HasSuffix(slashPath, ".go") {
		return violations
	}

	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, slashPath, src, parser.ParseComments)
	if err != nil {
		violations = append(violations, StubCheckViolation{
			File:   slashPath,
			Line:   1,
			Rule:   "go_parse_error",
			Detail: err.Error(),
		})
		return violations
	}

	if opts.CheckGoSafety {
		violations = append(violations, checkGoASTSafety(fset, slashPath, fileAST, opts.AllowInitFiles)...)
	}

	if !strings.HasSuffix(slashPath, "_test.go") {
		return violations
	}

	if isAllowedErrDefPackage(slashPath, fileAST.Name.Name, opts.AllowErrDefPackages) {
		return violations
	}

	seenLines := make(map[int]bool)
	ast.Inspect(fileAST, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id.Name != "ErrNotImplemented" {
			return true
		}
		line := fset.Position(id.Pos()).Line
		if !seenLines[line] {
			seenLines[line] = true
			violations = append(violations, StubCheckViolation{
				File:   slashPath,
				Line:   line,
				Rule:   "stub_runtime_err_not_implemented",
				Detail: "runtime ErrNotImplemented reference/assertion prohibited in design/shape smoke tests; use compile-time-only signature assertions (e.g. `var _ func(...) = pkg.Fn`)",
			})
		}
		return true
	})

	isStubFile := strings.Contains(strings.ToLower(path.Base(slashPath)), "stub")
	for _, decl := range fileAST.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Name == nil {
			continue
		}
		isStubTestFn := isStubFile || strings.HasPrefix(fn.Name.Name, "TestStub")
		if !isStubTestFn {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			low := strings.ToLower(lit.Value)
			if strings.Contains(low, "not implemented") || strings.Contains(low, "errnotimplemented") {
				line := fset.Position(lit.Pos()).Line
				if !seenLines[line] {
					seenLines[line] = true
					violations = append(violations, StubCheckViolation{
						File:   slashPath,
						Line:   line,
						Rule:   "stub_runtime_not_implemented_assertion",
						Detail: fmt.Sprintf("runtime %s expectation prohibited in stub smoke test %s; assert compile-time signatures only", lit.Value, fn.Name.Name),
					})
				}
			}
			return true
		})
	}

	return violations
}

func isAllowedErrDefPackage(slashPath, pkgName string, allowList []string) bool {
	for _, allow := range allowList {
		a := strings.TrimSpace(strings.ReplaceAll(allow, "\\", "/"))
		if a == "" {
			continue
		}
		if pkgName == a || pkgName == a+"_test" {
			return true
		}
		if strings.Contains(slashPath, a+"/") || strings.HasPrefix(slashPath, a+"/") {
			return true
		}
	}
	return false
}

func checkGoASTSafety(fset *token.FileSet, slashPath string, fileAST *ast.File, allowInitFiles []string) []StubCheckViolation {
	var violations []StubCheckViolation
	allowedInit := make(map[string]bool, len(allowInitFiles))
	for _, p := range allowInitFiles {
		allowedInit[cleanRelPath(p)] = true
	}
	normPath := cleanRelPath(slashPath)

	for _, cg := range fileAST.Comments {
		for _, c := range cg.List {
			txt := strings.TrimSpace(c.Text)
			if strings.HasPrefix(txt, "//go:linkname") {
				violations = append(violations, StubCheckViolation{
					File:   slashPath,
					Line:   fset.Position(c.Pos()).Line,
					Rule:   "go_linkname_forbidden",
					Detail: txt,
				})
			} else if strings.HasPrefix(txt, "//go:cgo_") || strings.HasPrefix(txt, "//go:noescape") {
				violations = append(violations, StubCheckViolation{
					File:   slashPath,
					Line:   fset.Position(c.Pos()).Line,
					Rule:   "go_unsafe_directive_forbidden",
					Detail: txt,
				})
			}
		}
	}

	for _, imp := range fileAST.Imports {
		if imp.Path != nil && strings.Trim(imp.Path.Value, `"`) == "C" {
			violations = append(violations, StubCheckViolation{
				File:   slashPath,
				Line:   fset.Position(imp.Pos()).Line,
				Rule:   "go_cgo_import_forbidden",
				Detail: `import "C" is forbidden in untrusted PR code`,
			})
		}
	}

	if !allowedInit[normPath] {
		for _, decl := range fileAST.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name != nil && d.Name.Name == "init" {
					violations = append(violations, StubCheckViolation{
						File:   slashPath,
						Line:   fset.Position(d.Pos()).Line,
						Rule:   "go_unapproved_init_forbidden",
						Detail: "unapproved func init() hook detected in PR code",
					})
				}
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, val := range vs.Values {
						if bad, reason := exprHasPkgInitHook(val); bad {
							violations = append(violations, StubCheckViolation{
								File:   slashPath,
								Line:   fset.Position(val.Pos()).Line,
								Rule:   "go_pkg_var_init_hook_forbidden",
								Detail: reason,
							})
						}
					}
				}
			}
		}
	}

	return violations
}

func exprHasPkgInitHook(expr ast.Expr) (bool, string) {
	found := false
	reason := ""
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if _, isLit := call.Fun.(*ast.FuncLit); isLit {
			found = true
			reason = "package-level var invokes anonymous function literal (init-equivalent side effect)"
			return false
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				if sel.Sel.Name == "Exit" || id.Name == "syscall" || id.Name == "os" {
					found = true
					reason = fmt.Sprintf("package-level var invokes %s.%s during init", id.Name, sel.Sel.Name)
					return false
				}
			}
		}
		return true
	})
	return found, reason
}

// CheckStubSmokeTestsDir walks rootDir (skipping .git, vendor, target, node_modules, tools/ledger-cli)
// and scans Go files for G3 compile-time-only stub smoke-test compliance and optional Go AST safety.
func CheckStubSmokeTestsDir(rootDir string, opts StubCheckOptions) (StubCheckReport, error) {
	rep := StubCheckReport{
		Passed:     true,
		Violations: []StubCheckViolation{},
	}
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "vendor" || name == "target" || name == "node_modules" {
				return filepath.SkipDir
			}
			relDir, relErr := filepath.Rel(rootDir, p)
			if relErr == nil {
				sl := filepath.ToSlash(relDir)
				if sl == "tools/ledger-cli" || sl == "arbiter" || sl == "clerk" {
					return filepath.SkipDir
				}
			}
			return nil
		}

		rel, relErr := filepath.Rel(rootDir, p)
		if relErr != nil {
			rel = p
		}
		rel = filepath.ToSlash(rel)

		if opts.CheckGoSafety && IsForbiddenNativeFile(rel) {
			rep.FilesScanned++
			rep.Violations = append(rep.Violations, CheckStubSmokeTestSource(rel, nil, opts)...)
			return nil
		}
		if !strings.HasSuffix(rel, ".go") {
			return nil
		}
		src, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		rep.FilesScanned++
		rep.Violations = append(rep.Violations, CheckStubSmokeTestSource(rel, src, opts)...)
		return nil
	})
	if err != nil {
		return rep, err
	}
	sort.Slice(rep.Violations, func(i, j int) bool {
		if rep.Violations[i].File != rep.Violations[j].File {
			return rep.Violations[i].File < rep.Violations[j].File
		}
		if rep.Violations[i].Line != rep.Violations[j].Line {
			return rep.Violations[i].Line < rep.Violations[j].Line
		}
		return rep.Violations[i].Rule < rep.Violations[j].Rule
	})
	rep.Passed = len(rep.Violations) == 0
	return rep, nil
}

// CheckStubSmokeTestSources checks an in-memory map of relative path -> source text.
func CheckStubSmokeTestSources(sources map[string]string, opts StubCheckOptions) StubCheckReport {
	rep := StubCheckReport{
		Passed:     true,
		Violations: []StubCheckViolation{},
	}
	paths := make([]string, 0, len(sources))
	for p := range sources {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		rep.FilesScanned++
		rep.Violations = append(rep.Violations, CheckStubSmokeTestSource(p, []byte(sources[p]), opts)...)
	}
	rep.Passed = len(rep.Violations) == 0
	return rep
}

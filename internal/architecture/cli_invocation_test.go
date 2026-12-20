package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// cliProductionFiles parses the production files of internal/cli.
func cliProductionFiles(t *testing.T) map[string]*ast.File {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("..", "cli", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[filepath.Base(path)] = parsed
	}
	return files
}

func structFields(t *testing.T, files map[string]*ast.File, name string) map[string]bool {
	t.Helper()
	fields := map[string]bool{}
	for _, file := range files {
		for _, declaration := range file.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range general.Specs {
				typeSpec, ok := spec.(*ast.TypeSpec)
				if !ok || typeSpec.Name.Name != name {
					continue
				}
				for _, field := range typeSpec.Type.(*ast.StructType).Fields.List {
					for _, fieldName := range field.Names {
						fields[fieldName.Name] = true
					}
				}
			}
		}
	}
	if len(fields) == 0 {
		t.Fatalf("internal/cli has no struct %s", name)
	}
	return fields
}

// The CLI engine is fixed for the process: only its constructor assigns it,
// and every child invocation shares it.
func TestCLIEngineIsAssignedOnlyByItsConstructor(t *testing.T) {
	files := cliProductionFiles(t)
	fields := structFields(t, files, "engine")
	for base, file := range files {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil || base == "cli.go" && function.Name.Name == "newCLI" {
				continue
			}
			// The CLI values here: the receiver and every value a CLI
			// constructor or child returned.
			values := map[string]bool{cliReceiver(function): true}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				var targets []ast.Expr
				switch node := node.(type) {
				case *ast.AssignStmt:
					targets = node.Lhs
					for index, value := range node.Rhs {
						if call, ok := value.(*ast.CallExpr); ok && index < len(node.Lhs) && cliConstructor(call.Fun) {
							if ident, ok := node.Lhs[index].(*ast.Ident); ok {
								values[ident.Name] = true
							}
						}
					}
				case *ast.IncDecStmt:
					targets = []ast.Expr{node.X}
				}
				for _, target := range targets {
					selector, ok := target.(*ast.SelectorExpr)
					if !ok || !fields[selector.Sel.Name] {
						continue
					}
					switch operand := selector.X.(type) {
					case *ast.Ident:
						ok = values[operand.Name]
					case *ast.SelectorExpr:
						ok = operand.Sel.Name == "cli" || operand.Sel.Name == "CLI" || operand.Sel.Name == "engine"
					default:
						ok = false
					}
					if ok {
						t.Errorf("%s:%s assigns engine field %s", base, function.Name.Name, selector.Sel.Name)
					}
				}
				return true
			})
		}
	}
}

// cliReceiver is the receiver name of a *CLI method, or "".
func cliReceiver(function *ast.FuncDecl) string {
	if function.Recv == nil || len(function.Recv.List[0].Names) == 0 {
		return ""
	}
	if star, ok := function.Recv.List[0].Type.(*ast.StarExpr); ok {
		if ident, ok := star.X.(*ast.Ident); ok && ident.Name == "CLI" {
			return function.Recv.List[0].Names[0].Name
		}
	}
	return ""
}

// cliConstructor is a call that returns a CLI value.
func cliConstructor(function ast.Expr) bool {
	name := ""
	switch function := function.(type) {
	case *ast.Ident:
		name = function.Name
	case *ast.SelectorExpr:
		name = function.Sel.Name
	}
	switch name {
	case "New", "newCLI", "child", "rpcOperation", "hardCleanupOperation", "serviceContextReader", "releaseActivationOperation":
		return true
	}
	return false
}

// A CLI value is copied only by child, which decides per role what the copy
// shares with its parent.
func TestCLICopiesOnlyThroughChild(t *testing.T) {
	for base, file := range cliProductionFiles(t) {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil || base == "child.go" && function.Name.Name == "child" {
				continue
			}
			receiver := cliReceiver(function)
			ast.Inspect(function.Body, func(node ast.Node) bool {
				star, ok := node.(*ast.StarExpr)
				if !ok {
					return true
				}
				switch operand := star.X.(type) {
				case *ast.Ident:
					if receiver != "" && operand.Name == receiver {
						t.Errorf("%s:%s copies the CLI outside child", base, function.Name.Name)
					}
				case *ast.SelectorExpr:
					if operand.Sel.Name == "cli" || operand.Sel.Name == "CLI" {
						t.Errorf("%s:%s copies the CLI outside child", base, function.Name.Name)
					}
				}
				return true
			})
		}
	}
}

// The environment entries this process both sets and reads have typed
// accessors; only they index the invocation environment by those names.
func TestCLIEnvironmentFactsUseTypedAccessors(t *testing.T) {
	files := cliProductionFiles(t)
	keys := map[string]bool{}
	for _, declaration := range files["invocation_env.go"].Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.CONST {
			continue
		}
		for _, spec := range general.Specs {
			for _, value := range spec.(*ast.ValueSpec).Values {
				if literal, ok := value.(*ast.BasicLit); ok {
					name, _ := strconv.Unquote(literal.Value)
					keys[name] = true
				}
			}
		}
	}
	if len(keys) == 0 {
		t.Fatal("invocation_env.go declares no environment facts")
	}
	for base, file := range files {
		if base == "invocation_env.go" {
			continue
		}
		ast.Inspect(file, func(node ast.Node) bool {
			index, ok := node.(*ast.IndexExpr)
			if !ok {
				return true
			}
			selector, ok := index.X.(*ast.SelectorExpr)
			literal, isLiteral := index.Index.(*ast.BasicLit)
			if !ok || !isLiteral || selector.Sel.Name != "env" && selector.Sel.Name != "baseEnv" {
				return true
			}
			if name, _ := strconv.Unquote(literal.Value); keys[name] {
				t.Errorf("%s indexes the invocation environment by %s; use its typed accessor", base, name)
			}
			return true
		})
	}
}

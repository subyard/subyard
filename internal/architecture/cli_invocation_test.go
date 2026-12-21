package architecture

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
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

// typedCLI type-checks the production files of internal/cli against the
// export data go list builds for its imports.
func typedCLI(t *testing.T) (*token.FileSet, map[*ast.File]string, *types.Info, *types.Package) {
	t.Helper()
	list := exec.Command("go", "list", "-export", "-deps", "-json=ImportPath,Export", "../cli")
	output, err := list.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	exports := map[string]string{}
	decoder := json.NewDecoder(bytes.NewReader(output))
	for decoder.More() {
		var entry struct{ ImportPath, Export string }
		if err := decoder.Decode(&entry); err != nil {
			t.Fatal(err)
		}
		exports[entry.ImportPath] = entry.Export
	}
	fset := token.NewFileSet()
	paths, err := filepath.Glob(filepath.Join("..", "cli", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	names := map[*ast.File]string{}
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		names[parsed] = filepath.Base(path)
		files = append(files, parsed)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	config := types.Config{Importer: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		export, ok := exports[path]
		if !ok || export == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(export)
	})}
	pkg, err := config.Check("github.com/Subyard/Subyard/internal/cli", fset, files, info)
	if err != nil {
		t.Fatal(err)
	}
	return fset, names, info, pkg
}

// eachFunction visits every function body of the files, with its name.
func eachFunction(files map[*ast.File]string, visit func(base, name string, body *ast.BlockStmt)) {
	for file, base := range files {
		for _, declaration := range file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
				visit(base, function.Name.Name, function.Body)
			}
		}
	}
}

// The CLI engine is fixed for the process: only its constructor assigns an
// engine field, or the engine itself, of any CLI value. Reads through an
// address, such as config.LoadOptions.Catalog, are not writes.
func TestCLIEngineIsAssignedOnlyByItsConstructor(t *testing.T) {
	_, files, info, pkg := typedCLI(t)
	cliType := pkg.Scope().Lookup("CLI").Type()
	engineType := pkg.Scope().Lookup("engine").Type()
	engineIndex := -1
	structure := cliType.Underlying().(*types.Struct)
	for index := range structure.NumFields() {
		if structure.Field(index).Name() == "engine" {
			engineIndex = index
		}
	}
	if engineIndex < 0 {
		t.Fatal("CLI embeds no engine")
	}
	isCLI := func(value types.Type) bool {
		if pointer, ok := value.(*types.Pointer); ok {
			value = pointer.Elem()
		}
		return types.Identical(value, cliType)
	}
	isEngine := func(value types.Type) bool {
		if pointer, ok := value.(*types.Pointer); ok {
			value = pointer.Elem()
		}
		return types.Identical(value, engineType)
	}
	eachFunction(files, func(base, name string, body *ast.BlockStmt) {
		if base == "cli.go" && name == "newCLI" {
			return
		}
		ast.Inspect(body, func(node ast.Node) bool {
			var targets []ast.Expr
			switch node := node.(type) {
			case *ast.AssignStmt:
				targets = node.Lhs
			case *ast.IncDecStmt:
				targets = []ast.Expr{node.X}
			}
			for _, target := range targets {
				selector, ok := target.(*ast.SelectorExpr)
				if !ok {
					continue
				}
				selection := info.Selections[selector]
				if selection == nil || selection.Kind() != types.FieldVal {
					continue
				}
				receiver := selection.Recv()
				if isEngine(receiver) || isCLI(receiver) && selection.Index()[0] == engineIndex {
					t.Errorf("%s:%s assigns engine field %s", base, name, selector.Sel.Name)
				}
			}
			return true
		})
	})
}

// A CLI value is copied only by child, which decides per role what the copy
// shares with its parent: no other code dereferences a *CLI or builds a CLI
// value outside its constructor.
func TestCLICopiesOnlyThroughChild(t *testing.T) {
	_, files, info, pkg := typedCLI(t)
	cliType := pkg.Scope().Lookup("CLI").Type()
	eachFunction(files, func(base, name string, body *ast.BlockStmt) {
		if base == "child.go" && name == "child" {
			return
		}
		ast.Inspect(body, func(node ast.Node) bool {
			var value ast.Expr
			switch node := node.(type) {
			case *ast.StarExpr:
				value = node
			case *ast.CompositeLit:
				if base == "cli.go" && name == "newCLI" {
					return true
				}
				value = node
			default:
				return true
			}
			if typed, ok := info.Types[value]; ok && typed.IsValue() && types.Identical(typed.Type, cliType) {
				t.Errorf("%s:%s copies a CLI value outside child", base, name)
			}
			return true
		})
	})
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

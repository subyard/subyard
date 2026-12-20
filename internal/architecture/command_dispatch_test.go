package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/command"
)

// The registry handler column is private to internal/command: a command
// definition exposes its typed family, never the raw handler token.
func TestCommandHandlerColumnIsPrivate(t *testing.T) {
	definition := reflect.TypeFor[command.Definition]()
	for index := range definition.NumField() {
		field := definition.Field(index)
		if field.Name == "Handler" || field.IsExported() && field.Type.Kind() == reflect.String && strings.Contains(strings.ToLower(field.Name), "handler") {
			t.Errorf("command.Definition exposes the handler column as %s", field.Name)
		}
	}
	if field, ok := definition.FieldByName("Family"); !ok || field.Type != reflect.TypeFor[command.Family]() {
		t.Error("command.Definition has no typed family")
	}
}

// Argv is read by the grammar: the CLI reads its command line only in the
// grammar stage, and the later invocation stages decide by the typed Request,
// never by comparing argument tokens. No CLI file searches arguments for a
// token; the grammar names each such predicate. Handler leaf parsers still
// compare the tokens of their own payload.
func TestCLIArgvOnlyInGrammar(t *testing.T) {
	root := filepath.Join("..", "cli")
	files, err := filepath.Glob(filepath.Join(root, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	grammarStages := []string{"grammarStage", "internalEntry"}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		base := filepath.Base(path)
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			site := base + ":" + function.Name.Name
			grammarStage := base == "invocation.go" && slices.Contains(grammarStages, function.Name.Name)
			assigned := map[ast.Expr]bool{}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.AssignStmt:
					for _, target := range node.Lhs {
						assigned[target] = true
					}
				case *ast.SelectorExpr:
					if inner, ok := node.X.(*ast.SelectorExpr); ok && node.Sel.Name == "Arguments" && inner.Sel.Name == "options" &&
						!assigned[node] && !grammarStage {
						t.Errorf("%s reads the command line outside the grammar stage", site)
					}
				case *ast.BinaryExpr:
					if base == "invocation.go" && !grammarStage && (node.Op == token.EQL || node.Op == token.NEQ) && (flagLiteral(node.X) || flagLiteral(node.Y)) {
						t.Errorf("%s compares an argument token", site)
					}
				case *ast.CaseClause:
					for _, value := range node.List {
						if base == "invocation.go" && !grammarStage && flagLiteral(value) {
							t.Errorf("%s switches on an argument token", site)
						}
					}
				case *ast.CallExpr:
					if selector, ok := node.Fun.(*ast.SelectorExpr); ok && !grammarStage &&
						selector.Sel.Name == "Contains" && slices.ContainsFunc(node.Args, flagLiteral) {
						t.Errorf("%s searches the arguments for a token", site)
					}
				}
				return true
			})
		}
	}
}

func flagLiteral(expression ast.Expr) bool {
	literal, ok := expression.(*ast.BasicLit)
	return ok && literal.Kind == token.STRING && strings.HasPrefix(literal.Value, `"-`)
}

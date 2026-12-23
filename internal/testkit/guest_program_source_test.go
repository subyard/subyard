package testkit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Discover constant program operands so adding an inline command does not
// require updating the size test. Composed operands are checked where the
// production code constructs them.
func TestInlineProgramSizes(t *testing.T) {
	root := "../.."
	files := token.NewFileSet()
	for _, tree := range []string{"internal", "config"} {
		err := filepath.WalkDir(filepath.Join(root, tree), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(files, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				var args []ast.Expr
				switch expression := node.(type) {
				case *ast.CallExpr:
					args = expression.Args
				case *ast.CompositeLit:
					args = expression.Elts
				}
				for i, arg := range args {
					switch filepath.Base(inlineString(arg)) {
					case "sh", "bash", "python3":
						for j := i + 1; j+1 < len(args); j++ {
							flag := inlineString(args[j])
							if !strings.HasPrefix(flag, "-") {
								break
							}
							if flag == "-c" || flag == "-ec" || flag == "-lc" {
								if program, ok := inlineProgram(args[j+1]); ok {
									CheckGuestProgramSize(t, files.Position(args[j+1].Pos()).String(), program)
								}
								break
							}
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Resolve literals, concatenation and simple declarations in the same file.
func inlineString(expression ast.Expr) string {
	value, _ := inlineProgram(expression)
	return value
}

func inlineProgram(expression ast.Expr) (string, bool) {
	switch expression := expression.(type) {
	case *ast.BasicLit:
		if expression.Kind == token.STRING {
			value, err := strconv.Unquote(expression.Value)
			return value, err == nil
		}
	case *ast.BinaryExpr:
		if expression.Op == token.ADD {
			left, leftOK := inlineProgram(expression.X)
			right, rightOK := inlineProgram(expression.Y)
			return left + right, leftOK && rightOK
		}
	case *ast.Ident:
		if expression.Obj != nil {
			switch declaration := expression.Obj.Decl.(type) {
			case *ast.ValueSpec:
				if len(declaration.Names) == 1 && len(declaration.Values) == 1 {
					return inlineProgram(declaration.Values[0])
				}
			case *ast.AssignStmt:
				if len(declaration.Lhs) == 1 && len(declaration.Rhs) == 1 {
					return inlineProgram(declaration.Rhs[0])
				}
			}
		}
	}
	return "", false
}

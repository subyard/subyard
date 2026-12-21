package architecture

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"testing"
)

func TestCLIRecoveryAdmissionBelongsToPreparedExecution(t *testing.T) {
	fset, files, info, pkg := typedCLI(t)
	cliReceiver := types.NewPointer(pkg.Scope().Lookup("CLI").Type())
	preparedReceiver := types.NewPointer(pkg.Scope().Lookup("preparedCommand").Type())
	for file := range files {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			receiver := info.Defs[function.Name].Type().(*types.Signature).Recv()
			ast.Inspect(function.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				callee, ok := info.Uses[selector.Sel].(*types.Func)
				if !ok || callee.Pkg() == nil {
					return true
				}
				var argument int
				var allowed bool
				switch {
				case callee.Pkg().Path() == "github.com/Subyard/Subyard/internal/uninstall" && callee.Name() == "Admit":
					argument = 3
					allowed = function.Name.Name == "acquireOwnerMutation" && receiver != nil && types.Identical(receiver.Type(), cliReceiver)
				case callee.Name() == "acquireOwnerMutation" && callee.Pkg() == pkg:
					argument = 2
					if info.Selections[selector].Kind() == types.MethodExpr {
						argument++
					}
					allowed = function.Name.Name == "Execute" && receiver != nil && types.Identical(receiver.Type(), preparedReceiver)
				default:
					return true
				}
				value := info.Types[call.Args[argument]].Value
				if !allowed && (value == nil || !constant.Compare(value, token.EQL, constant.MakeBool(false))) {
					t.Errorf("%s: %s passes recovery authority to %s", fset.Position(call.Pos()), function.Name.Name, callee.Name())
				}
				return true
			})
		}
	}
}

package architecture

import (
	"go/ast"
	"go/types"
	"maps"
	"slices"
	"testing"
)

// callAdmissionWriters set an invocation's own call parameters while it is
// admitted: the invocation stages, the entry that recovers before them, the
// release gate admissions and an RPC operation's admission.
var callAdmissionWriters = map[string][]string{
	"admission.go:admitRPCOperation":                              {"gateAdmitted"},
	"admission.go:admitReleaseGate":                               {"gateAdmitted"},
	"admission.go:admitTeardownGate":                              {"gateAdmitted"},
	"admission.go:admitTeardownInvocation":                        {"allowResetYard", "gateAdmitted"},
	"cli.go:Handle":                                               {"gateAdmitted"},
	"invocation.go:admitStage":                                    {"suppressAudit", "yardStateDispatch"},
	"invocation.go:earlyStage":                                    {"gateAdmitted", "localMetadataDiagnostics"},
	"invocation.go:gateStage":                                     {"gateAdmitted", "registeredInitMigrated"},
	"invocation.go:grammarStage":                                  {"argvJSON"},
	"invocation.go:internalEntry":                                 {"gateAdmitted"},
	"invocation.go:run":                                           {"gateAdmitted", "localMetadataDiagnostics", "suppressAudit", "updateProgress"},
	"invocation.go:scopeStage":                                    {"gateAdmitted"},
	"invocation.go:selectServiceStage":                            {"suppressAudit"},
	"registered_yard_migration.go:finishRegisteredInitMigrations": {"gateAdmitted", "profileOfferSuppressed"},
	"teardown_full_apply.go:runFullTeardownRecovery":              {"fullTeardownRecovery"},
}

// callParameterWritersAfterAdmission still set a call parameter of their own
// invocation after admission, while it prepares or executes. The list only
// shrinks: such a value belongs in the admission, a child's construction or
// the prepared command.
var callParameterWritersAfterAdmission = map[string][]string{
	"prepared_command.go:prepareCommand":         {"serviceSelection"},
	"prepared_command.go:prepareOrdinaryInit":    {"initDefaultIsolation"},
	"prepared_command_cli.go:runPreparedCommand": {"operationAssumeYes"},
	"release_transition.go:runReleaseTransition": {"migrationOperatorInput"},
	"resource_commands.go:runResourceCommand":    {"resourceSessionTransport", "resourceWire"},
	"services.go:resolveServiceContext":          {"allowResetYard"},
	"services.go:selectServiceInvocation":        {"serviceExpectedOwner", "serviceRemote", "serviceSelection"},
}

// An invocation's call parameters are fixed once it is admitted. A write
// through the method's own receiver, or through the CLI of a prepared or
// planned command, is a write to the running invocation; a write to a child
// or a new CLI is that invocation's construction. Call resources may change.
func TestCallParametersAreFixedAfterAdmission(t *testing.T) {
	_, files, info, pkg := typedCLI(t)
	state, ok := pkg.Scope().Lookup("callState").Type().Underlying().(*types.Struct)
	if !ok {
		t.Fatal("callState is not a struct")
	}
	parameters := map[*types.Var]bool{}
	for index := range state.NumFields() {
		if field := state.Field(index); !field.Embedded() {
			parameters[field] = true
		}
	}
	actual := map[string][]string{}
	for file, base := range files {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			own := ownInvocationNames(function)
			ast.Inspect(function.Body, func(node ast.Node) bool {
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
					field, _ := selection.Obj().(*types.Var)
					if !parameters[field] || !ownInvocation(selector.X, own) {
						continue
					}
					name := base + ":" + function.Name.Name
					if !slices.Contains(actual[name], field.Name()) {
						actual[name] = append(actual[name], field.Name())
					}
				}
				return true
			})
		}
	}
	expected := maps.Clone(callAdmissionWriters)
	for name, fields := range callParameterWritersAfterAdmission {
		expected[name] = append(slices.Clone(expected[name]), fields...)
	}
	for _, name := range slices.Sorted(maps.Keys(actual)) {
		for _, field := range actual[name] {
			if !slices.Contains(expected[name], field) {
				t.Errorf("%s sets call parameter %s of its own invocation; set it at admission or on a child", name, field)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(expected)) {
		for _, field := range expected[name] {
			if !slices.Contains(actual[name], field) {
				t.Errorf("%s no longer sets call parameter %s; remove it from the list", name, field)
			}
		}
	}
}

// ownInvocationNames are the names that hold the running invocation in a
// function: its receiver, its *CLI parameters and locals taken from the CLI
// field of a prepared or planned command.
func ownInvocationNames(function *ast.FuncDecl) map[string]bool {
	names := map[string]bool{}
	if function.Recv != nil {
		for _, field := range function.Recv.List {
			for _, name := range field.Names {
				names[name.Name] = true
			}
		}
	}
	for _, field := range function.Type.Params.List {
		if isCLIPointer(field.Type) {
			for _, name := range field.Names {
				names[name.Name] = true
			}
		}
	}
	ast.Inspect(function.Body, func(node ast.Node) bool {
		if assign, ok := node.(*ast.AssignStmt); ok && len(assign.Lhs) == len(assign.Rhs) {
			for index, value := range assign.Rhs {
				if selector, ok := value.(*ast.SelectorExpr); ok && selector.Sel.Name == "CLI" {
					if identifier, ok := assign.Lhs[index].(*ast.Ident); ok {
						names[identifier.Name] = true
					}
				}
			}
		}
		return true
	})
	return names
}

func isCLIPointer(expression ast.Expr) bool {
	star, ok := expression.(*ast.StarExpr)
	if !ok {
		return false
	}
	identifier, ok := star.X.(*ast.Ident)
	return ok && identifier.Name == "CLI"
}

// ownInvocation reports a selector base that names the running invocation.
func ownInvocation(base ast.Expr, own map[string]bool) bool {
	switch base := base.(type) {
	case *ast.Ident:
		return own[base.Name]
	case *ast.SelectorExpr:
		return base.Sel.Name == "CLI"
	}
	return false
}

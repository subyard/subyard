package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/transport"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestExactRPCPlanBindingAndSingleUse(t *testing.T) {
	for _, kind := range []string{"success", "tampered", "other-session", "stopped"} {
		t.Run(kind, func(t *testing.T) {
			_, cli, incus, runtime, path, _ := newIntegrationFixture(t, "CODING_TOOL_INTEGRATIONS=\n")
			runtime.plan.Scope = "subyard/yard:owned integration fixtures"
			loaded, err := cli.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			handler := &rpcHandler{cli: cli, loaded: loaded}
			defer handler.closePlans()
			value, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.plan", OperationID: "exact-test", Params: json.RawMessage(`{"command":"integration","arguments":["enable","codex"],"exact":true,"stepSchema":1}`)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			plan := value.(appoperation.ExactPlan)
			if plan.Schema != 1 || plan.StepSchema != 1 || len(plan.Plan.Steps) == 0 || len(plan.Digest) != 64 || !plan.ExpiresAt.After(time.Now()) {
				t.Fatalf("invalid binding: %#v", plan)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			digest := plan.Digest
			switch kind {
			case "tampered":
				digest = strings.Repeat("0", 64)
			case "other-session":
				handler = &rpcHandler{cli: cli, loaded: loaded}
				defer handler.closePlans()
			case "stopped":
				instance := incus.Instances["subyard/yard"]
				instance.Status = "Stopped"
				incus.Instances["subyard/yard"] = instance
			}
			params, _ := json.Marshal(map[string]any{"confirmed": true, "digest": digest})
			_, err = handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: "exact-test", Params: params}, nil)
			if kind == "success" {
				if err != nil || runtime.applied != 1 {
					t.Fatalf("execute: %v applies=%d", err, runtime.applied)
				}
			} else {
				if err == nil || runtime.applied != 0 {
					t.Fatalf("unsafe execution: %v applies=%d", err, runtime.applied)
				}
				after, _ := os.ReadFile(path)
				if string(after) != string(before) {
					t.Fatal("failed binding changed desired settings")
				}
			}
			_, err = handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: "exact-test", Params: params}, nil)
			var fault *rpc.Error
			if !errors.As(err, &fault) || fault.Code != "plan_not_found" {
				t.Fatalf("plan reusable after attempt: %v", err)
			}
		})
	}
}

func TestExactRPCRequiresCapabilityAndDiscardsOnDisconnect(t *testing.T) {
	_, cli, _, runtime, path, _ := newIntegrationFixture(t, "CODING_TOOL_INTEGRATIONS=\n")
	runtime.plan.Scope = "subyard/yard:owned integration fixtures"
	loaded, err := cli.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: cli, loaded: loaded}
	_, err = handler.Handle(context.Background(), rpc.Call{Method: "operation.plan", OperationID: "legacy", Params: json.RawMessage(`{"command":"integration","arguments":["enable","codex"]}`)}, nil)
	var fault *rpc.Error
	if !errors.As(err, &fault) || fault.Code != "exact_plan_required" {
		t.Fatalf("legacy plan accepted: %v", err)
	}
	before, _ := os.ReadFile(path)
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		err := (rpc.Session{Capabilities: rpc.CapabilitiesForSession("workspace"), Handler: handler}).Serve(context.Background(), server, server)
		handler.closePlans()
		done <- err
	}()
	session := transport.NewOwnerSession(rpc.NewCodec(client, client), client.Close)
	if err = session.Negotiate(context.Background()); err != nil {
		t.Fatal(err)
	}
	var plan appoperation.ExactPlan
	if err = session.Call(context.Background(), "operation.plan", "disconnect", map[string]any{"command": "integration", "arguments": []string{"enable", "codex"}, "exact": true, "stepSchema": 1}, &plan); err != nil {
		t.Fatal(err)
	}
	_ = session.Close()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session leaked after disconnect")
	}
	after, _ := os.ReadFile(path)
	if len(handler.plans) != 0 || len(handler.exactPlans) != 0 || runtime.applied != 0 || string(before) != string(after) {
		t.Fatal("disconnect retained plan or mutated settings")
	}
}

func TestRemoteIntegrationUsesOneOwnerRPCSession(t *testing.T) {
	for _, kind := range []string{"provision", "provision-disconnect", "accept", "ssh-trust-denied", "owner-clock-ahead", "owner-clock-behind", "no-op", "preconfirmed-prompt", "decline", "old-owner", "exact-envelope-only", "disconnect", "status", "rpc-status", "rpc-status-unmanaged", "rpc-status-unknown-state", "rpc-status-wrong-yard", "rpc-status-invalid-health"} {
		t.Run(kind, func(t *testing.T) {
			selection := "CODING_TOOL_INTEGRATIONS=\n"
			if kind == "no-op" {
				selection = "CODING_TOOL_INTEGRATIONS='codex'\n"
			}
			_, cli, _, runtime, _, output := newIntegrationFixture(t, selection)
			runtime.plan.Scope = "subyard/yard:owned integration fixtures"
			if kind == "no-op" {
				runtime.plan.Changed = false
				runtime.plan.Steps = nil
			}
			ownerArgs := []string{"enable", "codex"}
			owner, err := prepareIntegrationTest(t, cli, ownerArgs...)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(kind, "provision") {
				writeProvisionProfile(t, cli.options.RepositoryRoot, "sample")
				cli, err = New(cli.options)
				if err != nil {
					t.Fatal(err)
				}
				cli.options.InitPlatform = newInitPlatformFixture()
				loaded, err := cli.loadContext("default")
				if err != nil {
					t.Fatal(err)
				}
				definition, _ := cli.manifest.Lookup("provision")
				ownerArgs = []string{"sample"}
				owner, err = admitPreparedFixture(cli).prepareCommand(context.Background(), prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: ownerArgs})
				if err != nil {
					t.Fatal(err)
				}
				// The controller must never use this local init platform.
				cli.options.InitPlatform = &initPlatformFixture{preflightErr: errors.New("controller init is forbidden")}
			}
			if kind == "no-op" && (!owner.Plan.Confirmed || owner.Plan.Confirmation != domain.ConfirmationNever || !operationPlanNoOp(owner.Plan)) {
				t.Fatalf("fixture did not produce a native no-op plan: %#v", owner.Plan)
			}
			if kind == "preconfirmed-prompt" {
				authorizePreparedFixture(owner)
			}
			ownerNow := time.Now()
			if kind == "owner-clock-ahead" {
				ownerNow = ownerNow.Add(10 * time.Minute)
			} else if kind == "owner-clock-behind" {
				ownerNow = ownerNow.Add(-10 * time.Minute)
			}
			envelope := bindExactOperationPlan(owner, ownerNow)
			fixture, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			folder := testkit.TempDir(t)
			writeCLIFile(t, filepath.Join(folder, "plan.json"), string(fixture), 0600)
			writeCLIFile(t, filepath.Join(folder, "ssh"), `#!/usr/bin/python3
import json,os,struct,sys
root=os.path.dirname(sys.argv[0])
kind=os.environ['EXACT_RPC_KIND']
with open(root+'/calls','a') as out: out.write('session '+repr(sys.argv[1:])+'\n')
def send(req,result):
 data=json.dumps({'version':1,'type':'response','id':req['id'],'operationId':req.get('operationId',''),'result':result}).encode()
 sys.stdout.buffer.write(struct.pack('>I',len(data))+data);sys.stdout.buffer.flush()
while True:
 header=sys.stdin.buffer.read(4)
 if not header: break
 req=json.loads(sys.stdin.buffer.read(struct.unpack('>I',header)[0]))
 if 'deadline' in req:sys.exit(8)
 method=req['method']
 with open(root+'/calls','a') as out: out.write(method+'\n')
 if method=='rpc.negotiate':send(req,{'capabilities':[] if kind=='old-owner' else ['operation-exact-plan-v1'] if kind=='exact-envelope-only' else ['operation-exact-plan-v1','operation-steps-v1']})
 elif method=='operation.plan':
  with open(root+'/plan.json') as source:plan=json.load(source)
  expected={'command':'provision','arguments':['sample'],'exact':True,'stepSchema':1} if kind.startswith('provision') else {'command':'integration','arguments':['enable','codex'],'exact':True,'stepSchema':1}
  if req['params']!=expected:sys.exit(4)
  send(req,plan)
  if kind.endswith('disconnect'):sys.exit(0)
 elif method=='operation.execute':
  if req['params']!={'confirmed':True,'digest':plan['digest']}:sys.exit(5)
  send(req,{'plan':plan['plan'],'result':{'schema':1,'operationId':req['operationId'],'status':'ok'}})
 elif method=='integration.status':
  if not req['params'].get('ownerOnly'):sys.exit(7)
  status={'yard':'other' if kind=='rpc-status-wrong-yard' else 'default','selection':{'present':True},'observed':{'rpc-status-unmanaged':'unmanaged','rpc-status-unknown-state':'other'}.get(kind,'stopped')}
  if kind=='rpc-status-invalid-health':status['health']={'unselected':'ready'}
  send(req,status)
 else:sys.exit(6)
`, 0700)
			t.Setenv("PATH", folder+":"+os.Getenv("PATH"))
			cli.env["PATH"] = os.Getenv("PATH")
			cli.env["EXACT_RPC_KIND"] = kind
			prompt := &testkit.Prompt{Answers: []bool{kind != "decline"}}
			cli.options.Prompt = prompt
			loaded := owner.Loaded
			loaded.Context.AccessKind = domain.AccessRemote
			loaded.Context.OwnerEndpoint = "synthetic-owner"
			loaded.Context.OwnerYardName = "default"
			if strings.HasPrefix(kind, "rpc-status") {
				handler := &rpcHandler{cli: cli, loaded: loaded}
				beforeOperation := cli.env["SUBYARD_OPERATION_ID"]
				result, err := handler.Handle(context.Background(), rpc.Call{
					Method: "integration.status", OperationID: "controller-status", Params: json.RawMessage(`{}`),
				}, nil)
				observed := "stopped"
				if kind == "rpc-status-unmanaged" {
					observed = "unmanaged"
				}
				if kind == "rpc-status-wrong-yard" || kind == "rpc-status-invalid-health" || kind == "rpc-status-unknown-state" {
					if err == nil || !strings.Contains(err.Error(), "invalid integration") {
						t.Fatalf("mismatched owner status accepted: %v", err)
					}
				} else if err != nil || result.(integrationStatus).Observed != observed {
					t.Fatalf("RPC used controller status instead of owner: result=%#v err=%v", result, err)
				}
				if cli.env["SUBYARD_OPERATION_ID"] != beforeOperation || runtime.applied != 0 || len(prompt.Requests) != 0 {
					t.Fatal("RPC status changed controller state or prompted")
				}
				calls, err := os.ReadFile(filepath.Join(folder, "calls"))
				if err != nil || strings.Count(string(calls), "session ") != 1 || !strings.Contains(string(calls), "integration.status") || strings.Contains(string(calls), "operation.plan") {
					t.Fatalf("RPC status did not use one read-only session: %s err=%v", calls, err)
				}
				_, err = handler.Handle(context.Background(), rpc.Call{
					Method: "integration.status", Params: json.RawMessage(`{"ownerOnly":true}`),
				}, nil)
				var fault *rpc.Error
				if !errors.As(err, &fault) || fault.Code != "remote_owner_required" {
					t.Fatalf("remote status allowed recursive owner forwarding: %v", err)
				}
				return
			}
			args := ownerArgs
			if kind == "status" {
				args = []string{"status"}
			}
			trustCalls := 0
			ctx := transport.WithSSHTrust(context.Background(), func(_ context.Context, program, target string) ([]string, error) {
				trustCalls++
				if program != "ssh" || target != "synthetic-owner" {
					t.Fatalf("wrong trust target: %s %s", program, target)
				}
				if kind == "ssh-trust-denied" {
					return nil, domain.ErrOperationDeclined
				}
				return []string{"-o", "HostKeyAlias=reviewed-owner"}, nil
			})
			prepared, err := admitPreparedFixture(cli).prepareCommand(ctx, prepareCommandRequest{Loaded: loaded, Definition: owner.Definition, Arguments: args, ReadOnly: kind == "status"})
			if trustCalls != 1 {
				t.Fatalf("SSH trust checks: %d", trustCalls)
			}
			if kind == "ssh-trust-denied" {
				if !errors.Is(err, domain.ErrOperationDeclined) {
					t.Fatalf("trust refusal lost: %v", err)
				}
				if _, err := os.Stat(filepath.Join(folder, "calls")); !os.IsNotExist(err) {
					t.Fatal("owner RPC started before SSH trust")
				}
				return
			}
			if kind == "old-owner" || kind == "exact-envelope-only" || kind == "preconfirmed-prompt" {
				if err == nil {
					t.Fatalf("unsafe owner plan accepted: %s", kind)
				}
				if kind == "exact-envelope-only" {
					calls, readErr := os.ReadFile(filepath.Join(folder, "calls"))
					if readErr != nil || strings.Contains(string(calls), "operation.plan") || strings.Contains(string(calls), "operation.execute") || runtime.applied != 0 || len(prompt.Requests) != 0 {
						t.Fatalf("envelope-only owner reached mutation preparation: calls=%s err=%v", calls, readErr)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Close()
			code := cli.runPreparedCommand(context.Background(), prepared, false)
			want := 0
			if kind == "decline" || strings.HasSuffix(kind, "disconnect") {
				want = 1
			}
			// The owner's runs are read through the controller's name of the yard.
			if hint := "run: " + cli.options.Program + " -Y " + loaded.Context.YardName + " logs --runs\n"; strings.Contains(output.String(), hint) != (kind == "provision-disconnect") {
				t.Fatalf("hint %q in output=%s", hint, output.String())
			}
			if code != want {
				t.Fatalf("exit=%d want=%d output=%s", code, want, output.String())
			}
			calls, err := os.ReadFile(filepath.Join(folder, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(calls), "session ") != 1 || strings.Contains(string(calls), "'enable'") {
				t.Fatalf("raw replay or multiple sessions: %s", calls)
			}
			if !strings.Contains(string(calls), "HostKeyAlias=reviewed-owner") {
				t.Fatal("owner RPC lost verified SSH options")
			}
			wantPrompts := 1
			if kind == "status" || kind == "no-op" {
				wantPrompts = 0
			}
			if len(prompt.Requests) != wantPrompts || runtime.applied != 0 {
				t.Fatalf("controller prompts=%d local applies=%d", len(prompt.Requests), runtime.applied)
			}
			if kind == "decline" && strings.Contains(string(calls), "operation.execute") {
				t.Fatal("declined plan executed")
			}
			if kind == "no-op" && !strings.Contains(string(calls), "operation.execute") {
				t.Fatal("no-op skipped the owner live recheck")
			}
			if kind == "status" && strings.Contains(string(calls), "operation.plan") {
				t.Fatal("status planned a mutation")
			}
		})
	}
}

// A framed owner accepts one exact operation, retains the reviewed native scope,
// and requires its digest on execution. It never launches controller handlers.
func writeStructuredOwnerFixture(t *testing.T, folder, command string, arguments []string, steps []domain.OperationStep, consequence string) string {
	t.Helper()
	plan := appoperation.ExactPlan{Schema: 1, StepSchema: 1, Digest: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(time.Minute), Plan: domain.OperationPlan{Command: command, Effect: domain.CommandMutate, Target: domain.TargetLocalOwner, Confirmation: domain.ConfirmationPromptDefaultYes, Consequences: []string{consequence}, Steps: steps}}
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(folder, "owner-plan.json"), string(payload), 0600)
	params, err := json.Marshal(map[string]any{"command": command, "arguments": arguments, "exact": true, "stepSchema": 1})
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(folder, "owner-params.json"), string(params), 0600)
	writeCLIFile(t, filepath.Join(folder, "owner.py"), `import json,os,struct,sys
root=os.path.dirname(sys.argv[0])
with open(root+'/owner-plan.json') as source: plan=json.load(source)
with open(root+'/owner-params.json') as source: expected=json.load(source)
executed=False
with open(root+'/owner-calls','a') as out:out.write('session '+repr(sys.argv[1:])+'\n')
def send(req,result):
 data=json.dumps({'version':1,'type':'response','id':req['id'],'operationId':req.get('operationId',''),'result':result}).encode()
 sys.stdout.buffer.write(struct.pack('>I',len(data))+data);sys.stdout.buffer.flush()
while True:
 header=sys.stdin.buffer.read(4)
 if not header:break
 req=json.loads(sys.stdin.buffer.read(struct.unpack('>I',header)[0]))
 with open(root+'/owner-calls','a') as out:out.write(json.dumps(req)+'\n')
 if req['method']=='rpc.negotiate':send(req,{'capabilities':['operation-exact-plan-v1','operation-steps-v1','owner-services-v1']})
 elif req['method']=='operation.plan':
  if req['params']!=expected:sys.exit(4)
  plan['plan']['operationId']=req['operationId'];send(req,plan)
 elif req['method']=='operation.execute':
  if executed or req['operationId']!=plan['plan']['operationId'] or req['params']!={'confirmed':True,'digest':plan['digest']}:sys.exit(5)
  executed=True
  plan['plan']['confirmed']=True
  send(req,{'plan':plan['plan'],'result':{'schema':1,'operationId':req['operationId'],'status':'ok'}})
 else:sys.exit(6)
`, 0600)
	writeCLIFile(t, filepath.Join(folder, "ssh"), "#!/bin/sh\n"+trustedSSHMock(t)+"\nexec python3 '"+filepath.Join(folder, "owner.py")+"' \"$@\"\n", 0700)
	return filepath.Join(folder, "owner-calls")
}

func TestOwnerRPCPlanEnvelope(t *testing.T) {
	valid := appoperation.ExactPlan{Schema: 1, StepSchema: 1, Digest: strings.Repeat("a", 64), ExpiresAt: time.Unix(1, 0), Plan: domain.OperationPlan{OperationID: "envelope", Command: "sync", Target: domain.TargetLocalOwner, Effect: domain.CommandMutate, Confirmation: domain.ConfirmationNever, Steps: []domain.OperationStep{{ID: "copy", Target: "owner", Observed: "missing", Desired: "copied", Decision: domain.StepApply, Verify: "content"}}}}
	for _, tc := range []struct {
		name   string
		change func(*appoperation.ExactPlan)
	}{
		{"schema", func(p *appoperation.ExactPlan) { p.Schema = 2 }},
		{"step-schema", func(p *appoperation.ExactPlan) { p.StepSchema = 0 }},
		{"missing-steps", func(p *appoperation.ExactPlan) { p.Plan.Steps = nil }},
		{"operation-id", func(p *appoperation.ExactPlan) { p.Plan.OperationID = "other" }},
		{"command", func(p *appoperation.ExactPlan) { p.Plan.Command = "remove" }},
		{"target", func(p *appoperation.ExactPlan) { p.Plan.Target = "other" }},
		{"effect", func(p *appoperation.ExactPlan) { p.Plan.Effect = "other" }},
		{"digest-encoding", func(p *appoperation.ExactPlan) { p.Digest = strings.Repeat("z", 64) }},
		{"digest-length", func(p *appoperation.ExactPlan) { p.Digest = "ab" }},
		{"expiry-missing", func(p *appoperation.ExactPlan) { p.ExpiresAt = time.Time{} }},
		{"preconfirmed-prompt", func(p *appoperation.ExactPlan) {
			p.Plan.Confirmed = true
			p.Plan.Confirmation = domain.ConfirmationPromptDefaultYes
		}},
		{"malformed-step", func(p *appoperation.ExactPlan) {
			p.Plan.Steps = domain.CloneOperationSteps(p.Plan.Steps)
			p.Plan.Steps[0].Verify = ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := valid
			tc.change(&p)
			if err := appoperation.ValidateOwnerPlan(p, "envelope", "sync"); err == nil {
				t.Fatal("malformed plan accepted")
			}
		})
	}
	// A controller clock must not reject an envelope issued by a skewed owner.
	valid.Plan.Confirmed = true
	if err := appoperation.ValidateOwnerPlan(valid, "envelope", "sync"); err != nil {
		t.Fatal(err)
	}
}

func TestOwnerRPCExecutionEnvelope(t *testing.T) {
	for _, kind := range []string{"ok", "failed", "plan-identity", "result-identity"} {
		t.Run(kind, func(t *testing.T) {
			exact := appoperation.ExactPlan{Digest: strings.Repeat("a", 64), Plan: domain.OperationPlan{OperationID: "execute-envelope"}}
			response := appoperation.OwnerResponse{Plan: exact.Plan, Result: domain.AdapterResult{OperationID: exact.Plan.OperationID, Status: "ok"}}
			switch kind {
			case "failed":
				response.Result.Status = "failed"
			case "plan-identity":
				response.Plan.OperationID = "other"
			case "result-identity":
				response.Result.OperationID = "other"
			}
			var input, output bytes.Buffer
			if err := rpc.NewCodec(nil, &input).Write(rpc.Response{Version: rpc.ProtocolVersion, Type: "response", ID: "operation.execute", OperationID: exact.Plan.OperationID, Result: response}); err != nil {
				t.Fatal(err)
			}
			session := transport.NewOwnerSession(rpc.NewCodec(&input, &output), func() error { return nil })
			got, err := session.Execute(context.Background(), exact)
			if strings.HasSuffix(kind, "identity") {
				if err == nil {
					t.Fatal("mismatched identity accepted")
				}
				return
			}
			if err != nil || got.Result.Status != response.Result.Status {
				t.Fatalf("execute: %#v, %v", got, err)
			}
			request, err := rpc.NewCodec(&output, nil).ReadRequest()
			if err != nil || request.Method != "operation.execute" || request.OperationID != exact.Plan.OperationID {
				t.Fatalf("request: %#v, %v", request, err)
			}
			var params struct {
				Confirmed bool
				Digest    string
			}
			if err := json.Unmarshal(request.Params, &params); err != nil || !params.Confirmed || params.Digest != exact.Digest {
				t.Fatalf("execution binding: %#v, %v", params, err)
			}
		})
	}
}

package agentcore

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// scriptedTransport answers each Gateway call from a function, so a test can
// hand back a job that is running the first time and finished the second.
type scriptedTransport struct {
	mu     sync.Mutex
	handle func(method, path string, body []byte) (int, string)
	seen   []string
	bodies map[string][]string
}

func (s *scriptedTransport) Do(_ context.Context, method, path string, body []byte) (Answer, error) {
	s.mu.Lock()
	key := method + " " + path
	s.seen = append(s.seen, key)
	if s.bodies == nil {
		s.bodies = map[string][]string{}
	}
	s.bodies[key] = append(s.bodies[key], string(body))
	s.mu.Unlock()
	status, response := s.handle(method, path, body)
	return Answer{Status: status, Body: []byte(response), TraceID: "trace-" + path}, nil
}

func (s *scriptedTransport) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, key := range s.seen {
		if strings.HasSuffix(key, path) {
			n++
		}
	}
	return n
}

func (s *scriptedTransport) lastBody(key string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.bodies[key]
	if len(list) == 0 {
		return nil
	}
	var decoded map[string]any
	_ = json.Unmarshal([]byte(list[len(list)-1]), &decoded)
	return decoded
}

func operationJSON(id, risk, idempotency string) string {
	return `{"operationId":"` + id + `","permissions":["derra.run"],"execution":{"risk":"` + risk +
		`","idempotencyMode":"` + idempotency + `","retryMode":"never"},"output":{"mode":"immediate"}}`
}

const invokePrefix = "/api/v1/operations/"

// derraGateway is a Gateway with one Derra cluster behind it. The job ends on
// its second read; set *jobPolls very negative to make it never end.
func derraGateway(workdir string, jobPolls *int) *scriptedTransport {
	root := filepath.Dir(workdir)
	return &scriptedTransport{handle: func(method, path string, body []byte) (int, string) {
		switch {
		case path == "/api/v1/agent/whoami":
			return 200, clusterWhoami
		case path == "/api/v1/catalog/operations/"+opJobsPost:
			return 200, operationJSON(opJobsPost, "write", "key-supported")
		case path == "/api/v1/catalog/operations/"+opFetchPost:
			return 200, operationJSON(opFetchPost, "write", "none")
		case path == invokePrefix+opLocalRoots+"/invoke":
			rootJSON, _ := json.Marshal(map[string]any{"roots": []map[string]string{{"name": "work", "path": root}}})
			return 200, `{"ok":true,"data":` + string(rootJSON) + `}`
		case path == invokePrefix+opWorkspacePost+"/invoke":
			if strings.Contains(string(body), `"dry_run":true`) {
				return 200, `{"data":{"dry_run":true,"bytes":10,"files":2,"excluded":[".git/"]}}`
			}
			return 201, `{"data":{"workspace_id":"ws1","source":{"node_id":"desk","root_name":"ws-1","path":""},"bytes":10,"files":2}}`
		case path == invokePrefix+opWorkspaceDrop+"/invoke":
			return 200, `{"data":{}}`
		case path == invokePrefix+opPlacementsPost+"/invoke":
			return 200, `{"data":{"placement_id":"pl1","chosen":{"node_id":"rig"},"summary":{"excluded":1}}}`
		case path == invokePrefix+opJobsPost+"/invoke":
			return 202, `{"data":{"job_id":"job1","status":"sent","placement":{"placement_id":"pl1","chosen":{"node_id":"rig"},"summary":{}}}}`
		case path == invokePrefix+opJobGet+"/invoke":
			*jobPolls++
			if *jobPolls < 2 {
				return 200, `{"data":{"job_id":"job1","status":"running"}}`
			}
			return 200, `{"data":{"job_id":"job1","status":"success","target_node_id":"rig","result":{"exit_code":0},"output":{"stdout":"a\nb\nc\n"}}}`
		case path == invokePrefix+opFetchPost+"/invoke":
			return 202, `{"data":{"fetch_id":"f1"}}`
		case path == invokePrefix+opFetchGet+"/invoke":
			return 200, `{"data":{"state":"done","progress":{"files_done":1}}}`
		case path == invokePrefix+opClaimPost+"/invoke":
			return 201, `{"data":{"claim_id":"c1"}}`
		case path == invokePrefix+opClaimBeat+"/invoke", path == invokePrefix+opClaimDelete+"/invoke":
			return 200, `{"data":{}}`
		}
		return 404, `{"error":{"code":"OPERATION_NOT_FOUND","message":"no"}}`
	}}
}

// derraAgent is an agent whose clock moves only when it sleeps.
func derraAgent(t *testing.T, autonomy Autonomy, transport Transport, workdir string) (*Agent, *[]Record) {
	t.Helper()
	records := &[]Record{}
	clock := time.Unix(0, 0).UTC()
	agent := New(transport, Options{
		Autonomy: autonomy,
		Recorder: RecorderFunc(func(record Record) { *records = append(*records, record) }),
		Now:      func() time.Time { return clock },
		Sleep: func(_ context.Context, wait time.Duration) bool {
			clock = clock.Add(wait)
			return true
		},
		Workdir: workdir,
	})
	return agent, records
}

func resultData(t *testing.T, result ToolResult) map[string]any {
	t.Helper()
	if result.Err != nil {
		t.Fatalf("tool failed: %s", result.Err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(result.Payload, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func quote(text string) string {
	encoded, _ := json.Marshal(text)
	return string(encoded)
}

func TestInvokeNodeGoesThroughTheNodeRoute(t *testing.T) {
	transport := &scriptedTransport{handle: func(_, path string, _ []byte) (int, string) {
		switch path {
		case "/api/v1/agent/whoami":
			return 200, clusterWhoami
		case "/api/v1/catalog/operations/terra.daemon.status.get":
			return 200, readOperation
		case "/api/v1/nodes/rig/operations/terra.daemon.status.get/invoke":
			return 200, `{"ok":true}`
		}
		return 404, `{"error":{"code":"OPERATION_NOT_FOUND","message":"no"}}`
	}}
	agent, records := derraAgent(t, AutonomyAuto, transport, "")
	result := agent.Call(context.Background(), ToolInvoke, json.RawMessage(`{"operationId":"terra.daemon.status.get","node":"rig"}`))
	if result.Err != nil {
		t.Fatalf("invoke on a node failed: %s", result.Err)
	}
	if got := (*records)[len(*records)-1].Node; got != "rig" {
		t.Fatalf("record node = %q, want rig", got)
	}
}

func TestInvokeNodeIsRefusedWithoutReach(t *testing.T) {
	transport := &fakeTransport{responses: map[string]string{"GET /api/v1/agent/whoami": localWhoami}}
	agent, _ := newAgent(t, AutonomyAuto, transport)
	result := agent.Call(context.Background(), ToolInvoke, json.RawMessage(`{"operationId":"terra.daemon.status.get","node":"rig"}`))
	if result.Err == nil || result.Err.Code != CodeReachExceeded {
		t.Fatalf("want %s, got %+v", CodeReachExceeded, result.Err)
	}
	if transport.called("POST /api/v1/nodes/") || transport.called("POST /api/v1/operations/") {
		t.Fatalf("a refused call reached the Gateway: %v", transport.seen)
	}
}

func TestNodeArgumentIsOfferedOnlyWithReach(t *testing.T) {
	for _, row := range []struct {
		whoami string
		offers bool
	}{{localWhoami, false}, {clusterWhoami, true}} {
		agent, _ := newAgent(t, AutonomyAuto, &fakeTransport{responses: map[string]string{"GET /api/v1/agent/whoami": row.whoami}})
		for _, tool := range agent.ToolsFor(context.Background()) {
			if tool.Name != ToolInvoke {
				continue
			}
			if got := strings.Contains(string(tool.InputSchema), `"node"`); got != row.offers {
				t.Fatalf("node in terra_invoke schema = %v, want %v", got, row.offers)
			}
		}
	}
	// The static surface never carries it.
	for _, tool := range Tools() {
		if strings.Contains(string(tool.InputSchema), `"node"`) {
			t.Fatalf("%s offers node to every credential", tool.Name)
		}
	}
}

func TestRunCopiesTheFolderSubmitsAndWaits(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	transport := derraGateway(workdir, &polls)
	agent, records := derraAgent(t, AutonomyAuto, transport, workdir)

	result := agent.Call(context.Background(), ToolDerraRun, json.RawMessage(
		`{"command":["make","test"],"outputs":["out/**"],"needs":{"cores":2,"memory":"4GB","os":["linux"]}}`))
	data := resultData(t, result)

	if data["job_id"] != "job1" || data["status"] != "success" || data["exit_code"] != float64(0) {
		t.Fatalf("result = %v", data)
	}
	if log, _ := data["log_tail"].(string); !strings.Contains(log, "<external-data") || !strings.Contains(log, "a\nb\nc") {
		t.Fatalf("the log is not fenced data: %v", data["log_tail"])
	}
	body := transport.lastBody("POST " + invokePrefix + opJobsPost + "/invoke")
	workspace, _ := body["workspace"].(map[string]any)
	if workspace["mode"] != "copy" || workspace["source"] == nil || body["idempotency_key"] == "" {
		t.Fatalf("submit body = %v", body)
	}
	needs, _ := body["needs"].(map[string]any)
	if needs["cpu_millicores"] != float64(2000) || needs["memory_bytes"] != float64(4<<30) {
		t.Fatalf("needs = %v", needs)
	}
	if transport.count(opWorkspaceDrop+"/invoke") != 1 {
		t.Fatalf("the work folder was not released: %v", transport.seen)
	}
	if polls != 2 {
		t.Fatalf("job read %d times, want 2", polls)
	}
	if last := (*records)[len(*records)-1]; last.Tool != ToolDerraRun || last.Status != StatusOK || last.OperationID != opJobsPost {
		t.Fatalf("record = %+v", last)
	}
}

func TestRunUnderPlanPreviewsAndCreatesNothing(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	transport := derraGateway(workdir, &polls)
	agent, records := derraAgent(t, AutonomyPlan, transport, workdir)

	data := resultData(t, agent.Call(context.Background(), ToolDerraRun, json.RawMessage(`{"command":["make"]}`)))
	if data["preview"] != true || data["wouldRun"] != false {
		t.Fatalf("plan result = %v", data)
	}
	if transport.count(opJobsPost+"/invoke") != 0 {
		t.Fatalf("plan submitted a job")
	}
	for _, body := range transport.bodies["POST "+invokePrefix+opWorkspacePost+"/invoke"] {
		if !strings.Contains(body, `"dry_run":true`) {
			t.Fatalf("plan opened a work folder: %s", body)
		}
	}
	if last := (*records)[len(*records)-1]; last.Status != StatusPlanned {
		t.Fatalf("record = %+v", last)
	}
}

func TestRunDryRunPreviewsEvenUnderAuto(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	transport := derraGateway(workdir, &polls)
	agent, _ := derraAgent(t, AutonomyAuto, transport, workdir)
	data := resultData(t, agent.Call(context.Background(), ToolDerraRun, json.RawMessage(`{"command":["make"],"dry_run":true}`)))
	if data["preview"] != true || transport.count(opJobsPost+"/invoke") != 0 {
		t.Fatalf("dry run = %v, seen %v", data, transport.seen)
	}
}

func TestRunRefusesAFolderOutsideTheFence(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	transport := derraGateway(workdir, &polls)
	agent, _ := derraAgent(t, AutonomyAuto, transport, workdir)
	// The fake fence is the parent of workdir; a sibling of that parent is out.
	outside := filepath.Join(filepath.Dir(filepath.Dir(workdir)), "elsewhere")
	result := agent.Call(context.Background(), ToolDerraRun, json.RawMessage(`{"command":["make"],"workdir":`+quote(outside)+`}`))
	if result.Err == nil || result.Err.Code != CodeDerraWorkdirOutside {
		t.Fatalf("want %s, got %+v", CodeDerraWorkdirOutside, result.Err)
	}
	if transport.count(opJobsPost+"/invoke") != 0 {
		t.Fatalf("a job was submitted for a folder outside the fence")
	}
}

func TestRunWithoutReachIsRefused(t *testing.T) {
	transport := &fakeTransport{responses: map[string]string{"GET /api/v1/agent/whoami": localWhoami}}
	agent, _ := newAgent(t, AutonomyAuto, transport)
	result := agent.Call(context.Background(), ToolDerraRun, json.RawMessage(`{"command":["make"]}`))
	if result.Err == nil || result.Err.Code != CodeReachExceeded {
		t.Fatalf("want %s, got %+v", CodeReachExceeded, result.Err)
	}
}

func TestRunWithoutWaitReturnsTheJobAtOnce(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	transport := derraGateway(workdir, &polls)
	agent, _ := derraAgent(t, AutonomyAuto, transport, workdir)
	data := resultData(t, agent.Call(context.Background(), ToolDerraRun, json.RawMessage(`{"command":["make"],"wait":false}`)))
	if data["job_id"] != "job1" || data["waiting"] != false || polls != 0 {
		t.Fatalf("result = %v polls %d", data, polls)
	}
	// Nothing released the work folder: the job has not read it yet.
	if transport.count(opWorkspaceDrop+"/invoke") != 0 {
		t.Fatalf("the work folder was released while the job may still pull it")
	}
}

func TestRunWaitThatRunsOutSaysStillRunning(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := -1000
	transport := derraGateway(workdir, &polls)
	agent, _ := derraAgent(t, AutonomyAuto, transport, workdir)
	data := resultData(t, agent.Call(context.Background(), ToolDerraRun, json.RawMessage(`{"command":["make"],"timeout_seconds":3}`)))
	if data["status"] != "running" || data["waiting"] != true {
		t.Fatalf("result = %v", data)
	}
}

func TestRunUnattendedWithoutPreApprovalIsRefused(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	transport := derraGateway(workdir, &polls)
	agent, _ := derraAgent(t, AutonomyUnattended, transport, workdir)
	result := agent.Call(context.Background(), ToolDerraRun, json.RawMessage(`{"command":["make"]}`))
	if result.Err == nil || result.Err.Code != CodeApprovalRequired {
		t.Fatalf("want %s, got %+v", CodeApprovalRequired, result.Err)
	}
	if transport.count(opJobsPost+"/invoke") != 0 {
		t.Fatalf("a refused run submitted a job")
	}
}

func TestFetchWaitsThenBringsTheOutput(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	transport := derraGateway(workdir, &polls)
	agent, _ := derraAgent(t, AutonomyAuto, transport, workdir)

	data := resultData(t, agent.Call(context.Background(), ToolDerraFetch, json.RawMessage(`{"job_id":"job1"}`)))
	if data["fetched"] != true || data["fetch_id"] != "f1" || data["status"] != "success" {
		t.Fatalf("result = %v", data)
	}
	if data["outputs_dir"] != workdir {
		t.Fatalf("outputs_dir = %v, want %s", data["outputs_dir"], workdir)
	}
	body := transport.lastBody("POST " + invokePrefix + opFetchPost + "/invoke")
	to, _ := body["to"].(map[string]any)
	if body["job_id"] != "job1" || to["root"] != "work" || to["path"] != "project" {
		t.Fatalf("fetch body = %v", body)
	}
	if _, set := body["on_conflict"]; set {
		t.Fatalf("the tool must leave on_conflict to the Daemon's default, which never overwrites: %v", body)
	}
}

func TestFetchUnderPlanOnlyProposes(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	transport := derraGateway(workdir, &polls)
	agent, _ := derraAgent(t, AutonomyPlan, transport, workdir)
	data := resultData(t, agent.Call(context.Background(), ToolDerraFetch, json.RawMessage(`{"job_id":"job1"}`)))
	if data["preview"] != true || transport.count(opFetchPost+"/invoke") != 0 {
		t.Fatalf("plan fetch = %v", data)
	}
}

func TestFetchOfAJobThatHasNotEndedDoesNotFetch(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := -1000
	transport := derraGateway(workdir, &polls)
	agent, _ := derraAgent(t, AutonomyAuto, transport, workdir)
	data := resultData(t, agent.Call(context.Background(), ToolDerraFetch, json.RawMessage(`{"job_id":"job1","wait":false}`)))
	if data["fetched"] != false || transport.count(opFetchPost+"/invoke") != 0 {
		t.Fatalf("result = %v", data)
	}
}

func TestHoldFolderClaimsKeepsAliveAndReleases(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "project")
	polls := 0
	beat := make(chan struct{}, 8)
	inner := derraGateway(workdir, &polls)
	transport := &scriptedTransport{handle: func(method, path string, body []byte) (int, string) {
		if path == invokePrefix+opClaimBeat+"/invoke" {
			select {
			case beat <- struct{}{}:
			default:
			}
		}
		return inner.handle(method, path, body)
	}}
	agent := New(transport, Options{HeartbeatEvery: time.Millisecond})
	release, err := agent.HoldFolder(context.Background(), workdir)
	if err != nil {
		t.Fatal(err)
	}
	claim := transport.lastBody("POST " + invokePrefix + opClaimPost + "/invoke")
	target, _ := claim["target"].(map[string]any)
	if target["type"] != "folder" || target["path"] != workdir || claim["mode"] != "write" {
		t.Fatalf("claim body = %v", claim)
	}
	<-beat
	release(context.Background())
	release(context.Background()) // twice is harmless
	if transport.count(opClaimDelete+"/invoke") != 1 {
		t.Fatalf("the claim was not released exactly once: %v", transport.seen)
	}
}

func TestHoldFolderFailureIsReturnedNotFatal(t *testing.T) {
	transport := &scriptedTransport{handle: func(_, _ string, _ []byte) (int, string) {
		return 403, `{"error":{"code":"FORBIDDEN","message":"no"}}`
	}}
	agent := New(transport, Options{})
	release, err := agent.HoldFolder(context.Background(), t.TempDir())
	if err == nil || release == nil {
		t.Fatalf("err=%v release nil=%v", err, release == nil)
	}
	release(context.Background())
}

func TestParseByteSize(t *testing.T) {
	for text, want := range map[string]int64{"512": 512, "512MB": 512 << 20, "4GB": 4 << 30, "4GiB": 4 << 30, "1.5g": 3 << 29, "2k": 2048} {
		if got, ok := parseByteSize(text); !ok || got != want {
			t.Errorf("parseByteSize(%q) = %d, %v; want %d", text, got, ok, want)
		}
	}
	for _, text := range []string{"", "lots", "-1GB", "GB"} {
		if _, ok := parseByteSize(text); ok {
			t.Errorf("parseByteSize(%q) accepted", text)
		}
	}
}

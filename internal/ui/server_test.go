package ui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tuanla/tbot/internal/workflow"
)

// fakeTemporal implements temporalAPI with per-method function fields, in the
// same spirit as cmd/signal's injected signalSender. A nil field means the
// test does not expect that method to be called.
type fakeTemporal struct {
	t          *testing.T
	listFn     func(ctx context.Context, req *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error)
	describeFn func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error)
	queryFn    func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error)
	getFn      func(ctx context.Context, workflowID, runID string) client.WorkflowRun
	signalFn   func(ctx context.Context, workflowID, runID, signalName string, arg any) error
}

func (f *fakeTemporal) ListWorkflow(ctx context.Context, req *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
	if f.listFn == nil {
		f.t.Fatal("unexpected ListWorkflow call")
	}
	return f.listFn(ctx, req)
}

func (f *fakeTemporal) DescribeWorkflowExecution(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	if f.describeFn == nil {
		f.t.Fatal("unexpected DescribeWorkflowExecution call")
	}
	return f.describeFn(ctx, workflowID, runID)
}

func (f *fakeTemporal) QueryWorkflow(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
	if f.queryFn == nil {
		f.t.Fatal("unexpected QueryWorkflow call")
	}
	return f.queryFn(ctx, workflowID, runID, queryType, args...)
}

func (f *fakeTemporal) GetWorkflow(ctx context.Context, workflowID, runID string) client.WorkflowRun {
	if f.getFn == nil {
		f.t.Fatal("unexpected GetWorkflow call")
	}
	return f.getFn(ctx, workflowID, runID)
}

func (f *fakeTemporal) SignalWorkflow(ctx context.Context, workflowID, runID, signalName string, arg any) error {
	if f.signalFn == nil {
		f.t.Fatal("unexpected SignalWorkflow call")
	}
	return f.signalFn(ctx, workflowID, runID, signalName, arg)
}

// fakeEncodedValue returns a canned workflow.State from Get, mirroring what
// QueryWorkflow's converter.EncodedValue does for the GetState query.
type fakeEncodedValue struct {
	state workflow.State
}

func (v fakeEncodedValue) HasValue() bool { return true }

func (v fakeEncodedValue) Get(valuePtr any) error {
	p, ok := valuePtr.(*workflow.State)
	if !ok {
		return errors.New("fakeEncodedValue: expected *workflow.State")
	}
	*p = v.state
	return nil
}

// fakeWorkflowRun fills a canned RunResult (or fails) from Get.
type fakeWorkflowRun struct {
	result workflow.RunResult
	err    error
}

func (r fakeWorkflowRun) GetID() string    { return "" }
func (r fakeWorkflowRun) GetRunID() string { return "" }

func (r fakeWorkflowRun) Get(ctx context.Context, valuePtr any) error {
	if r.err != nil {
		return r.err
	}
	p, ok := valuePtr.(*workflow.RunResult)
	if !ok {
		return errors.New("fakeWorkflowRun: expected *workflow.RunResult")
	}
	*p = r.result
	return nil
}

func (r fakeWorkflowRun) GetWithOptions(ctx context.Context, valuePtr any, options client.WorkflowRunGetOptions) error {
	return r.Get(ctx, valuePtr)
}

func execInfo(workflowID, runID, typeName string, status enumspb.WorkflowExecutionStatus, start time.Time, closed *time.Time) *workflowpb.WorkflowExecutionInfo {
	info := &workflowpb.WorkflowExecutionInfo{
		Execution: &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: runID},
		Type:      &commonpb.WorkflowType{Name: typeName},
		Status:    status,
		StartTime: timestamppb.New(start),
	}
	if closed != nil {
		info.CloseTime = timestamppb.New(*closed)
	}
	return info
}

func describeResp(info *workflowpb.WorkflowExecutionInfo) *workflowservice.DescribeWorkflowExecutionResponse {
	return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: info}
}

func doJSON(t *testing.T, h http.Handler, method, target, body string, out any) *httptest.ResponseRecorder {
	t.Helper()
	var reqBody *strings.Reader
	if body == "" {
		reqBody = strings.NewReader("")
	} else {
		reqBody = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reqBody)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if out != nil && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("unmarshal %s %s response: %v\nbody: %s", method, target, err, rec.Body.String())
		}
	}
	return rec
}

func TestListRuns_MapsSortsAndFilters(t *testing.T) {
	older := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 8, 10, 11, 0, 0, 0, time.UTC)
	closed := time.Date(2026, 8, 10, 11, 30, 0, 0, time.UTC)

	fake := &fakeTemporal{t: t, listFn: func(ctx context.Context, req *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
		return &workflowservice.ListWorkflowExecutionsResponse{
			Executions: []*workflowpb.WorkflowExecutionInfo{
				execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, older, nil),
				execInfo("other-1", "run-x", "SomethingElse", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, newer, nil),
				execInfo("tbot-2", "run-2", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, newer, &closed),
			},
		}, nil
	}}

	var resp struct {
		Runs []struct {
			WorkflowID string  `json:"workflowId"`
			RunID      string  `json:"runId"`
			Status     string  `json:"status"`
			StartTime  string  `json:"startTime"`
			CloseTime  *string `json:"closeTime"`
		} `json:"runs"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if len(resp.Runs) != 2 {
		t.Fatalf("got %d runs, want 2 (non-Run type filtered out): %+v", len(resp.Runs), resp.Runs)
	}
	// Sorted by start time descending: tbot-2 (newer) first.
	if resp.Runs[0].WorkflowID != "tbot-2" || resp.Runs[1].WorkflowID != "tbot-1" {
		t.Errorf("order = %s, %s; want tbot-2, tbot-1", resp.Runs[0].WorkflowID, resp.Runs[1].WorkflowID)
	}
	if resp.Runs[0].Status != "completed" || resp.Runs[1].Status != "running" {
		t.Errorf("statuses = %s, %s; want completed, running", resp.Runs[0].Status, resp.Runs[1].Status)
	}
	if resp.Runs[0].CloseTime == nil {
		t.Error("closed run has null closeTime, want RFC3339 value")
	}
	if resp.Runs[1].CloseTime != nil {
		t.Errorf("open run has closeTime %q, want null", *resp.Runs[1].CloseTime)
	}
	if resp.Runs[0].RunID != "run-2" {
		t.Errorf("runId = %s, want run-2", resp.Runs[0].RunID)
	}
}

func TestRunDetail_RunningQueriesStateAndSkipsResult(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	queried := false

	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			if workflowID != "tbot-1" || runID != "" {
				t.Errorf("describe(%q, %q), want (tbot-1, \"\")", workflowID, runID)
			}
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
		queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
			queried = true
			if queryType != workflow.GetStateQuery {
				t.Errorf("queryType = %q, want %q", queryType, workflow.GetStateQuery)
			}
			return fakeEncodedValue{state: workflow.State{
				CurrentAgent:    "coder",
				Phase:           "waiting_human",
				Agents:          map[string]workflow.AgentState{"coder": {LastStatus: "NEED_INFO", Invocations: 2}},
				BudgetRemaining: 3,
			}}, nil
		},
		// getFn nil: fetching the result of a running workflow would block —
		// the fake fails the test if it is called.
	}

	var resp struct {
		WorkflowID string `json:"workflowId"`
		RunID      string `json:"runId"`
		Status     string `json:"status"`
		State      *struct {
			CurrentAgent    string
			Phase           string
			BudgetRemaining int
		} `json:"state"`
		StateError  string          `json:"stateError"`
		Result      json.RawMessage `json:"result"`
		ResultError string          `json:"resultError"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if !queried {
		t.Error("GetState query was not issued for a running workflow")
	}
	if resp.State == nil {
		t.Fatalf("state is null; body: %s", rec.Body.String())
	}
	if resp.State.Phase != "waiting_human" || resp.State.CurrentAgent != "coder" || resp.State.BudgetRemaining != 3 {
		t.Errorf("state = %+v, want phase waiting_human, agent coder, budget 3", resp.State)
	}
	if string(resp.Result) != "null" && len(resp.Result) != 0 {
		t.Errorf("result = %s, want null for a running workflow", resp.Result)
	}
	if resp.RunID != "run-1" || resp.Status != "running" {
		t.Errorf("runId=%s status=%s, want run-1 running", resp.RunID, resp.Status)
	}
}

func TestRunDetail_QueryFailureDegrades(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
		queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
			return nil, errors.New("no worker available")
		},
	}

	var resp struct {
		State      json.RawMessage `json:"state"`
		StateError string          `json:"stateError"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (query failure must degrade, not 500); body: %s", rec.Code, rec.Body.String())
	}
	if string(resp.State) != "null" {
		t.Errorf("state = %s, want null", resp.State)
	}
	if !strings.Contains(resp.StateError, "no worker available") {
		t.Errorf("stateError = %q, want the query error surfaced", resp.StateError)
	}
}

func TestRunDetail_ClosedFetchesResultAndSkipsQuery(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	closed := start.Add(5 * time.Minute)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, start, &closed)), nil
		},
		getFn: func(ctx context.Context, workflowID, runID string) client.WorkflowRun {
			if runID != "run-1" {
				t.Errorf("GetWorkflow runID = %q, want run-1", runID)
			}
			return fakeWorkflowRun{result: workflow.RunResult{Outcome: "COMPLETED", FinalAgent: "tester", FinalStatus: "TESTED"}}
		},
		// queryFn nil: closed runs must not be queried.
	}

	var resp struct {
		Result *struct {
			Outcome     string
			FinalAgent  string
			FinalStatus string
		} `json:"result"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.Result == nil {
		t.Fatalf("result is null; body: %s", rec.Body.String())
	}
	if resp.Result.Outcome != "COMPLETED" || resp.Result.FinalAgent != "tester" {
		t.Errorf("result = %+v, want COMPLETED by tester", resp.Result)
	}
}

func TestRunDetail_FailedRunSurfacesResultError(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	closed := start.Add(time.Minute)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_FAILED, start, &closed)), nil
		},
		getFn: func(ctx context.Context, workflowID, runID string) client.WorkflowRun {
			return fakeWorkflowRun{err: errors.New("workflow execution error: budgets exceeded")}
		},
	}

	var resp struct {
		Result      json.RawMessage `json:"result"`
		ResultError string          `json:"resultError"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if string(resp.Result) != "null" {
		t.Errorf("result = %s, want null", resp.Result)
	}
	if !strings.Contains(resp.ResultError, "budgets exceeded") {
		t.Errorf("resultError = %q, want the workflow error surfaced", resp.ResultError)
	}
}

func TestRunDetail_ListsArtifactsByRunID(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "run-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run-1", "coder-0.raw.json"), []byte(`{"status":"COMPLETED"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	closed := start.Add(time.Minute)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, start, &closed)), nil
		},
		getFn: func(ctx context.Context, workflowID, runID string) client.WorkflowRun {
			return fakeWorkflowRun{result: workflow.RunResult{Outcome: "COMPLETED"}}
		},
	}

	var resp struct {
		Artifacts []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"artifacts"`
	}
	rec := doJSON(t, NewServer(fake, dir).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if len(resp.Artifacts) != 1 || resp.Artifacts[0].Name != "coder-0.raw.json" {
		t.Fatalf("artifacts = %+v, want [coder-0.raw.json]", resp.Artifacts)
	}
	if resp.Artifacts[0].Size != int64(len(`{"status":"COMPLETED"}`)) {
		t.Errorf("size = %d, want %d", resp.Artifacts[0].Size, len(`{"status":"COMPLETED"}`))
	}
}

func TestRunDetail_MissingArtifactsDirIsEmptyList(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
		queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
			return fakeEncodedValue{state: workflow.State{Phase: "running"}}, nil
		},
	}

	var resp struct {
		Artifacts []json.RawMessage `json:"artifacts"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.Artifacts == nil {
		t.Errorf("artifacts is null, want [] (missing dir degrades to empty list); body: %s", rec.Body.String())
	}
	if len(resp.Artifacts) != 0 {
		t.Errorf("artifacts = %v, want empty", resp.Artifacts)
	}
}

func TestRunDetail_NotFound(t *testing.T) {
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return nil, serviceerror.NewNotFound("workflow not found")
		},
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/nope", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", rec.Code, rec.Body.String())
	}
}

func TestSignal_DefaultsToHumanAnswer(t *testing.T) {
	var gotName string
	var gotArg any
	fake := &fakeTemporal{
		t: t,
		signalFn: func(ctx context.Context, workflowID, runID, signalName string, arg any) error {
			if workflowID != "tbot-1" || runID != "" {
				t.Errorf("signal(%q, %q), want (tbot-1, \"\")", workflowID, runID)
			}
			gotName, gotArg = signalName, arg
			return nil
		},
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "POST", "/api/runs/tbot-1/signal", `{"payload":"use sqlite"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if gotName != workflow.HumanAnswerSignal {
		t.Errorf("signal name = %q, want %q", gotName, workflow.HumanAnswerSignal)
	}
	// The payload must travel as a plain string, exactly like cmd/signal.
	if s, ok := gotArg.(string); !ok || s != "use sqlite" {
		t.Errorf("payload = %#v, want the plain string \"use sqlite\"", gotArg)
	}
}

func TestSignal_CustomName(t *testing.T) {
	var gotName string
	fake := &fakeTemporal{
		t: t,
		signalFn: func(ctx context.Context, workflowID, runID, signalName string, arg any) error {
			gotName = signalName
			return nil
		},
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "POST", "/api/runs/tbot-1/signal", `{"name":"pr-approved","payload":"lgtm"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if gotName != "pr-approved" {
		t.Errorf("signal name = %q, want pr-approved", gotName)
	}
}

func TestSignal_EmptyPayloadRejected(t *testing.T) {
	fake := &fakeTemporal{t: t} // signalFn nil: must not be called
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "POST", "/api/runs/tbot-1/signal", `{"payload":""}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

func TestArtifactContent_ServesFileAsPlainText(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "run-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run-1", "coder-0.raw.json"), []byte(`{"x":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
	}

	rec := doJSON(t, NewServer(fake, dir).Routes(), "GET", "/api/runs/tbot-1/artifacts/coder-0.raw.json", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != `{"x":1}` {
		t.Errorf("body = %q, want the file content", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain (agent output must never be sniffed)", ct)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing X-Content-Type-Options: nosniff")
	}
}

func TestArtifactContent_RejectsTraversal(t *testing.T) {
	fake := &fakeTemporal{t: t} // describe not needed: name is rejected first
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1/artifacts/..%2Fsecret.txt", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
}

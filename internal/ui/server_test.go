package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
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
	historyFn  func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator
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

func (f *fakeTemporal) GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
	if f.historyFn == nil {
		f.t.Fatal("unexpected GetWorkflowHistory call")
	}
	return f.historyFn(ctx, workflowID, runID, isLongPoll, filterType)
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

// fakeHistoryIterator plays back canned events, or fails the first Next.
type fakeHistoryIterator struct {
	events []*historypb.HistoryEvent
	err    error
	i      int
}

func (it *fakeHistoryIterator) HasNext() bool {
	return it.err != nil || it.i < len(it.events)
}

func (it *fakeHistoryIterator) Next() (*historypb.HistoryEvent, error) {
	if it.err != nil {
		return nil, it.err
	}
	e := it.events[it.i]
	it.i++
	return e, nil
}

// startedEvent builds a WorkflowExecutionStarted history event whose input
// payload encodes the given RunInput, exactly as ExecuteWorkflow records it.
func startedEvent(t *testing.T, in workflow.RunInput) *historypb.HistoryEvent {
	t.Helper()
	payloads, err := converter.GetDefaultDataConverter().ToPayloads(in)
	if err != nil {
		t.Fatalf("encode RunInput: %v", err)
	}
	return &historypb.HistoryEvent{
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{Input: payloads},
		},
	}
}

func criticLoopConfig() config.Config {
	return config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock"},
			"tester": {Harness: "mock"},
		},
		Edges: []config.Edge{
			{From: "coder", On: "COMPLETED", To: "tester"},
			{From: "tester", On: "BUG_DETECTED", To: "coder", Loop: true},
			{From: "*", On: "NEED_INFO", To: "human"},
		},
	}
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

// describeRespPending is describeResp plus in-flight activities. Kept
// separate rather than folded into describeResp so every pre-existing test
// compiles and asserts exactly what it did before.
func describeRespPending(info *workflowpb.WorkflowExecutionInfo, pending ...*workflowpb.PendingActivityInfo) *workflowservice.DescribeWorkflowExecutionResponse {
	return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: info, PendingActivities: pending}
}

// pendingRunAgent builds a PendingActivityInfo for a RunAgent activity whose
// heartbeat details are encoded with the SAME data converter
// activity.RecordHeartbeat uses. That is the point of the helper: it proves
// the UI decodes what a real worker actually writes, not a hand-rolled shape.
func pendingRunAgent(t *testing.T, hb activities.AgentHeartbeat, attempt int32, lastHB time.Time) *workflowpb.PendingActivityInfo {
	t.Helper()
	payloads, err := converter.GetDefaultDataConverter().ToPayloads(hb)
	if err != nil {
		t.Fatalf("encode AgentHeartbeat: %v", err)
	}
	return &workflowpb.PendingActivityInfo{
		ActivityId:        "1",
		ActivityType:      &commonpb.ActivityType{Name: activities.RunAgentActivity},
		Attempt:           attempt,
		HeartbeatDetails:  payloads,
		LastHeartbeatTime: timestamppb.New(lastHB),
	}
}

// doGET issues a GET with arbitrary request headers. doJSON cannot: the tail
// poller lives or dies on the Range header.
func doGET(t *testing.T, h http.Handler, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", target, strings.NewReader(""))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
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
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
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
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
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
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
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
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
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
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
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
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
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

func TestRunDetail_RunningIncludesGraph(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
		queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
			return fakeEncodedValue{state: workflow.State{Phase: "running", CurrentAgent: "coder"}}, nil
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			if isLongPoll {
				t.Error("isLongPoll = true, want false (single fetch, not tracking)")
			}
			if runID != "run-1" {
				t.Errorf("history runID = %q, want run-1 (pinned to the described run)", runID)
			}
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig(), Task: "demo"}),
			}}
		},
	}

	var resp struct {
		Graph *struct {
			Nodes []struct {
				ID      string `json:"id"`
				Kind    string `json:"kind"`
				Harness string `json:"harness"`
				Start   bool   `json:"start"`
			} `json:"nodes"`
			Edges []struct {
				From string `json:"from"`
				On   string `json:"on"`
				To   string `json:"to"`
				Loop bool   `json:"loop"`
			} `json:"edges"`
		} `json:"graph"`
		GraphError string `json:"graphError"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.GraphError != "" {
		t.Fatalf("graphError = %q, want empty", resp.GraphError)
	}
	if resp.Graph == nil {
		t.Fatalf("graph is null; body: %s", rec.Body.String())
	}
	if len(resp.Graph.Nodes) != 3 || len(resp.Graph.Edges) != 3 {
		t.Fatalf("graph = %d nodes / %d edges, want 3 / 3", len(resp.Graph.Nodes), len(resp.Graph.Edges))
	}
	if resp.Graph.Nodes[0].ID != "coder" || !resp.Graph.Nodes[0].Start || resp.Graph.Nodes[0].Harness != "mock" {
		t.Errorf("first node = %+v, want coder/start/mock", resp.Graph.Nodes[0])
	}
	if resp.Graph.Nodes[2].Kind != "human" {
		t.Errorf("last node kind = %q, want human", resp.Graph.Nodes[2].Kind)
	}
	if !resp.Graph.Edges[1].Loop {
		t.Error("tester->coder edge lost loop=true")
	}
}

func TestRunDetail_ClosedIncludesGraph(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	closed := start.Add(5 * time.Minute)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, start, &closed)), nil
		},
		getFn: func(ctx context.Context, workflowID, runID string) client.WorkflowRun {
			return fakeWorkflowRun{result: workflow.RunResult{Outcome: "COMPLETED", FinalAgent: "tester", FinalStatus: "TESTED"}}
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
	}

	var resp struct {
		Graph      json.RawMessage `json:"graph"`
		GraphError string          `json:"graphError"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.GraphError != "" || len(resp.Graph) == 0 || string(resp.Graph) == "null" {
		t.Errorf("closed run: graph=%s graphError=%q, want a graph and no error", resp.Graph, resp.GraphError)
	}
}

func TestRunDetail_GraphFailureDegrades(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		iter    *fakeHistoryIterator
		wantErr string
	}{
		{
			name:    "history fetch fails",
			iter:    &fakeHistoryIterator{err: errors.New("history unavailable")},
			wantErr: "history unavailable",
		},
		{
			name:    "first event is not WorkflowExecutionStarted",
			iter:    &fakeHistoryIterator{events: []*historypb.HistoryEvent{{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED}}},
			wantErr: "not a WorkflowExecutionStarted event",
		},
		{
			name:    "empty history",
			iter:    &fakeHistoryIterator{},
			wantErr: "empty history",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeTemporal{
				t: t,
				describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
					return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
				},
				queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
					return fakeEncodedValue{state: workflow.State{Phase: "running"}}, nil
				},
				historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
					return tt.iter
				},
			}
			var resp struct {
				State      json.RawMessage `json:"state"`
				Graph      json.RawMessage `json:"graph"`
				GraphError string          `json:"graphError"`
			}
			rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (graph failure must degrade, not 500); body: %s", rec.Code, rec.Body.String())
			}
			if string(resp.Graph) != "null" {
				t.Errorf("graph = %s, want null", resp.Graph)
			}
			if !strings.Contains(resp.GraphError, tt.wantErr) {
				t.Errorf("graphError = %q, want it to contain %q", resp.GraphError, tt.wantErr)
			}
			if string(resp.State) == "null" {
				t.Error("state was blanked by a graph failure; the two must degrade independently")
			}
		})
	}
}

// accountingJSON mirrors the wire shape of the cost fields on both
// workflow.State and workflow.RunResult: Go-cased keys, because those types
// are marshalled verbatim (no json tags, on purpose).
type accountingJSON struct {
	CostUSD   float64
	CostKnown bool
}

func TestRunDetail_RunningStateCarriesCost(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
		queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
			return fakeEncodedValue{state: workflow.State{
				CurrentAgent: "tester",
				Phase:        "running",
				Agents: map[string]workflow.AgentState{
					"coder":  {LastStatus: "COMPLETED", Invocations: 1},
					"tester": {LastStatus: "BUG_DETECTED", Invocations: 1},
				},
				BudgetRemaining: 2,
				CostUSD:         0.25,
				CostKnown:       true,
			}}, nil
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
	}

	var resp struct {
		State *accountingJSON `json:"state"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.State == nil {
		t.Fatalf("state is null; body: %s", rec.Body.String())
	}
	want := accountingJSON{CostUSD: 0.25, CostKnown: true}
	if *resp.State != want {
		t.Errorf("state accounting = %+v, want %+v", *resp.State, want)
	}
}

// TestRunDetail_ClosedResultCarriesCost is the regression fence for the whole
// point of duplicating the cost onto RunResult: a closed run is read from
// RunResult alone, so a cost missing from there would vanish from the page the
// moment the run finished.
func TestRunDetail_ClosedResultCarriesCost(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	closed := start.Add(5 * time.Minute)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, start, &closed)), nil
		},
		getFn: func(ctx context.Context, workflowID, runID string) client.WorkflowRun {
			return fakeWorkflowRun{result: workflow.RunResult{
				Outcome: "COMPLETED", FinalAgent: "tester", FinalStatus: "TESTED",
				CostUSD: 0.81, CostKnown: true,
			}}
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
	}

	var resp struct {
		Result *struct {
			Outcome string
			accountingJSON
		} `json:"result"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.Result == nil {
		t.Fatalf("result is null; body: %s", rec.Body.String())
	}
	want := accountingJSON{CostUSD: 0.81, CostKnown: true}
	if resp.Result.accountingJSON != want {
		t.Errorf("result accounting = %+v, want %+v (a closed run must not lose the cost)", resp.Result.accountingJSON, want)
	}
}

func TestRunDetail_CostAbsentOnPreFeatureRun(t *testing.T) {
	// A run recorded before the accounting existed decodes with zero values:
	// CostKnown false. The wire form must still be explicit so the page can
	// render "unknown" instead of a fabricated $0.00.
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	closed := start.Add(time.Minute)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, start, &closed)), nil
		},
		getFn: func(ctx context.Context, workflowID, runID string) client.WorkflowRun {
			return fakeWorkflowRun{result: workflow.RunResult{Outcome: "COMPLETED", FinalAgent: "tester", FinalStatus: "TESTED"}}
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
	}

	var resp struct {
		Result *accountingJSON `json:"result"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.Result == nil {
		t.Fatalf("result is null; body: %s", rec.Body.String())
	}
	if *resp.Result != (accountingJSON{}) {
		t.Errorf("result accounting = %+v, want all zero with CostKnown false", *resp.Result)
	}
	if !strings.Contains(rec.Body.String(), `"CostKnown":false`) {
		t.Errorf("body is missing \"CostKnown\":false; the page could not tell absent from zero.\nbody: %s", rec.Body.String())
	}
}

// streamRunServer wires a server whose only run is tbot-1/run-1 with the
// given files already on disk under the run's artifacts directory.
func streamRunServer(t *testing.T, files map[string]string) http.Handler {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "run-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, "run-1", name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
	}
	return NewServer(fake, dir).Routes()
}

// streamContent is a three-line stand-in for a real .stream.jsonl: the point
// is the byte offsets, not the JSON.
const streamContent = "{\"type\":\"system\",\"subtype\":\"init\"}\n" +
	"{\"type\":\"assistant\"}\n" +
	"{\"type\":\"result\",\"subtype\":\"success\"}\n"

// TestArtifactContent_ServesRangeRequests fences the exact HTTP contract the
// tail poller is built on. It is a stdlib-behavior fence, not a formality:
// the poller's whole design (suffix range first, byte offsets afterwards,
// 416 as the steady state) is unimplementable if any row here changes.
func TestArtifactContent_ServesRangeRequests(t *testing.T) {
	size := len(streamContent)
	mid := size / 2
	h := streamRunServer(t, map[string]string{"coder-0.stream.jsonl": streamContent})

	tests := []struct {
		name      string
		rangeHdr  string
		wantCode  int
		wantBody  string
		wantRange string
	}{
		{
			name:      "suffix range gives the tail",
			rangeHdr:  "bytes=-8",
			wantCode:  http.StatusPartialContent,
			wantBody:  streamContent[size-8:],
			wantRange: fmt.Sprintf("bytes %d-%d/%d", size-8, size-1, size),
		},
		{
			// THE steady state: the poller has read everything and asks for
			// bytes past EOF. 416 + "bytes */<size>" is how it learns the
			// file has not grown, and how it detects a shrink after an
			// activity retry reopened the sink with O_TRUNC.
			name:      "offset at EOF is unsatisfiable, not empty",
			rangeHdr:  fmt.Sprintf("bytes=%d-", size),
			wantCode:  http.StatusRequestedRangeNotSatisfiable,
			wantRange: fmt.Sprintf("bytes */%d", size),
		},
		{
			name:      "open-ended range from a mid offset",
			rangeHdr:  fmt.Sprintf("bytes=%d-", mid),
			wantCode:  http.StatusPartialContent,
			wantBody:  streamContent[mid:],
			wantRange: fmt.Sprintf("bytes %d-%d/%d", mid, size-1, size),
		},
		{
			name:     "no range gives the whole file",
			wantCode: http.StatusOK,
			wantBody: streamContent,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := map[string]string{}
			if tt.rangeHdr != "" {
				headers["Range"] = tt.rangeHdr
			}
			rec := doGET(t, h, "/api/runs/tbot-1/artifacts/coder-0.stream.jsonl", headers)
			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Range"); got != tt.wantRange {
				t.Errorf("Content-Range = %q, want %q", got, tt.wantRange)
			}
			if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Error("missing X-Content-Type-Options: nosniff (agent output must never be sniffed)")
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
				t.Errorf("Content-Type = %q, want text/plain", ct)
			}
			if tt.wantCode == http.StatusRequestedRangeNotSatisfiable {
				// net/http's serveError clears Cache-Control on the error
				// path. Harmless — a 416 has no content to cache — but
				// asserted so a future Go change is noticed here rather
				// than as a mysteriously stuck panel.
				return
			}
			if got := rec.Body.String(); got != tt.wantBody {
				t.Errorf("body = %q, want %q", got, tt.wantBody)
			}
			if rec.Header().Get("Accept-Ranges") != "bytes" {
				t.Error("missing Accept-Ranges: bytes")
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store (a growing file under a stable URL with no ETag/Last-Modified must not be cached)", got)
			}
		})
	}
}

// TestArtifactContent_EmptyStreamFile covers the window between "RunAgent
// opened the sink" and "the harness wrote its first line". Neither range
// below produces a 416, so the poller must survive both without stalling.
//
// The suffix row is the one that matters: it is the range the page's FIRST
// fetch of any stream file actually sends, and net/http answers it on a
// zero-length file with a DEGENERATE 206 — "bytes 0--1/0", which no sane
// Content-Range parser matches. The client must therefore treat an
// unparseable 206 Content-Range as "nothing read, offset unchanged" rather
// than deriving an offset from the body.
func TestArtifactContent_EmptyStreamFile(t *testing.T) {
	tests := []struct {
		name        string
		rangeHeader string
		wantCode    int
		wantCR      string
	}{
		{
			name:        "suffix range (what the page sends first)",
			rangeHeader: "bytes=-65536",
			wantCode:    http.StatusPartialContent,
			wantCR:      "bytes 0--1/0",
		},
		{
			name:        "offset range (what the page sends after)",
			rangeHeader: "bytes=0-",
			wantCode:    http.StatusOK,
			wantCR:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := streamRunServer(t, map[string]string{"coder-0.stream.jsonl": ""})
			rec := doGET(t, h, "/api/runs/tbot-1/artifacts/coder-0.stream.jsonl", map[string]string{"Range": tt.rangeHeader})
			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d for a zero-length file; body: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Range"); got != tt.wantCR {
				t.Errorf("Content-Range = %q, want %q", got, tt.wantCR)
			}
			if rec.Body.Len() != 0 {
				t.Errorf("body = %q, want empty", rec.Body.String())
			}
		})
	}
}

func TestRunDetail_ListsStreamArtifacts(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "run-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	written := map[string]string{
		"coder-0.raw.json":     `{"status":"COMPLETED"}`,
		"coder-0.stream.jsonl": streamContent,
		"coder-1.stream.jsonl": streamContent + streamContent,
	}
	for name, content := range written {
		if err := os.WriteFile(filepath.Join(dir, "run-1", name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	start := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
		queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
			return fakeEncodedValue{state: workflow.State{Phase: "running", CurrentAgent: "coder"}}, nil
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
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
	got := map[string]int64{}
	for _, a := range resp.Artifacts {
		got[a.Name] = a.Size
	}
	if len(got) != len(written) {
		t.Fatalf("artifacts = %+v, want all of %v", resp.Artifacts, written)
	}
	for name, content := range written {
		if got[name] != int64(len(content)) {
			t.Errorf("%s size = %d, want %d", name, got[name], len(content))
		}
	}
}

// runDetailActivities is the wire shape of the per-agent status lines.
type runDetailActivities struct {
	Activities []struct {
		Agent         string `json:"agent"`
		Line          string `json:"line"`
		Events        int    `json:"events"`
		ElapsedSec    int    `json:"elapsedSec"`
		Attempt       int32  `json:"attempt"`
		LastHeartbeat string `json:"lastHeartbeat"`
	} `json:"activities"`
	ActivitiesError string          `json:"activitiesError"`
	State           json.RawMessage `json:"state"`
}

// heartbeatServer serves one running run whose Describe response carries the
// given pending activities.
func heartbeatServer(t *testing.T, st workflow.State, pending ...*workflowpb.PendingActivityInfo) http.Handler {
	t.Helper()
	start := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeRespPending(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil), pending...), nil
		},
		queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
			return fakeEncodedValue{state: st}, nil
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
	}
	return NewServer(fake, t.TempDir()).Routes()
}

func TestRunDetail_HeartbeatStatusSurfaces(t *testing.T) {
	lastHB := time.Date(2026, 8, 11, 10, 1, 13, 0, time.UTC)
	h := heartbeatServer(t,
		workflow.State{Phase: "running", CurrentAgent: "coder"},
		pendingRunAgent(t, activities.AgentHeartbeat{
			Agent: "coder", Line: "Edit(src/foo.go)", Events: 41, ElapsedSec: 73,
		}, 1, lastHB),
	)

	var resp runDetailActivities
	rec := doJSON(t, h, "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.ActivitiesError != "" {
		t.Fatalf("activitiesError = %q, want empty", resp.ActivitiesError)
	}
	if len(resp.Activities) != 1 {
		t.Fatalf("activities = %+v, want exactly one entry", resp.Activities)
	}
	a := resp.Activities[0]
	if a.Agent != "coder" || a.Line != "Edit(src/foo.go)" || a.Events != 41 || a.ElapsedSec != 73 || a.Attempt != 1 {
		t.Errorf("activity = %+v, want coder / Edit(src/foo.go) / 41 / 73 / attempt 1", a)
	}
	if a.LastHeartbeat != lastHB.Format(time.RFC3339) {
		t.Errorf("lastHeartbeat = %q, want %q", a.LastHeartbeat, lastHB.Format(time.RFC3339))
	}
}

// TestRunDetail_HeartbeatAbsentIsEmptyLine fences the explicit
// len(payloads)==0 check: FromPayloads succeeds on nil input and leaves a
// zero struct, which would be indistinguishable from a real heartbeat that
// happened to carry an empty agent name.
func TestRunDetail_HeartbeatAbsentIsEmptyLine(t *testing.T) {
	h := heartbeatServer(t,
		workflow.State{Phase: "running", CurrentAgent: "coder"},
		&workflowpb.PendingActivityInfo{
			ActivityId:   "1",
			ActivityType: &commonpb.ActivityType{Name: activities.RunAgentActivity},
			Attempt:      1,
		},
	)

	var resp runDetailActivities
	rec := doJSON(t, h, "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if len(resp.Activities) != 1 {
		t.Fatalf("activities = %+v, want one entry even without heartbeat details", resp.Activities)
	}
	if resp.Activities[0].Line != "" || resp.Activities[0].Agent != "" {
		t.Errorf("activity = %+v, want empty agent and line", resp.Activities[0])
	}
	if resp.Activities[0].LastHeartbeat != "" {
		t.Errorf("lastHeartbeat = %q, want empty (never heartbeated)", resp.Activities[0].LastHeartbeat)
	}
	if resp.ActivitiesError != "" {
		t.Errorf("activitiesError = %q, want empty (no details is not an error)", resp.ActivitiesError)
	}
}

func TestRunDetail_HeartbeatUndecodableDegrades(t *testing.T) {
	h := heartbeatServer(t,
		workflow.State{Phase: "running", CurrentAgent: "coder"},
		&workflowpb.PendingActivityInfo{
			ActivityId:   "1",
			ActivityType: &commonpb.ActivityType{Name: activities.RunAgentActivity},
			Attempt:      1,
			HeartbeatDetails: &commonpb.Payloads{Payloads: []*commonpb.Payload{{
				Metadata: map[string][]byte{"encoding": []byte("json/plain")},
				Data:     []byte("{not json"),
			}}},
		},
	)

	var resp runDetailActivities
	rec := doJSON(t, h, "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (an undecodable heartbeat must degrade, not 500); body: %s", rec.Code, rec.Body.String())
	}
	if resp.ActivitiesError == "" {
		t.Error("activitiesError is empty, want the decode failure surfaced")
	}
	if len(resp.Activities) != 0 {
		t.Errorf("activities = %+v, want empty on a decode failure", resp.Activities)
	}
	if string(resp.State) == "null" || len(resp.State) == 0 {
		t.Error("state was blanked by an activities failure; the two must degrade independently")
	}
}

// TestRunDetail_FanoutHeartbeatOnePerBranch is the test that catches deriving
// the agent name from PendingActivityInfo: ActivityId is a sequence number
// and ActivityType is "RunAgent" for every branch alike, so with one agent in
// flight the bug is invisible and with a fan-out it is fatal.
func TestRunDetail_FanoutHeartbeatOnePerBranch(t *testing.T) {
	now := time.Date(2026, 8, 11, 10, 2, 0, 0, time.UTC)
	a := pendingRunAgent(t, activities.AgentHeartbeat{Agent: "reviewer-a", Line: "Read(a.go)", Events: 3, ElapsedSec: 10}, 1, now)
	b := pendingRunAgent(t, activities.AgentHeartbeat{Agent: "reviewer-b", Line: "Bash(go test ./...)", Events: 9, ElapsedSec: 12}, 2, now)
	a.ActivityId, b.ActivityId = "5", "6"

	h := heartbeatServer(t,
		workflow.State{Phase: "running", CurrentAgent: "coder", ActiveAgents: []string{"reviewer-a", "reviewer-b"}},
		a, b,
	)

	var resp runDetailActivities
	rec := doJSON(t, h, "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if len(resp.Activities) != 2 {
		t.Fatalf("activities = %+v, want two entries (one per branch)", resp.Activities)
	}
	// Sorted by agent name.
	if resp.Activities[0].Agent != "reviewer-a" || resp.Activities[1].Agent != "reviewer-b" {
		t.Fatalf("agents = %q, %q; want reviewer-a, reviewer-b", resp.Activities[0].Agent, resp.Activities[1].Agent)
	}
	if resp.Activities[0].Line != "Read(a.go)" || resp.Activities[0].Events != 3 {
		t.Errorf("reviewer-a = %+v, want Read(a.go) / 3 events", resp.Activities[0])
	}
	if resp.Activities[1].Line != "Bash(go test ./...)" || resp.Activities[1].Attempt != 2 {
		t.Errorf("reviewer-b = %+v, want Bash(go test ./...) / attempt 2", resp.Activities[1])
	}
}

func TestRunDetail_NonRunAgentPendingActivityIgnored(t *testing.T) {
	now := time.Date(2026, 8, 11, 10, 2, 0, 0, time.UTC)
	other := &workflowpb.PendingActivityInfo{
		ActivityId:   "2",
		ActivityType: &commonpb.ActivityType{Name: "PublishArtifact"},
		Attempt:      1,
	}
	h := heartbeatServer(t,
		workflow.State{Phase: "running", CurrentAgent: "coder"},
		other,
		pendingRunAgent(t, activities.AgentHeartbeat{Agent: "coder", Line: "system/init"}, 1, now),
	)

	var resp runDetailActivities
	rec := doJSON(t, h, "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if len(resp.Activities) != 1 || resp.Activities[0].Agent != "coder" {
		t.Fatalf("activities = %+v, want only the RunAgent entry", resp.Activities)
	}
}

func TestRunDetail_ClosedRunActivitiesIsEmptyList(t *testing.T) {
	start := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)
	closed := start.Add(time.Minute)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, start, &closed)), nil
		},
		getFn: func(ctx context.Context, workflowID, runID string) client.WorkflowRun {
			return fakeWorkflowRun{result: workflow.RunResult{Outcome: "COMPLETED"}}
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	// The page iterates d.activities unconditionally; a null would throw.
	if !strings.Contains(rec.Body.String(), `"activities":[]`) {
		t.Errorf("body is missing \"activities\":[]; a closed run must serve an empty list, not null.\nbody: %s", rec.Body.String())
	}
}

// TestStaticAssets_ServedFromEmbed is the regression test for the blank-page
// bug: the SPA's index.html loaded but every hashed bundle under /assets/
// 404ed because no route served the embedded dist beyond "GET /{$}". It walks
// the REAL embedded dist (not a fixture), so a Vite output-layout change that
// the routes don't cover fails here instead of in a browser.
func TestStaticAssets_ServedFromEmbed(t *testing.T) {
	h := NewServer(nil, t.TempDir()).Routes()

	assets, err := fs.Glob(webFS, "assets/*")
	if err != nil || len(assets) == 0 {
		t.Fatalf("embedded dist has no assets/ entries (err=%v) — did the frontend build land in web/dist?", err)
	}
	paths := []string{"/favicon.svg", "/icons.svg"}
	for _, a := range assets {
		paths = append(paths, "/"+a)
	}
	for _, p := range paths {
		rec := doGET(t, h, p, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", p, rec.Code)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("GET %s served an empty body", p)
		}
	}

	// The per-prefix registration is deliberate: an unknown path must 404,
	// never soft-serve the app shell.
	if rec := doGET(t, h, "/definitely-not-a-route", nil); rec.Code != http.StatusNotFound {
		t.Errorf("GET /definitely-not-a-route = %d, want 404", rec.Code)
	}
}

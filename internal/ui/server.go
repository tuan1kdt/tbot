// Package ui serves tbot's embedded web UI: a run list, a run detail view,
// and an answer form for paused runs. It is wired into cmd/worker — the
// package dials nothing and reads no environment itself; the worker passes
// in its already-dialed Temporal client and its resolved artifacts dir.
package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/workflow"
)

// temporalAPI is the narrow slice of client.Client the server uses;
// client.Client satisfies it structurally. Tests substitute a fake.
type temporalAPI interface {
	ListWorkflow(ctx context.Context, req *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error)
	DescribeWorkflowExecution(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error)
	QueryWorkflow(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error)
	GetWorkflow(ctx context.Context, workflowID, runID string) client.WorkflowRun
	SignalWorkflow(ctx context.Context, workflowID, runID, signalName string, arg any) error
	GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator
}

// Server holds the UI's dependencies. Construct with NewServer.
type Server struct {
	tc           temporalAPI
	artifactsDir string
}

// NewServer returns a Server backed by the given Temporal client and
// reading artifacts from artifactsDir (the same value the worker's
// activities write to).
func NewServer(tc temporalAPI, artifactsDir string) *Server {
	return &Server{tc: tc, artifactsDir: artifactsDir}
}

// Routes returns the UI's HTTP handler.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	// The SPA's static files: Vite's hashed bundles under /assets/ plus the
	// two root-level SVGs its index.html references. Registered per-prefix —
	// not a catch-all "/" file server — so GET /{$} stays the only HTML
	// route and an unknown path still 404s instead of soft-serving the app
	// shell.
	static := http.FileServerFS(webFS)
	mux.Handle("GET /assets/", static)
	mux.Handle("GET /favicon.svg", static)
	mux.Handle("GET /icons.svg", static)
	mux.HandleFunc("GET /api/runs", s.handleListRuns)
	mux.HandleFunc("GET /api/runs/{id}", s.handleRunDetail)
	mux.HandleFunc("POST /api/runs/{id}/signal", s.handleSignal)
	mux.HandleFunc("GET /api/runs/{id}/artifacts/{name}", s.handleArtifactContent)
	return mux
}

// requestTimeout bounds every Temporal round-trip made on behalf of one
// HTTP request.
const requestTimeout = 5 * time.Second

// runWorkflowType is the workflow type name of tbot runs, as registered by
// cmd/worker (RegisterWorkflow(workflow.Run) with no custom name).
const runWorkflowType = "Run"

// statusNames pins the JSON contract for Temporal execution statuses instead
// of relying on the protobuf enum's String().
var statusNames = map[enumspb.WorkflowExecutionStatus]string{
	enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING:          "running",
	enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED:        "completed",
	enumspb.WORKFLOW_EXECUTION_STATUS_FAILED:           "failed",
	enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED:         "canceled",
	enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED:       "terminated",
	enumspb.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW: "continued_as_new",
	enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT:        "timed_out",
}

func statusName(s enumspb.WorkflowExecutionStatus) string {
	if name, ok := statusNames[s]; ok {
		return name
	}
	return "unspecified"
}

type runSummary struct {
	WorkflowID string  `json:"workflowId"`
	RunID      string  `json:"runId"`
	Status     string  `json:"status"`
	StartTime  string  `json:"startTime"`
	CloseTime  *string `json:"closeTime"`
}

type artifactFile struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime string `json:"modTime"`
}

// activityStatus is one in-flight RunAgent activity as the page sees it:
// the decoded activities.AgentHeartbeat plus the two facts only Temporal
// knows (which attempt this is, and when the last heartbeat landed).
//
// Unlike State/RunResult this struct is UI-owned and never crosses a
// Temporal payload boundary, so it carries ordinary lowerCamel json tags.
//
// Every value here is at most ~48s old and often older: Temporal's activity
// task handler throttles heartbeats to ~80% of the HeartbeatTimeout (1m, set
// in internal/workflow/run.go), so this is a status line, not a stream. The
// live transcript is the .stream.jsonl artifact the tail panel reads.
type activityStatus struct {
	Agent         string `json:"agent"`
	Line          string `json:"line"`
	Events        int    `json:"events"`
	ElapsedSec    int    `json:"elapsedSec"`
	Attempt       int32  `json:"attempt"`
	LastHeartbeat string `json:"lastHeartbeat"` // RFC3339 UTC, "" when never
}

// runDetail composes the Temporal execution summary with the live GetState
// snapshot (running only), the final result (closed only), and the artifact
// files on disk. State and Result marshal workflow.State / workflow.RunResult
// verbatim — Go-cased keys — because adding json tags to those structs would
// change Temporal's payload encoding for already-recorded histories.
type runDetail struct {
	runSummary
	State       *workflow.State     `json:"state"`
	StateError  string              `json:"stateError,omitempty"`
	Result      *workflow.RunResult `json:"result"`
	ResultError string              `json:"resultError,omitempty"`
	Artifacts   []artifactFile      `json:"artifacts"`
	Graph       *graph              `json:"graph"`
	GraphError  string              `json:"graphError,omitempty"`
	// Activities carries the live per-agent heartbeat status lines. It rides
	// along on the DescribeWorkflowExecution the handler already makes — no
	// extra Temporal round-trip — and degrades to an empty list plus
	// ActivitiesError independently of state/result/graph.
	Activities      []activityStatus `json:"activities"`
	ActivitiesError string           `json:"activitiesError,omitempty"`
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	resp, err := s.tc.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{PageSize: 100})
	if err != nil {
		http.Error(w, "list workflows: "+err.Error(), http.StatusBadGateway)
		return
	}

	runs := make([]runSummary, 0, len(resp.GetExecutions()))
	for _, info := range resp.GetExecutions() {
		// Filter by type in Go rather than in the visibility query string —
		// portable across visibility store implementations.
		if info.GetType().GetName() != runWorkflowType {
			continue
		}
		runs = append(runs, summarize(info))
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].StartTime > runs[j].StartTime })

	writeJSON(w, map[string]any{"runs": runs})
}

func (s *Server) handleRunDetail(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	workflowID := r.PathValue("id")
	resp, ok := s.describe(ctx, w, workflowID)
	if !ok {
		return
	}
	info := resp.GetWorkflowExecutionInfo()

	detail := runDetail{runSummary: summarize(info), Artifacts: []artifactFile{}, Activities: []activityStatus{}}
	running := info.GetStatus() == enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING

	// The topology comes from the first history event for running and closed
	// runs alike; failure degrades to graphError, independent of state/result.
	if g, err := s.fetchGraph(ctx, workflowID, info.GetExecution().GetRunId()); err != nil {
		detail.GraphError = err.Error()
	} else {
		detail.Graph = g
	}

	// Per-agent heartbeat status, off the Describe response already in hand.
	// A closed run simply reports no pending activities, so this is an empty
	// list rather than a special case.
	if acts, err := s.pendingActivities(resp); err != nil {
		detail.ActivitiesError = err.Error()
	} else {
		detail.Activities = acts
	}

	if running {
		// Live state via the GetState query. A failure (worker down, replay
		// error) degrades to stateError — the Temporal summary still renders.
		if val, err := s.tc.QueryWorkflow(ctx, workflowID, "", workflow.GetStateQuery); err != nil {
			detail.StateError = err.Error()
		} else {
			var st workflow.State
			if err := val.Get(&st); err != nil {
				detail.StateError = err.Error()
			} else {
				detail.State = &st
			}
		}
	} else {
		// Closed: Get returns immediately. For FAILED/TERMINATED runs the
		// error *is* the result — surface it, don't 500.
		var result workflow.RunResult
		if err := s.tc.GetWorkflow(ctx, workflowID, info.GetExecution().GetRunId()).Get(ctx, &result); err != nil {
			detail.ResultError = err.Error()
		} else {
			detail.Result = &result
		}
	}

	// Artifacts land under the Temporal run ID, not the workflow ID. A
	// missing directory just means nothing has been written yet.
	entries, err := os.ReadDir(filepath.Join(s.artifactsDir, info.GetExecution().GetRunId()))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		detail.StateError = joinErrors(detail.StateError, "read artifacts dir: "+err.Error())
		entries = nil
	}
	for _, entry := range entries {
		fi, err := entry.Info()
		if err != nil {
			continue
		}
		detail.Artifacts = append(detail.Artifacts, artifactFile{
			Name:    entry.Name(),
			Size:    fi.Size(),
			ModTime: fi.ModTime().UTC().Format(time.RFC3339),
		})
	}

	writeJSON(w, detail)
}

type signalRequest struct {
	Name    string `json:"name"`
	Payload string `json:"payload"`
}

func (s *Server) handleSignal(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	var req signalRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "decode signal request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Payload == "" {
		http.Error(w, "payload is required", http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		req.Name = workflow.HumanAnswerSignal
	}

	// Empty run ID means "the latest run of this workflow ID" — same call
	// shape as cmd/signal, payload as a plain string.
	workflowID := r.PathValue("id")
	if err := s.tc.SignalWorkflow(ctx, workflowID, "", req.Name, req.Payload); err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, "signal workflow: "+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleArtifactContent(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	// Artifact names are agent-derived basenames; anything path-like is
	// hostile input, not a miss.
	name := r.PathValue("name")
	if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
		http.Error(w, "invalid artifact name", http.StatusBadRequest)
		return
	}

	resp, ok := s.describe(ctx, w, r.PathValue("id"))
	if !ok {
		return
	}
	runID := resp.GetWorkflowExecutionInfo().GetExecution().GetRunId()

	f, err := os.Open(filepath.Join(s.artifactsDir, runID, name))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "artifact not found", http.StatusNotFound)
			return
		}
		http.Error(w, "open artifact: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()

	// Agent output is untrusted: always plain text, never sniffed.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// A .stream.jsonl artifact GROWS in place under a stable URL while the
	// agent runs, and ServeContent is called with a zero modtime, so the
	// response carries neither Last-Modified nor ETag. Without no-store a
	// browser is free to heuristically cache the first 200 and pin the tail
	// panel to a stale prefix for the rest of the run.
	//
	// On the 416 path — which is the poller's normal steady state, "no new
	// bytes yet" — net/http's serveError DELETES this header (verified
	// against this Go version: fs.go serveError clears Cache-Control, Etag,
	// Last-Modified and Content-Encoding before calling http.Error). It
	// keeps Content-Range and the nosniff header, and resets Content-Type to
	// the same text/plain we set. That is fine: a 416 carries only a short
	// error string, and the poller reads Content-Range, not the body.
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// describe fetches the full Describe response for workflowID, writing the
// HTTP error response itself when the lookup fails (404 for unknown IDs).
//
// It returns the whole response rather than just WorkflowExecutionInfo so
// that handleRunDetail can read PendingActivities off the same call. That is
// the entire reason the heartbeat status line costs no extra Temporal
// round-trip: the page was already making this request for the summary.
func (s *Server) describe(ctx context.Context, w http.ResponseWriter, workflowID string) (*workflowservice.DescribeWorkflowExecutionResponse, bool) {
	resp, err := s.tc.DescribeWorkflowExecution(ctx, workflowID, "")
	if err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
		} else {
			http.Error(w, "describe workflow: "+err.Error(), http.StatusBadGateway)
		}
		return nil, false
	}
	return resp, true
}

// pendingActivities digests the RunAgent activities Temporal reports as
// in flight into per-agent status lines.
//
// The agent name MUST come out of the heartbeat payload. Temporal's
// PendingActivityInfo cannot supply it: ActivityId is a sequence number and
// ActivityType is the literal "RunAgent" for every agent alike, so with a
// fan-out in flight there would be no way to attribute N identical pending
// activities to their branches. That is also why the filter below compares
// against the activities.RunAgentActivity constant rather than a local
// "RunAgent" string — a rename there must not silently blank this panel.
func (s *Server) pendingActivities(resp *workflowservice.DescribeWorkflowExecutionResponse) ([]activityStatus, error) {
	out := []activityStatus{}
	for _, pa := range resp.GetPendingActivities() {
		if pa.GetActivityType().GetName() != activities.RunAgentActivity {
			continue
		}
		st := activityStatus{Attempt: pa.GetAttempt()}
		if hbTime := pa.GetLastHeartbeatTime(); hbTime != nil {
			st.LastHeartbeat = hbTime.AsTime().UTC().Format(time.RFC3339)
		}
		// An activity that has not heartbeated yet (just scheduled, or the
		// harness has produced nothing in its first ~48s) has no payloads.
		// Skip the converter entirely there: FromPayloads succeeds on nil
		// input and leaves a zero struct, which is indistinguishable from a
		// real heartbeat that happened to carry an empty agent name.
		if len(pa.GetHeartbeatDetails().GetPayloads()) == 0 {
			out = append(out, st)
			continue
		}
		var hb activities.AgentHeartbeat
		if err := converter.GetDefaultDataConverter().FromPayloads(pa.GetHeartbeatDetails(), &hb); err != nil {
			return nil, fmt.Errorf("decode heartbeat details: %w", err)
		}
		st.Agent, st.Line, st.Events, st.ElapsedSec = hb.Agent, hb.Line, hb.Events, hb.ElapsedSec
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Agent < out[j].Agent })
	return out, nil
}

// fetchGraph recovers the run's config from its first history event —
// WorkflowExecutionStarted.Input decodes to workflow.RunInput — and digests
// it into drawable topology. Works for running and closed runs alike; the
// caller degrades any error to runDetail.GraphError.
func (s *Server) fetchGraph(ctx context.Context, workflowID, runID string) (*graph, error) {
	iter := s.tc.GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	if !iter.HasNext() {
		return nil, errors.New("empty history")
	}
	event, err := iter.Next()
	if err != nil {
		return nil, fmt.Errorf("read first history event: %w", err)
	}
	attrs := event.GetWorkflowExecutionStartedEventAttributes()
	if attrs == nil {
		return nil, fmt.Errorf("first history event is %s, not a WorkflowExecutionStarted event", event.GetEventType())
	}
	var in workflow.RunInput
	if err := converter.GetDefaultDataConverter().FromPayloads(attrs.GetInput(), &in); err != nil {
		return nil, fmt.Errorf("decode workflow input: %w", err)
	}
	g := buildGraph(in.Config)
	return &g, nil
}

func summarize(info *workflowpb.WorkflowExecutionInfo) runSummary {
	summary := runSummary{
		WorkflowID: info.GetExecution().GetWorkflowId(),
		RunID:      info.GetExecution().GetRunId(),
		Status:     statusName(info.GetStatus()),
		StartTime:  info.GetStartTime().AsTime().UTC().Format(time.RFC3339),
	}
	if info.GetCloseTime() != nil {
		closeTime := info.GetCloseTime().AsTime().UTC().Format(time.RFC3339)
		summary.CloseTime = &closeTime
	}
	return summary
}

func joinErrors(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	indexHTML, err := fs.ReadFile(webFS, "index.html")
	if err != nil {
		http.Error(w, "read embedded index: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

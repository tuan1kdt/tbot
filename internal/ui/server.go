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
	info, ok := s.describe(ctx, w, workflowID)
	if !ok {
		return
	}

	detail := runDetail{runSummary: summarize(info), Artifacts: []artifactFile{}}
	running := info.GetStatus() == enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING

	// The topology comes from the first history event for running and closed
	// runs alike; failure degrades to graphError, independent of state/result.
	if g, err := s.fetchGraph(ctx, workflowID, info.GetExecution().GetRunId()); err != nil {
		detail.GraphError = err.Error()
	} else {
		detail.Graph = g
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

	info, ok := s.describe(ctx, w, r.PathValue("id"))
	if !ok {
		return
	}

	f, err := os.Open(filepath.Join(s.artifactsDir, info.GetExecution().GetRunId(), name))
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
	http.ServeContent(w, r, "", time.Time{}, f)
}

// describe fetches execution info for workflowID, writing the HTTP error
// response itself when the lookup fails (404 for unknown IDs).
func (s *Server) describe(ctx context.Context, w http.ResponseWriter, workflowID string) (*workflowpb.WorkflowExecutionInfo, bool) {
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
	return resp.GetWorkflowExecutionInfo(), true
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
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

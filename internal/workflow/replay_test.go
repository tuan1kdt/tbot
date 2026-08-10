package workflow_test

import (
	"fmt"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	sdkworkflow "go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"
)

// Replay tests in this package build a synthetic Temporal history by hand and
// feed it to worker.WorkflowReplayer. The SDK's TestWorkflowEnvironment keeps
// no history at all (it executes the workflow directly), so a hand-built
// history is the only way to exercise the real replay path — the one that
// turns a nondeterministic workflow into a corrupted run — without a live
// server.
//
// The builder mirrors what a real server records: one
// Scheduled/Started/Completed triple per workflow task, activities scheduled
// by the commands of the preceding workflow task, and a terminal
// WorkflowExecutionCompleted. An activity's ID is its own scheduled event ID
// (the SDK's command sequence number), assigned in the order the workflow
// called ExecuteActivity — which is exactly the ordering property fan-out must
// preserve.

const replayTaskQueue = "ReplayTaskQueue"

type historyBuilder struct {
	t      *testing.T
	events []*historypb.HistoryEvent
}

func newHistoryBuilder(t *testing.T) *historyBuilder {
	t.Helper()
	return &historyBuilder{t: t}
}

func (b *historyBuilder) next(typ enumspb.EventType) *historypb.HistoryEvent {
	e := &historypb.HistoryEvent{EventId: int64(len(b.events) + 1), EventType: typ}
	b.events = append(b.events, e)
	return e
}

func mustPayloads(t *testing.T, vals ...interface{}) *commonpb.Payloads {
	t.Helper()
	p, err := converter.GetDefaultDataConverter().ToPayloads(vals...)
	if err != nil {
		t.Fatalf("encode payloads: %v", err)
	}
	return p
}

// workflowStarted emits the WorkflowExecutionStarted event for workflow type
// wfType with the given already-encoded input.
func (b *historyBuilder) workflowStarted(wfType string, input *commonpb.Payloads) {
	e := b.next(enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED)
	e.Attributes = &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
		WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
			WorkflowType:        &commonpb.WorkflowType{Name: wfType},
			TaskQueue:           &taskqueuepb.TaskQueue{Name: replayTaskQueue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			Input:               input,
			WorkflowTaskTimeout: durationpb.New(time.Minute),
			Attempt:             1,
		},
	}
}

// workflowTask emits the Scheduled/Started/Completed triple of one workflow
// task, the boundary at which the SDK compares the commands the workflow code
// produced against the events that follow.
func (b *historyBuilder) workflowTask() {
	sched := b.next(enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)
	sched.Attributes = &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{
		WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{
			TaskQueue:           &taskqueuepb.TaskQueue{Name: replayTaskQueue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			StartToCloseTimeout: durationpb.New(time.Minute),
			Attempt:             1,
		},
	}
	started := b.next(enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED)
	started.Attributes = &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{
		WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{ScheduledEventId: sched.EventId},
	}
	completed := b.next(enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED)
	completed.Attributes = &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{
		WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: sched.EventId,
			StartedEventId:   started.EventId,
		},
	}
}

// activityScheduled emits ActivityTaskScheduled and returns its event ID. The
// activity ID is the event's own ID: the SDK derives an activity's ID from its
// command sequence number, which is exactly the event ID the scheduled event
// will take, so a hand-built history that used 1, 2, 3 would never match.
func (b *historyBuilder) activityScheduled(activityType string) int64 {
	e := b.next(enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED)
	e.Attributes = &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
		ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:             fmt.Sprintf("%d", e.EventId),
			ActivityType:           &commonpb.ActivityType{Name: activityType},
			TaskQueue:              &taskqueuepb.TaskQueue{Name: replayTaskQueue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			StartToCloseTimeout:    durationpb.New(30 * time.Minute),
			ScheduleToCloseTimeout: durationpb.New(30 * time.Minute),
		},
	}
	return e.EventId
}

// activityCompleted emits the Started/Completed pair for the activity
// scheduled at scheduledEventID, carrying result.
func (b *historyBuilder) activityCompleted(scheduledEventID int64, result *commonpb.Payloads) {
	started := b.next(enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED)
	started.Attributes = &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{
		ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: scheduledEventID, Attempt: 1},
	}
	done := b.next(enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED)
	done.Attributes = &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
		ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{
			ScheduledEventId: scheduledEventID,
			StartedEventId:   started.EventId,
			Result:           result,
		},
	}
}

// workflowCompleted emits the terminal WorkflowExecutionCompleted event.
func (b *historyBuilder) workflowCompleted(result *commonpb.Payloads) {
	e := b.next(enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED)
	e.Attributes = &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{
		WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{Result: result},
	}
}

func (b *historyBuilder) history() *historypb.History {
	return &historypb.History{Events: b.events}
}

// CoroutineActivityWorkflow is the smallest workflow exercising the SDK
// assumption the whole fan-out design rests on (spec §3.2(a)): an activity
// future created AND awaited on a context derived from the coroutine's own
// ctx, never from the parent's. If this were not allowed, workflow.Go could
// not run agent turns at all and the fan-out engine would need a
// future-per-branch settled from inside the coroutine instead.
func CoroutineActivityWorkflow(ctx sdkworkflow.Context) error {
	opts := sdkworkflow.ActivityOptions{StartToCloseTimeout: 30 * time.Minute}

	wg := sdkworkflow.NewWaitGroup(ctx)
	wg.Add(1)
	sdkworkflow.Go(ctx, func(gctx sdkworkflow.Context) {
		defer wg.Done()
		actx := sdkworkflow.WithActivityOptions(gctx, opts)
		_ = sdkworkflow.ExecuteActivity(actx, "TrivialActivity").Get(gctx, nil)
	})
	wg.Wait(ctx)
	return nil
}

// TestReplay_ActivityOnCoroutineDerivedContext is the gate the spec puts in
// front of the whole feature: it pins that deriving an activity context from
// a workflow.Go coroutine's own ctx, executing an activity on it, and blocking
// on the future from inside that coroutine replays cleanly on SDK v1.47.
func TestReplay_ActivityOnCoroutineDerivedContext(t *testing.T) {
	b := newHistoryBuilder(t)
	b.workflowStarted("CoroutineActivityWorkflow", nil)
	b.workflowTask()
	sched := b.activityScheduled("TrivialActivity")
	b.activityCompleted(sched, nil)
	b.workflowTask()
	b.workflowCompleted(nil)

	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(CoroutineActivityWorkflow)

	if err := replayer.ReplayWorkflowHistory(nil, b.history()); err != nil {
		t.Fatalf("ReplayWorkflowHistory: %v", err)
	}
}

// SequentialActivityWorkflow is the control for the test above: the same
// history shape, driven from the main coroutine.
func SequentialActivityWorkflow(ctx sdkworkflow.Context) error {
	actx := sdkworkflow.WithActivityOptions(ctx, sdkworkflow.ActivityOptions{StartToCloseTimeout: 30 * time.Minute})
	return sdkworkflow.ExecuteActivity(actx, "TrivialActivity").Get(ctx, nil)
}

// TestReplay_ActivityOnMainCoroutineContext is the control that keeps the test
// above honest: it replays the identical history against the same activity
// driven straight from the main coroutine. If both fail the history builder is
// wrong; only if this one passes and the coroutine one fails is the SDK
// assumption actually broken.
func TestReplay_ActivityOnMainCoroutineContext(t *testing.T) {
	b := newHistoryBuilder(t)
	b.workflowStarted("SequentialActivityWorkflow", nil)
	b.workflowTask()
	sched := b.activityScheduled("TrivialActivity")
	b.activityCompleted(sched, nil)
	b.workflowTask()
	b.workflowCompleted(nil)

	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(SequentialActivityWorkflow)

	if err := replayer.ReplayWorkflowHistory(nil, b.history()); err != nil {
		t.Fatalf("ReplayWorkflowHistory: %v", err)
	}
}

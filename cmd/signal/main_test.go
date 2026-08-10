package main

import (
	"context"
	"errors"
	"testing"

	"github.com/tuanla/tbot/internal/workflow"
)

func TestParseOptions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		want    options
		wantErr bool
	}{
		{
			name: "defaults to human-answer signal",
			args: []string{"-w", "wf-1", "-answer", "yes"},
			want: options{
				workflowID: "wf-1",
				signalName: workflow.HumanAnswerSignal,
				payload:    "yes",
			},
		},
		{
			name: "accepts payload alias",
			args: []string{"-w", "wf-1", "-name", "pr-approved", "-payload", "{\"pr\":42}"},
			want: options{
				workflowID: "wf-1",
				signalName: "pr-approved",
				payload:    "{\"pr\":42}",
			},
		},
		{
			name:    "errors on unknown flag",
			args:    []string{"-unknown"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseOptions(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseOptions() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("parseOptions() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		sendErr error
		wantErr string
	}{
		{
			name:    "requires workflow id",
			args:    []string{"-answer", "ok"},
			wantErr: "-w is required",
		},
		{
			name:    "requires payload",
			args:    []string{"-w", "wf-1"},
			wantErr: "-answer/-payload is required",
		},
		{
			name: "uses payload alias",
			args: []string{"-w", "wf-1", "-name", "pr-approved", "-payload", "{\"pr\":42}"},
		},
		{
			name:    "wraps signal errors",
			args:    []string{"-w", "wf-1", "-answer", "ok"},
			sendErr: errors.New("boom"),
			wantErr: "signal workflow wf-1: boom",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			called := false
			err := run(tt.args, func(_ context.Context, workflowID, signalName, payload string) error {
				called = true
				if workflowID == "" || signalName == "" || payload == "" {
					t.Fatalf("empty signal params: workflowID=%q signalName=%q payload=%q", workflowID, signalName, payload)
				}
				if tt.name == "uses payload alias" {
					if signalName != "pr-approved" {
						t.Fatalf("signalName = %q, want %q", signalName, "pr-approved")
					}
					if payload != "{\"pr\":42}" {
						t.Fatalf("payload = %q, want %q", payload, "{\"pr\":42}")
					}
				}
				return tt.sendErr
			})

			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error %q, got nil", tt.wantErr)
				}
				if err.Error() != tt.wantErr {
					t.Fatalf("error = %q, want %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if !called {
				t.Fatal("expected sender to be called")
			}
		})
	}
}

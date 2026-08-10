package config

import (
	"strings"
	"testing"
)

// baseValidConfig returns a minimal two-agent config that satisfies every
// semantic rule. Each test case starts from a fresh copy and mutates it to
// trigger exactly the violation(s) under test.
func baseValidConfig() Config {
	return Config{
		Version: "1",
		Start:   "coder",
		Agents: map[string]Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.schema.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.schema.json"},
		},
		Edges: []Edge{
			{From: "coder", On: StatusCompleted, To: "tester"},
			{From: "tester", On: StatusBugDetected, To: "coder", Loop: true},
			{From: "*", On: StatusNeedInfo, To: "human"},
		},
		Budgets: Budgets{
			CriticLoopMax:      5,
			ValidationRetryMax: 3,
			NeedInfoTimeout:    "30m",
		},
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*Config)
		wantValid  bool
		wantSubstr []string
	}{
		{
			name:      "baseline is valid",
			mutate:    func(c *Config) {},
			wantValid: true,
		},
		{
			name: "unknown harness",
			mutate: func(c *Config) {
				a := c.Agents["coder"]
				a.Harness = "gpt4"
				c.Agents["coder"] = a
			},
			wantSubstr: []string{"unknown harness", "gpt4"},
		},
		{
			name: "undefined from agent",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "ghost", On: StatusFailed, To: "tester"})
			},
			wantSubstr: []string{"undefined from agent", "ghost"},
		},
		{
			name: "undefined to agent",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "coder", On: StatusFailed, To: "ghost"})
			},
			wantSubstr: []string{"undefined to agent", "ghost"},
		},
		{
			name: "missing start",
			mutate: func(c *Config) {
				c.Start = ""
			},
			wantSubstr: []string{"start", "must not be empty"},
		},
		{
			name: "start names undefined agent",
			mutate: func(c *Config) {
				c.Start = "ghost"
			},
			wantSubstr: []string{"start", "undefined agent", "ghost"},
		},
		{
			name: "unreachable agent",
			mutate: func(c *Config) {
				c.Agents["reviewer"] = Agent{Harness: "mock", PromptTemplate: "r.md", ResponseSchema: "r.json"}
			},
			wantSubstr: []string{"unreachable agents", "reviewer"},
		},
		{
			name: "no terminal reachable",
			mutate: func(c *Config) {
				// Single agent whose every status loops back to itself via
				// wildcard edges: every reachable agent covers all five
				// statuses, so the run can never terminate.
				c.Agents = map[string]Agent{
					"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.schema.json"},
				}
				c.Start = "coder"
				c.Edges = []Edge{
					{From: "*", On: StatusCompleted, To: "coder"},
					{From: "*", On: StatusFailed, To: "coder"},
					{From: "*", On: StatusNeedInfo, To: "coder"},
					{From: "*", On: StatusTested, To: "coder"},
					{From: "*", On: StatusBugDetected, To: "coder"},
				}
			},
			wantSubstr: []string{"no terminal state reachable"},
		},
		{
			name: "duplicate (from, on) edge",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "coder", On: StatusCompleted, To: "tester"})
			},
			wantSubstr: []string{"duplicate", "from=\"coder\"", "on=\"COMPLETED\""},
		},
		{
			name: "need_info_timeout does not parse",
			mutate: func(c *Config) {
				c.Budgets.NeedInfoTimeout = "not-a-duration"
			},
			wantSubstr: []string{"need_info_timeout", "invalid duration"},
		},
		{
			name: "need_info_timeout not positive",
			mutate: func(c *Config) {
				c.Budgets.NeedInfoTimeout = "0s"
			},
			wantSubstr: []string{"need_info_timeout", "must be > 0"},
		},
		{
			name: "wait edge is valid",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "coder", On: StatusFailed, To: "coder", Wait: "2m"})
			},
			wantValid: true,
		},
		{
			name: "signal edge with signal_timeout is valid",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "tester", On: StatusCompleted, To: "coder", Signal: "pr-approved"})
				c.Budgets.SignalTimeout = "1h"
			},
			wantValid: true,
		},
		{
			name: "wait and signal are mutually exclusive",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "coder", On: StatusFailed, To: "coder", Wait: "2m", Signal: "pr-approved"})
				c.Budgets.SignalTimeout = "1h"
			},
			wantSubstr: []string{"wait and signal are mutually exclusive"},
		},
		{
			name: "wait does not parse",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "coder", On: StatusFailed, To: "coder", Wait: "soon"})
			},
			wantSubstr: []string{"wait", "invalid duration", "soon"},
		},
		{
			name: "wait not positive",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "coder", On: StatusFailed, To: "coder", Wait: "-5s"})
			},
			wantSubstr: []string{"wait", "must be > 0"},
		},
		{
			name: "signal collides with reserved name",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "tester", On: StatusCompleted, To: "coder", Signal: "human-answer"})
				c.Budgets.SignalTimeout = "1h"
			},
			wantSubstr: []string{"signal", "human-answer", "reserved"},
		},
		{
			name: "signal edge must not target human",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "tester", On: StatusCompleted, To: "human", Signal: "pr-approved"})
				c.Budgets.SignalTimeout = "1h"
			},
			wantSubstr: []string{"signal edges must not have to: \"human\""},
		},
		{
			name: "signal edge requires signal_timeout",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "tester", On: StatusCompleted, To: "coder", Signal: "pr-approved"})
			},
			wantSubstr: []string{"signal_timeout", "required"},
		},
		{
			name: "signal_timeout without signal edges is valid",
			mutate: func(c *Config) {
				c.Budgets.SignalTimeout = "1h"
			},
			wantValid: true,
		},
		{
			name: "signal_timeout does not parse",
			mutate: func(c *Config) {
				c.Budgets.SignalTimeout = "not-a-duration"
			},
			wantSubstr: []string{"signal_timeout", "invalid duration"},
		},
		{
			name: "signal_timeout not positive",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "tester", On: StatusCompleted, To: "coder", Signal: "pr-approved"})
				c.Budgets.SignalTimeout = "0s"
			},
			wantSubstr: []string{"signal_timeout", "must be > 0"},
		},
		{
			name: "cost_max_usd omitted is valid",
			mutate: func(c *Config) {
				c.Budgets.CostMaxUSD = 0
			},
			wantValid: true,
		},
		{
			name: "cost_max_usd positive is valid",
			mutate: func(c *Config) {
				c.Budgets.CostMaxUSD = 12.5
			},
			wantValid: true,
		},
		{
			name: "cost_max_usd negative is rejected",
			mutate: func(c *Config) {
				c.Budgets.CostMaxUSD = -1
			},
			wantSubstr: []string{"budgets.cost_max_usd", "must be > 0 when set"},
		},
		{
			name: "aggregates distinct violations",
			mutate: func(c *Config) {
				a := c.Agents["coder"]
				a.Harness = "gpt4"
				c.Agents["coder"] = a
				c.Edges = append(c.Edges, Edge{From: "coder", On: StatusCompleted, To: "tester"})
			},
			wantSubstr: []string{"unknown harness", "duplicate"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			tc.mutate(&cfg)

			err := cfg.Validate()
			if tc.wantValid {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Validate() = nil, want error")
			}
			for _, s := range tc.wantSubstr {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("Validate() error = %q, want substring %q", err.Error(), s)
				}
			}
		})
	}
}

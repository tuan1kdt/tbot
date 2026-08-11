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

// baseFanoutConfig returns the worked example from
// docs/specs/fanout-edges.md §2.3: coder fans out into linter and tester,
// joining at reviewer, with reviewer's BUG_DETECTED looping back to coder.
// It satisfies every semantic rule, including the fan-out-specific ones.
// Each test case starts from a fresh copy and mutates it to trigger exactly
// the violation(s) under test.
func baseFanoutConfig() Config {
	return Config{
		Version: "1",
		Start:   "coder",
		Agents: map[string]Agent{
			"coder":    {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.schema.json"},
			"linter":   {Harness: "mock", PromptTemplate: "linter.md", ResponseSchema: "tester.schema.json"},
			"tester":   {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.schema.json"},
			"reviewer": {Harness: "mock", PromptTemplate: "reviewer.md", ResponseSchema: "tester.schema.json"},
		},
		Edges: []Edge{
			{From: "coder", On: StatusCompleted, Fanout: []string{"linter", "tester"}, To: "reviewer"},
			{From: "reviewer", On: StatusBugDetected, To: "coder", Loop: true},
			{From: "*", On: StatusNeedInfo, To: "human"},
		},
		Budgets: Budgets{
			CriticLoopMax:      5,
			ValidationRetryMax: 3,
			NeedInfoTimeout:    "30m",
		},
	}
}

func TestValidate_Fanout(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*Config)
		wantValid  bool
		wantSubstr []string
	}{
		{
			name:      "baseline fanout config is valid",
			mutate:    func(c *Config) {},
			wantValid: true,
		},
		{
			name: "fanout member is an undefined agent",
			mutate: func(c *Config) {
				c.Edges[0].Fanout = []string{"linter", "ghost"}
			},
			wantSubstr: []string{"edge[0]: fanout: undefined agent", "ghost"},
		},
		{
			name: "fanout must not contain human",
			mutate: func(c *Config) {
				c.Edges[0].Fanout = []string{"linter", "human"}
			},
			wantSubstr: []string{"edge[0]: fanout: must not contain", "human"},
		},
		{
			name: "fanout duplicate agent",
			mutate: func(c *Config) {
				c.Edges[0].Fanout = []string{"linter", "linter"}
			},
			wantSubstr: []string{"edge[0]: fanout: duplicate agent", "linter"},
		},
		{
			name: "fanout width below minimum",
			mutate: func(c *Config) {
				c.Edges[0].Fanout = []string{"linter"}
			},
			wantSubstr: []string{"edge[0]: fanout: must have at least 2 agents, got 1"},
		},
		{
			name: "fanout must not contain the join target",
			mutate: func(c *Config) {
				c.Edges[0].Fanout = []string{"linter", "reviewer"}
			},
			wantSubstr: []string{"edge[0]: fanout: must not contain the join target", "reviewer"},
		},
		{
			name: "fanout must not contain the from agent",
			mutate: func(c *Config) {
				c.Edges[0].Fanout = []string{"linter", "coder"}
			},
			wantSubstr: []string{"edge[0]: fanout: must not contain the from agent", "coder"},
		},
		{
			name: "fanout edge must not target human",
			mutate: func(c *Config) {
				c.Edges[0].To = "human"
			},
			wantSubstr: []string{"edge[0]: fanout edges must not have to: \"human\""},
		},
		{
			name: "fanout edge must not set loop",
			mutate: func(c *Config) {
				c.Edges[0].Loop = true
			},
			wantSubstr: []string{"edge[0]: fanout edges must not set loop"},
		},
		{
			name: "fanout edge must not set signal",
			mutate: func(c *Config) {
				c.Edges[0].Signal = "pr-approved"
			},
			wantSubstr: []string{"edge[0]: fanout edges must not set signal"},
		},
		{
			name: "fanout edge must not have a wildcard from",
			mutate: func(c *Config) {
				// A wildcard fan-out edge is matched by EVERY agent's status,
				// including its own join's, so `reviewer COMPLETED` re-resolves
				// this very edge and forks again — an unbounded, paid,
				// single-edge cycle that nothing can stop, since `loop` (and
				// hence critic_loop_max) is forbidden on a fan-out edge.
				c.Edges[0].From = "*"
			},
			wantSubstr: []string{"edge[0]: fanout edges must not have from: \"*\""},
		},
		{
			name: "fanout edge must not join back into its own source",
			mutate: func(c *Config) {
				// The same single-edge cycle by the other route: the join is the
				// fan-out's own source, so the source re-emitting `on` re-forks
				// forever with no budget to bound it.
				c.Edges[0].To = "coder"
			},
			wantSubstr: []string{"edge[0]: fanout edges must not have to equal from (\"coder\")"},
		},
		{
			name: "fanout edge with wait is valid",
			mutate: func(c *Config) {
				c.Edges[0].Wait = "2m"
			},
			wantValid: true,
		},
		{
			name: "branch agent must not be the start agent",
			mutate: func(c *Config) {
				// linter has no outgoing edges of its own (the leaf rule), so
				// this alone does not make it unreachable or otherwise
				// invalid apart from the rule under test.
				c.Start = "linter"
				c.Agents["linter"] = Agent{Harness: "mock", PromptTemplate: "linter.md", ResponseSchema: "tester.schema.json"}
			},
			wantSubstr: []string{"fanout: branch agent \"linter\" must not be the start agent"},
		},
		{
			name: "branch agent must not be the to of an edge",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "reviewer", On: StatusTested, To: "linter"})
			},
			wantSubstr: []string{"edge[3]: fanout: branch agent \"linter\" must not be the to of an edge"},
		},
		{
			name: "branch agent must not be the from of an edge",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "linter", On: StatusTested, To: "coder"})
			},
			wantSubstr: []string{"edge[3]: fanout: branch agent \"linter\" must not be the from of an edge"},
		},
		{
			name: "branch agent from with wildcard from is exempt",
			mutate: func(c *Config) {
				// The wildcard NEED_INFO->human edge (index 2) has From ==
				// "*", which is exempt from the "must not be the from of an
				// edge" rule even though it governs every agent including
				// branch agents.
			},
			wantValid: true,
		},
		{
			name: "agent fans out from two different edges",
			mutate: func(c *Config) {
				c.Edges = append(c.Edges, Edge{From: "coder", On: StatusFailed, Fanout: []string{"linter", "tester"}, To: "reviewer"})
			},
			wantSubstr: []string{"edge[3]: fanout: agent", "also fans out from edge[0]"},
		},
		{
			name: "nested fan-out is rejected by the leaf rule",
			mutate: func(c *Config) {
				// linter itself fanning out would need an edge with
				// From == "linter", which rule 10 already forbids
				// unconditionally.
				c.Edges = append(c.Edges, Edge{From: "linter", On: StatusTested, Fanout: []string{"coder", "reviewer"}, To: "tester"})
			},
			wantSubstr: []string{"fanout: branch agent \"linter\" must not be the from of an edge"},
		},
		{
			name: "branch agent leaf is excluded from terminal-reachability",
			mutate: func(c *Config) {
				// Every real (non-branch) status loops coder back to
				// itself, so the run can never terminate. linter and tester
				// are branch leaves with zero outgoing edges: were they not
				// excluded from terminalReachable, their total lack of
				// status coverage would incorrectly satisfy "some status is
				// uncovered" and mask the real non-termination bug.
				c.Agents = map[string]Agent{
					"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.schema.json"},
					"linter": {Harness: "mock", PromptTemplate: "linter.md", ResponseSchema: "tester.schema.json"},
					"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.schema.json"},
				}
				c.Start = "coder"
				c.Edges = []Edge{
					{From: "*", On: StatusCompleted, To: "coder"},
					{From: "*", On: StatusFailed, To: "coder"},
					{From: "*", On: StatusNeedInfo, To: "coder"},
					{From: "*", On: StatusTested, To: "coder"},
					{From: "coder", On: StatusBugDetected, Fanout: []string{"linter", "tester"}, To: "coder"},
				}
			},
			wantSubstr: []string{"no terminal state reachable"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseFanoutConfig()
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

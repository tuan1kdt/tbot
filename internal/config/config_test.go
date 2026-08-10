package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoad_ExampleCriticLoop exercises Load against the real
// examples/critic-loop.json and checks the resolved agent paths.
func TestLoad_ExampleCriticLoop(t *testing.T) {
	const exampleRel = "../../examples/critic-loop.json"

	cfg, err := Load(exampleRel)
	if err != nil {
		t.Fatalf("Load(%q) returned error: %v", exampleRel, err)
	}

	exampleAbs, err := filepath.Abs(exampleRel)
	if err != nil {
		t.Fatalf("filepath.Abs(%q): %v", exampleRel, err)
	}
	exampleDir := filepath.Dir(exampleAbs)
	repoRoot := filepath.Dir(exampleDir)

	if cfg.Version != "1" {
		t.Errorf("Version = %q, want %q", cfg.Version, "1")
	}
	if cfg.Start != "coder" {
		t.Errorf("Start = %q, want %q", cfg.Start, "coder")
	}

	coder, ok := cfg.Agents["coder"]
	if !ok {
		t.Fatal("agents[coder] missing")
	}
	if !filepath.IsAbs(coder.PromptTemplate) {
		t.Errorf("coder.PromptTemplate = %q, want absolute path", coder.PromptTemplate)
	}
	wantPrompt := filepath.Join(exampleDir, "prompts/coder.md")
	if coder.PromptTemplate != wantPrompt {
		t.Errorf("coder.PromptTemplate = %q, want %q", coder.PromptTemplate, wantPrompt)
	}
	if !filepath.IsAbs(coder.ResponseSchema) {
		t.Errorf("coder.ResponseSchema = %q, want absolute path", coder.ResponseSchema)
	}
	wantSchema := filepath.Join(repoRoot, "schemas/responses/coder.json")
	if coder.ResponseSchema != wantSchema {
		t.Errorf("coder.ResponseSchema = %q, want %q", coder.ResponseSchema, wantSchema)
	}

	tester, ok := cfg.Agents["tester"]
	if !ok {
		t.Fatal("agents[tester] missing")
	}
	wantTesterPrompt := filepath.Join(exampleDir, "prompts/tester.md")
	if tester.PromptTemplate != wantTesterPrompt {
		t.Errorf("tester.PromptTemplate = %q, want %q", tester.PromptTemplate, wantTesterPrompt)
	}
	wantTesterSchema := filepath.Join(repoRoot, "schemas/responses/tester.json")
	if tester.ResponseSchema != wantTesterSchema {
		t.Errorf("tester.ResponseSchema = %q, want %q", tester.ResponseSchema, wantTesterSchema)
	}
}

// TestLoad_AlreadyAbsolutePathLeftAsIs checks that Load does not rewrite an
// already-absolute PromptTemplate/ResponseSchema.
func TestLoad_AlreadyAbsolutePathLeftAsIs(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	writeFile(t, cfgPath, `{
		"version": "1",
		"start": "coder",
		"agents": {
			"coder": {
				"harness": "mock",
				"prompt_template": "/abs/prompt.md",
				"response_schema": "schemas/coder.json"
			}
		},
		"edges": [
			{"from": "coder", "on": "COMPLETED", "to": "human"}
		],
		"budgets": {
			"critic_loop_max": 5,
			"validation_retry_max": 3,
			"need_info_timeout": "30m"
		}
	}`)

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	coder := cfg.Agents["coder"]
	if coder.PromptTemplate != "/abs/prompt.md" {
		t.Errorf("PromptTemplate = %q, want unchanged %q", coder.PromptTemplate, "/abs/prompt.md")
	}
	want := filepath.Join(dir, "schemas/coder.json")
	if coder.ResponseSchema != want {
		t.Errorf("ResponseSchema = %q, want %q", coder.ResponseSchema, want)
	}
}

// TestLoad_WaitAndSignalFields checks that a config using the wait, signal,
// and signal_timeout fields passes both the layer-1 JSON Schema (which keeps
// additionalProperties: false) and the layer-2 semantic rules.
func TestLoad_WaitAndSignalFields(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	writeFile(t, cfgPath, `{
		"version": "1",
		"start": "coder",
		"agents": {
			"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b"},
			"tester": {"harness": "mock", "prompt_template": "c", "response_schema": "d"}
		},
		"edges": [
			{"from": "coder", "on": "COMPLETED", "to": "tester", "signal": "pr-approved"},
			{"from": "tester", "on": "BUG_DETECTED", "to": "coder", "loop": true, "wait": "2m"}
		],
		"budgets": {
			"critic_loop_max": 5,
			"validation_retry_max": 3,
			"need_info_timeout": "30m",
			"signal_timeout": "1h"
		}
	}`)

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Edges[0].Signal; got != "pr-approved" {
		t.Errorf("Edges[0].Signal = %q, want %q", got, "pr-approved")
	}
	if got := cfg.Edges[1].Wait; got != "2m" {
		t.Errorf("Edges[1].Wait = %q, want %q", got, "2m")
	}
	if got := cfg.Budgets.SignalTimeout; got != "1h" {
		t.Errorf("Budgets.SignalTimeout = %q, want %q", got, "1h")
	}
}

// TestLoad_CostMaxUSDField checks that a config setting the optional
// budgets.cost_max_usd passes the layer-1 JSON Schema (which keeps
// additionalProperties: false on budgets) and reaches the parsed Config.
func TestLoad_CostMaxUSDField(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	writeFile(t, cfgPath, `{
		"version": "1",
		"start": "coder",
		"agents": {
			"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b"}
		},
		"edges": [
			{"from": "coder", "on": "COMPLETED", "to": "human"}
		],
		"budgets": {
			"critic_loop_max": 5,
			"validation_retry_max": 3,
			"need_info_timeout": "30m",
			"cost_max_usd": 12.5
		}
	}`)

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Budgets.CostMaxUSD; got != 12.5 {
		t.Errorf("Budgets.CostMaxUSD = %v, want %v", got, 12.5)
	}
}

// TestLoad_CostMaxUSDOmitted pins the backward-compatibility rule: a config
// that never mentions cost_max_usd still loads, and the field is the zero
// value (meaning: cost budget disabled).
func TestLoad_CostMaxUSDOmitted(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	writeFile(t, cfgPath, `{
		"version": "1",
		"start": "coder",
		"agents": {
			"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b"}
		},
		"edges": [
			{"from": "coder", "on": "COMPLETED", "to": "human"}
		],
		"budgets": {
			"critic_loop_max": 5,
			"validation_retry_max": 3,
			"need_info_timeout": "30m"
		}
	}`)

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Budgets.CostMaxUSD; got != 0 {
		t.Errorf("Budgets.CostMaxUSD = %v, want 0 (disabled)", got)
	}
}

// TestLoad_SchemaFailures checks that layer-1 (JSON Schema) violations
// surface as errors from Load.
func TestLoad_SchemaFailures(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		wantErr string
	}{
		{
			name: "missing required field",
			json: `{
				"version": "1",
				"start": "coder",
				"agents": {
					"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b"}
				},
				"edges": [
					{"from": "coder", "on": "COMPLETED", "to": "human"}
				]
			}`,
			wantErr: "budgets",
		},
		{
			name: "bad enum value for edge.on",
			json: `{
				"version": "1",
				"start": "coder",
				"agents": {
					"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b"}
				},
				"edges": [
					{"from": "coder", "on": "NOT_A_STATUS", "to": "human"}
				],
				"budgets": {"critic_loop_max": 1, "validation_retry_max": 1, "need_info_timeout": "1m"}
			}`,
			wantErr: "value must be one of",
		},
		{
			name: "wrong-typed field",
			json: `{
				"version": "1",
				"start": "coder",
				"agents": {
					"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b"}
				},
				"edges": [
					{"from": "coder", "on": "COMPLETED", "to": "human"}
				],
				"budgets": {"critic_loop_max": "five", "validation_retry_max": 1, "need_info_timeout": "1m"}
			}`,
			wantErr: "critic_loop_max",
		},
		{
			name: "cost_max_usd wrong type",
			json: `{
				"version": "1",
				"start": "coder",
				"agents": {
					"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b"}
				},
				"edges": [
					{"from": "coder", "on": "COMPLETED", "to": "human"}
				],
				"budgets": {"critic_loop_max": 1, "validation_retry_max": 1, "need_info_timeout": "1m", "cost_max_usd": "12.5"}
			}`,
			wantErr: "cost_max_usd",
		},
		{
			name: "cost_max_usd zero is rejected by the schema",
			json: `{
				"version": "1",
				"start": "coder",
				"agents": {
					"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b"}
				},
				"edges": [
					{"from": "coder", "on": "COMPLETED", "to": "human"}
				],
				"budgets": {"critic_loop_max": 1, "validation_retry_max": 1, "need_info_timeout": "1m", "cost_max_usd": 0}
			}`,
			wantErr: "cost_max_usd",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.json")
			writeFile(t, cfgPath, tc.json)

			_, err := Load(cfgPath)
			if err == nil {
				t.Fatal("Load: want error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Load error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

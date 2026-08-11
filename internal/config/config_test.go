package config

import (
	"bytes"
	"log"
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

// TestLoad_AllExamples walks every *.json file under examples/ (skipping
// *.mock.json, which are harness mock scripts, not configs) and checks it
// loads and validates unchanged. This is the backward-compatibility guard
// docs/specs/fanout-edges.md §9 Milestone A requires: adding the fanout
// vocabulary must not disturb any config written before it existed.
func TestLoad_AllExamples(t *testing.T) {
	const examplesDir = "../../examples"

	var paths []string
	err := filepath.WalkDir(examplesDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".mock.json") {
			return nil
		}
		if strings.HasSuffix(path, ".json") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%q): %v", examplesDir, err)
	}
	if len(paths) == 0 {
		t.Fatalf("no example configs found under %s", examplesDir)
	}

	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			if _, err := Load(path); err != nil {
				t.Errorf("Load(%q) returned error: %v", path, err)
			}
		})
	}
}

// TestLoad_FanoutExample exercises Load against examples/fanout.json and
// checks the fan-out edge's fields survive parsing and path resolution.
func TestLoad_FanoutExample(t *testing.T) {
	const exampleRel = "../../examples/fanout.json"

	cfg, err := Load(exampleRel)
	if err != nil {
		t.Fatalf("Load(%q) returned error: %v", exampleRel, err)
	}

	if cfg.Start != "coder" {
		t.Errorf("Start = %q, want %q", cfg.Start, "coder")
	}

	var fanoutEdge *Edge
	for i := range cfg.Edges {
		if len(cfg.Edges[i].Fanout) > 0 {
			fanoutEdge = &cfg.Edges[i]
			break
		}
	}
	if fanoutEdge == nil {
		t.Fatal("no fan-out edge found in examples/fanout.json")
	}
	wantFanout := []string{"linter", "tester"}
	if !slicesEqual(fanoutEdge.Fanout, wantFanout) {
		t.Errorf("Fanout = %v, want %v", fanoutEdge.Fanout, wantFanout)
	}
	if fanoutEdge.To != "reviewer" {
		t.Errorf("fan-out edge To = %q, want %q", fanoutEdge.To, "reviewer")
	}

	for _, name := range []string{"linter", "tester", "reviewer"} {
		agent, ok := cfg.Agents[name]
		if !ok {
			t.Fatalf("agents[%s] missing", name)
		}
		if !filepath.IsAbs(agent.PromptTemplate) {
			t.Errorf("%s.PromptTemplate = %q, want absolute path", name, agent.PromptTemplate)
		}
		if !filepath.IsAbs(agent.ResponseSchema) {
			t.Errorf("%s.ResponseSchema = %q, want absolute path", name, agent.ResponseSchema)
		}
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestLoad_FanoutWildcardHumanNeedInfoWarning pins §6.3 rule 14: a config
// with both a fan-out edge and a wildcard NEED_INFO->human edge loads
// successfully (the combination is valid, not an error) but Load logs a
// warning that the wildcard edge does not govern fan-out branch agents.
// examples/fanout.json is exactly this combination.
func TestLoad_FanoutWildcardHumanNeedInfoWarning(t *testing.T) {
	var buf bytes.Buffer
	origOutput := log.Writer()
	origFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(origOutput)
		log.SetFlags(origFlags)
	}()

	const exampleRel = "../../examples/fanout.json"
	if _, err := Load(exampleRel); err != nil {
		t.Fatalf("Load(%q) returned error: %v", exampleRel, err)
	}

	got := buf.String()
	for _, want := range []string{"fan-out", "wildcard", "NEED_INFO", "does not govern"} {
		if !strings.Contains(got, want) {
			t.Errorf("Load warning output = %q, want substring %q", got, want)
		}
	}
}

// TestLoad_FanoutWithoutWildcardHumanEdgeLogsNothing checks the warning is
// specific to the combination: a fan-out config with no wildcard
// NEED_INFO->human edge logs nothing.
func TestLoad_FanoutWithoutWildcardHumanEdgeLogsNothing(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	writeFile(t, cfgPath, `{
		"version": "1",
		"start": "coder",
		"agents": {
			"coder":    {"harness": "mock", "prompt_template": "a", "response_schema": "b"},
			"linter":   {"harness": "mock", "prompt_template": "c", "response_schema": "d"},
			"tester":   {"harness": "mock", "prompt_template": "e", "response_schema": "f"},
			"reviewer": {"harness": "mock", "prompt_template": "g", "response_schema": "h"}
		},
		"edges": [
			{"from": "coder", "on": "COMPLETED", "fanout": ["linter", "tester"], "to": "reviewer"}
		],
		"budgets": {
			"critic_loop_max": 5,
			"validation_retry_max": 3,
			"need_info_timeout": "30m"
		}
	}`)

	var buf bytes.Buffer
	origOutput := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origOutput)

	if _, err := Load(cfgPath); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := buf.String(); got != "" {
		t.Errorf("Load logged %q, want no output", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestLoad_AgentModelField checks the optional per-agent model: it round-trips
// verbatim when present, and an agent that omits it loads with the zero value
// (meaning: let the CLI choose, which is what every config did before the
// field existed).
func TestLoad_AgentModelField(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	writeFile(t, cfgPath, `{
		"version": "1",
		"start": "coder",
		"agents": {
			"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b", "model": "claude-opus-5"},
			"tester": {"harness": "mock", "prompt_template": "c", "response_schema": "d"}
		},
		"edges": [
			{"from": "coder", "on": "COMPLETED", "to": "tester"},
			{"from": "tester", "on": "COMPLETED", "to": "human"}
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
	if got := cfg.Agents["coder"].Model; got != "claude-opus-5" {
		t.Errorf("agents[coder].Model = %q, want %q", got, "claude-opus-5")
	}
	if got := cfg.Agents["tester"].Model; got != "" {
		t.Errorf("agents[tester].Model = %q, want \"\" (CLI default)", got)
	}
}

// TestLoad_AgentModelEmptyStringRejected pins the layer-1 minLength rule: an
// explicit "" is a config mistake, not a way to spell "the default" — omitting
// the key is.
func TestLoad_AgentModelEmptyStringRejected(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	writeFile(t, cfgPath, `{
		"version": "1",
		"start": "coder",
		"agents": {
			"coder": {"harness": "mock", "prompt_template": "a", "response_schema": "b", "model": ""}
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

	if _, err := Load(cfgPath); err == nil {
		t.Fatal("Load: want error for empty model, got nil")
	}
}

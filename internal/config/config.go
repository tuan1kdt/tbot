// Package config defines the tbot workflow config types, a loader that
// validates a config file against the layer-1 JSON Schema and layer-2
// semantic rules, and the agent response envelope shared with later tasks.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/tuanla/tbot/schemas"
)

// Config is the top-level tbot workflow config. It is passed as the
// Temporal workflow input in a later task, so it must stay a plain
// JSON-serializable value type: no unexported state, no funcs, no
// interfaces.
type Config struct {
	Version string           `json:"version"`
	Start   string           `json:"start"`
	Agents  map[string]Agent `json:"agents"`
	Edges   []Edge           `json:"edges"`
	Budgets Budgets          `json:"budgets"`
}

// Agent describes one AI coding agent in the workflow.
type Agent struct {
	Harness        string `json:"harness"`
	PromptTemplate string `json:"prompt_template"`
	ResponseSchema string `json:"response_schema"`
}

// Edge is a state-machine transition triggered by an agent's response status.
// At most one of Wait and Signal may be set: Wait pauses for a fixed duration
// before invoking To; Signal parks the workflow until the named external
// Temporal signal arrives.
type Edge struct {
	From   string `json:"from"`
	On     string `json:"on"`
	To     string `json:"to"`
	Loop   bool   `json:"loop,omitempty"`
	Wait   string `json:"wait,omitempty"`   // Go duration, e.g. "2m"
	Signal string `json:"signal,omitempty"` // Temporal signal name, e.g. "pr-approved"
}

// Budgets bounds retries and wait times for a workflow run.
type Budgets struct {
	CriticLoopMax      int    `json:"critic_loop_max"`
	ValidationRetryMax int    `json:"validation_retry_max"`
	NeedInfoTimeout    string `json:"need_info_timeout"`
	SignalTimeout      string `json:"signal_timeout,omitempty"` // Go duration; required iff any edge has Signal
	// CostMaxUSD ends a run BUDGET_EXHAUSTED once accounted USD reaches it.
	// 0/absent = disabled. Enforceable only over harnesses that report a cost
	// (claude-code today): a cursor-, codex- or mock-only run reports no cost
	// and is therefore never capped. See docs/architecture.md, "Cost
	// accounting".
	CostMaxUSD float64 `json:"cost_max_usd,omitempty"`
}

// KnownHarnesses are the harness names a worker's registry must provide.
// Kept here rather than imported from internal/harness so the config
// package has no dependency on the harness layer.
var KnownHarnesses = []string{"claude-code", "cursor", "codex", "mock"}

// ReservedSignalName is the Temporal signal name reserved for human answers
// to NEED_INFO parks (workflow.HumanAnswerSignal). Kept here rather than
// imported from internal/workflow so the config package has no dependency
// on the workflow layer.
const ReservedSignalName = "human-answer"

// schemaResourceID is the URL used to register and compile the embedded
// layer-1 schema with the jsonschema compiler. It is never resolved from
// disk; it only needs to be a stable, unique identifier.
const schemaResourceID = "workflow-config.schema.json"

// Load reads the config file at path, validates it against the layer-1 JSON
// Schema and the layer-2 semantic rules, and returns the parsed Config with
// every agent's PromptTemplate and ResponseSchema resolved to absolute
// paths relative to the directory containing the config file.
//
// The files named by PromptTemplate and ResponseSchema are not required to
// exist: a later task creates them.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}

	if err := validateSchema(raw); err != nil {
		return nil, fmt.Errorf("config: schema validation: %w", err)
	}

	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	absDir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("config: resolve directory of %s: %w", path, err)
	}
	for name, agent := range cfg.Agents {
		agent.PromptTemplate = resolvePath(absDir, agent.PromptTemplate)
		agent.ResponseSchema = resolvePath(absDir, agent.ResponseSchema)
		cfg.Agents[name] = agent
	}

	return &cfg, nil
}

// resolvePath resolves p to an absolute path relative to baseDir. An
// already-absolute p is left unchanged.
func resolvePath(baseDir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(baseDir, p)
}

// validateSchema checks raw against the embedded layer-1 JSON Schema.
func validateSchema(raw []byte) error {
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemas.WorkflowConfigSchema))
	if err != nil {
		return fmt.Errorf("parse embedded schema: %w", err)
	}

	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(schemaResourceID, schemaDoc); err != nil {
		return fmt.Errorf("load embedded schema: %w", err)
	}
	sch, err := compiler.Compile(schemaResourceID)
	if err != nil {
		return fmt.Errorf("compile embedded schema: %w", err)
	}

	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("parse config json: %w", err)
	}
	return sch.Validate(inst)
}

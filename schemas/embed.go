// Package schemas embeds the JSON Schema documents that live alongside this
// file, so they can be validated against without touching disk at runtime.
package schemas

import _ "embed"

// WorkflowConfigSchema is the raw contents of workflow-config.schema.json,
// the layer-1 JSON Schema for tbot workflow config files.
//
//go:embed workflow-config.schema.json
var WorkflowConfigSchema []byte

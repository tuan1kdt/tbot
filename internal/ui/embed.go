package ui

import _ "embed"

// indexHTML is the entire frontend: one page, inline CSS/JS, no external
// assets. Compiled in, never read from disk at runtime.
//
//go:embed index.html
var indexHTML []byte

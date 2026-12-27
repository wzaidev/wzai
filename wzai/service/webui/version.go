package webui

import "runtime"

// WebUIVersion identifies the built-in UI surface. It is surfaced by
// /api/overview so the frontend can warn when an old cached bundle is served.
const WebUIVersion = "1.1.0"

// runtimeVersion returns the Go toolchain version (for diagnostics).
func runtimeVersion() string { return runtime.Version() }

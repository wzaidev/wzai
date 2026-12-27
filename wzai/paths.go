package wzai

import (
	"path/filepath"
)

// accessControlPath is where the per-scope allow/block policy lives.
func accessControlPath(cwd string) string {
	return filepath.Join(cwd, "config", "core", "access-control.json")
}

package webui

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// loadJSONFile reads a JSON file into v if it exists; missing file is OK.
func loadJSONFile(path string, v any) {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return
	}
	_ = json.Unmarshal(raw, v)
}

// saveJSONFile atomically writes v as JSON (0600 — may contain credentials).
func saveJSONFile(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

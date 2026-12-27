package wzai

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/wzai/wzai/core"
	"gopkg.in/yaml.v3"
)

// ConfigPath locates the app config file: wzai.yaml preferred, then mioku.json.
func ConfigPath(cwd string) string {
	for _, name := range []string{"wzai.yaml", "wzai.yml", "mioku.json"} {
		p := filepath.Join(cwd, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(cwd, "wzai.yaml")
}

// LoadConfig reads framework config from cwd.
func LoadConfig(cwd string) (*core.Config, error) {
	p := ConfigPath(cwd)
	cfg := &core.Config{}
	raw, err := os.ReadFile(p)
	if err == nil && len(raw) > 0 {
		var unmarshal func([]byte, any) error
		if filepath.Ext(p) == ".json" {
			unmarshal = json.Unmarshal
		} else {
			unmarshal = yaml.Unmarshal
		}
		if err := unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", p, err)
		}
	}
	cfg.Defaults()
	return cfg, nil
}

// SaveConfig writes the config back (yaml).
func SaveConfig(path string, cfg *core.Config) error {
	var raw []byte
	var err error
	if filepath.Ext(path) == ".json" {
		raw, err = json.MarshalIndent(cfg, "", "  ")
	} else {
		raw, err = yaml.Marshal(cfg)
	}
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

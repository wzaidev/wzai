// Package webui provides config.md parsing for declarative plugin forms.
//
// Format (mioku config.md equivalent):
//
//	---
//	- key: base.enabled
//	  label: 启用
//	  type: switch
//	  defaultValue: true
//	- key: base.system_prompt
//	  label: 系统提示词
//	  type: textarea
//	---
//	# 插件配置
//
// ```mioku-field
// base.enabled
// ```
//
// ```mioku-fields
// base.model
// base.temperature
// ```
//
// Fields are rendered in order; markdown body is shown as documentation.
package webui

import (
	"bufio"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigField is one form field declared by a plugin's config.md.
type ConfigField struct {
	Key          string   `json:"key"` // e.g. "base.enabled" -> <plugin>/<config>.<path>
	Label        string   `json:"label"`
	Type         string   `json:"type"` // text|textarea|number|switch|select|multi-select|secret|json|array
	Description  string   `json:"description,omitempty"`
	Placeholder  string   `json:"placeholder,omitempty"`
	Required     bool     `json:"required,omitempty"`
	DefaultValue any      `json:"defaultValue,omitempty"`
	Options      []string `json:"options,omitempty"` // for select/multi-select
	Source       string   `json:"source,omitempty"`  // qq_friends|qq_groups for dynamic pickers
}

// ConfigPage is the parsed config.md content: frontmatter fields + docs body.
type ConfigPage struct {
	Plugin string        `json:"plugin"`
	Title  string        `json:"title"`
	Fields []ConfigField `json:"fields"`
	// Markdown is the doc body rendered above/between field groups.
	Markdown string `json:"markdown"`
	// FieldOrder lists fields referenced by mioku-field blocks in order.
	FieldOrder []string `json:"fieldOrder"`
}

// FrontmatterField mirrors the YAML frontmatter shape.
type frontmatterField struct {
	Key          string   `yaml:"key"`
	Label        string   `yaml:"label"`
	Type         string   `yaml:"type"`
	Description  string   `yaml:"description"`
	Placeholder  string   `yaml:"placeholder"`
	Required     bool     `yaml:"required"`
	DefaultValue any      `yaml:"defaultValue"`
	Options      []string `yaml:"options"`
	Source       string   `yaml:"source"`
}

var (
	frontmatterRe = regexp.MustCompile(`(?s)^---\s*\r?\n(.*?)\r?\n?---\s*\r?\n`)
	fieldBlockRe  = regexp.MustCompile("```mioku-fields?\\s*\\r?\\n([\\s\\S]*?)\\r?\\n?```")
)

// ParseConfigDocs parses a config.md file body. Returns nil+err if the input
// has no frontmatter (callers should fall back to a generic JSON view).
func ParseConfigDocs(plugin, content string) (*ConfigPage, error) {
	out := &ConfigPage{Plugin: plugin, Title: plugin}

	m := frontmatterRe.FindStringSubmatch(content)
	if m == nil {
		return nil, fmt.Errorf("no frontmatter in config.md")
	}
	frontmatter := m[1]
	body := strings.TrimPrefix(content, m[0])

	var fields []frontmatterField
	if err := yaml.Unmarshal([]byte(frontmatter), &fields); err != nil {
		return nil, fmt.Errorf("parse frontmatter: %w", err)
	}
	for _, f := range fields {
		if f.Key == "" || f.Label == "" {
			continue
		}
		cf := ConfigField{
			Key:          f.Key,
			Label:        f.Label,
			Type:         f.Type,
			Description:  f.Description,
			Placeholder:  f.Placeholder,
			Required:     f.Required,
			DefaultValue: f.DefaultValue,
			Options:      f.Options,
			Source:       f.Source,
		}
		if cf.Type == "" {
			cf.Type = "text"
		}
		out.Fields = append(out.Fields, cf)
	}

	// Parse mioku-field/mioku-fields blocks in order of appearance.
	sc := bufio.NewScanner(strings.NewReader(body))
	var md strings.Builder
	for sc.Scan() {
		md.WriteString(sc.Text() + "\n")
	}
	out.Markdown = md.String()

	for _, block := range fieldBlockRe.FindAllStringSubmatch(body, -1) {
		keys := strings.Fields(strings.TrimSpace(block[1]))
		out.FieldOrder = append(out.FieldOrder, keys...)
	}
	// Default: if no explicit blocks, use frontmatter order.
	if len(out.FieldOrder) == 0 {
		for _, f := range out.Fields {
			out.FieldOrder = append(out.FieldOrder, f.Key)
		}
	}

	return out, nil
}

// ConfigFileFor locates which config file owns a field key. "base.enabled" → ("base", "enabled").
func ConfigFileFor(key string) (configName, fieldPath string, err error) {
	idx := strings.Index(key, ".")
	if idx <= 0 {
		return "", "", fmt.Errorf("malformed key %q (want '<config>.<path>')", key)
	}
	return key[:idx], key[idx+1:], nil
}

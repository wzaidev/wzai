package core

// Config is the framework-level configuration (mioku.json equivalent of
// mioku's package.json#"mioku" block).
type Config struct {
	Prefix        string                          `json:"prefix" yaml:"prefix"`
	Owners        []any                           `json:"owners" yaml:"owners"` // string or number ids
	Admins        []any                           `json:"admins" yaml:"admins"`
	Plugins       []string                        `json:"plugins" yaml:"plugins"`
	PluginsDir    string                          `json:"plugins_dir" yaml:"plugins_dir"`
	ExternalDir   string                          `json:"external_dir" yaml:"external_dir"` // dir for external .so/.dll plugins
	ServicesDir   string                          `json:"services_dir" yaml:"services_dir"`
	LogLevel      string                          `json:"log_level" yaml:"log_level"`
	Dedup         bool                            `json:"dedup" yaml:"dedup"`
	OnlinePush    []any                           `json:"online_push" yaml:"online_push"`
	Adapters      map[string]any                  `json:"adapters" yaml:"adapters"`
	PluginConfigs map[string]any                  `json:"plugin_configs,omitempty" yaml:"plugin_configs,omitempty"` // raw passthrough for external plugins
	External      map[string]ExternalPluginConfig `json:"external,omitempty" yaml:"external,omitempty"`
}

// ExternalPluginConfig is per-external-plugin config.
type ExternalPluginConfig struct {
	Enabled  bool           `json:"enabled" yaml:"enabled"`
	Priority int            `json:"priority" yaml:"priority"`
	Config   map[string]any `json:"config" yaml:"config"`
}

func (c *Config) Defaults() {
	if c.Prefix == "" {
		c.Prefix = "."
	}
	if c.PluginsDir == "" {
		c.PluginsDir = "plugins"
	}
	if c.ExternalDir == "" {
		c.ExternalDir = "plugins_ext"
	}
	if c.ServicesDir == "" {
		c.ServicesDir = "services"
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
}

func idIn(list []any, id string) bool {
	for _, v := range list {
		if toString(v) == id {
			return true
		}
	}
	return false
}

func (c *Config) IsOwner(id string) bool { return idIn(c.Owners, id) }
func (c *Config) IsAdmin(id string) bool { return idIn(c.Admins, id) }
func (c *Config) IsOwnerOrAdmin(id string) bool {
	return c.IsOwner(id) || c.IsAdmin(id)
}

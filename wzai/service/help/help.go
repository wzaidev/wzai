// Package servicehelp is the mioku-service-help port: a HelpService registry
// where plugins register structured help info, plus catalog generation from
// the runtime command registry.
package servicehelp

import (
	"sort"
	"sync"
)

type Command struct {
	Cmd   string `json:"cmd" yaml:"cmd"`
	Desc  string `json:"desc" yaml:"desc"`
	Usage string `json:"usage,omitempty" yaml:"usage,omitempty"`
	Role  string `json:"role,omitempty" yaml:"role,omitempty"`
	// Plugin/Name are filled when the entry comes from the command registry.
	Plugin string `json:"plugin,omitempty" yaml:"plugin,omitempty"`
	Alias  string `json:"alias,omitempty" yaml:"alias,omitempty"`
}

type PluginHelp struct {
	Title       string    `json:"title" yaml:"title"`
	Description string    `json:"description" yaml:"description"`
	Commands    []Command `json:"commands" yaml:"commands"`
}

type Service struct {
	mu   sync.RWMutex
	help map[string]*PluginHelp // by plugin name
}

func New() *Service { return &Service{help: map[string]*PluginHelp{}} }

// clonePluginHelp 返回帮助条目的深拷贝：调用方拿到的是快照，修改它不会
// 影响服务内部状态，也不会与并发写入产生数据竞争。
func clonePluginHelp(h *PluginHelp) *PluginHelp {
	if h == nil {
		return nil
	}
	out := &PluginHelp{Title: h.Title, Description: h.Description}
	if h.Commands != nil {
		out.Commands = make([]Command, len(h.Commands))
		copy(out.Commands, h.Commands)
	}
	return out
}

func (s *Service) RegisterHelp(plugin string, h PluginHelp) {
	cp := clonePluginHelp(&h)
	s.mu.Lock()
	if s.help == nil {
		s.help = map[string]*PluginHelp{}
	}
	s.help[plugin] = cp
	s.mu.Unlock()
}

func (s *Service) UnregisterHelp(plugin string) {
	s.mu.Lock()
	delete(s.help, plugin)
	s.mu.Unlock()
}

// GetHelp 返回帮助条目的副本，避免调用方直接改写内部切片。
func (s *Service) GetHelp(plugin string) (*PluginHelp, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.help[plugin]
	if !ok {
		return nil, false
	}
	return clonePluginHelp(h), true
}

// GetAllHelp 返回全部帮助条目的副本。
func (s *Service) GetAllHelp() map[string]*PluginHelp {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*PluginHelp, len(s.help))
	for k, v := range s.help {
		out[k] = clonePluginHelp(v)
	}
	return out
}

// MergeCommands folds live command registrations into the help catalog. Help
// blocks declared by manifests take precedence for title/description, while
// command metadata (usage/role) is filled in from the registry.
func (s *Service) MergeCommands(cmds []Command) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.help == nil {
		s.help = map[string]*PluginHelp{}
	}
	for _, c := range cmds {
		h, ok := s.help[c.Plugin]
		if !ok {
			h = &PluginHelp{Title: c.Plugin}
			s.help[c.Plugin] = h
		}
		replaced := false
		for i := range h.Commands {
			if h.Commands[i].Cmd == c.Cmd || (h.Commands[i].Plugin != "" && h.Commands[i].Plugin == c.Plugin && h.Commands[i].Cmd == c.Cmd) {
				if c.Desc != "" {
					h.Commands[i].Desc = c.Desc
				}
				if c.Usage != "" {
					h.Commands[i].Usage = c.Usage
				}
				if c.Role != "" {
					h.Commands[i].Role = c.Role
				}
				if c.Alias != "" {
					h.Commands[i].Alias = c.Alias
				}
				h.Commands[i].Plugin = c.Plugin
				replaced = true
				break
			}
		}
		if !replaced {
			h.Commands = append(h.Commands, c)
		}
	}
	for _, h := range s.help {
		sort.SliceStable(h.Commands, func(i, j int) bool { return h.Commands[i].Cmd < h.Commands[j].Cmd })
	}
}

// SortedPlugins returns plugin names in display order.
func (s *Service) SortedPlugins() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.help))
	for k := range s.help {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

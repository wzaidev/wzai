package core

import (
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Command is a declaratively registered command (mioku ctx.command / karin
// command). Commands are matched before plugin message handlers, and the
// first match consumes the event.
type Command struct {
	// Name is the primary invocation word, e.g. "help".
	Name string
	// Aliases are alternate invocation words.
	Aliases []string
	// Match is an optional custom matcher. A string is matched as a literal
	// word (with whitespace-separated args); a *regexp.Regexp is matched
	// against the command body and its capture groups become Args.
	Match *regexp.Regexp
	// Description / Usage drive help output.
	Description string
	Usage       string
	// Permission is the minimum role required ("" == member).
	Permission Role
	// Priority orders commands (lower runs first); 0 means plugin default.
	Priority int
	// Prefixes overrides the global prefix list. An empty ("") entry allows
	// invoking the command without a prefix.
	Prefixes []string
	// Handler runs when the command matches.
	Handler func(*CommandContext)
}

// CommandContext is passed to Command.Handler.
type CommandContext struct {
	Ctx     *Event
	Event   *Event
	Command *Command
	// Text is the full trimmed message text.
	Text string
	// Body is the text after the matched prefix (and any custom match).
	Body string
	// Args are whitespace-split arguments (or regex capture groups).
	Args []string
	// Match is the regex match when Match was a regexp.
	Match []string
	// Prefix is the prefix that matched.
	Prefix string
}

// Arg returns the i-th argument or "".
func (c *CommandContext) Arg(i int) string {
	if i < 0 || i >= len(c.Args) {
		return ""
	}
	return c.Args[i]
}

// Rest joins arguments from index i onwards with spaces.
func (c *CommandContext) Rest(i int) string {
	if i < 0 {
		i = 0
	}
	if i >= len(c.Args) {
		return ""
	}
	return strings.Join(c.Args[i:], " ")
}

// Reply sends a reply to the command source.
func (c *CommandContext) Reply(input any, quote bool) (*SentMessage, error) {
	if c == nil || c.Event == nil {
		return nil, ErrNoBot
	}
	return c.Event.Reply(input, quote)
}

type commandEntry struct {
	cmd    *Command
	plugin string
	order  int
}

// CommandManager holds all registered commands and dispatches command lines.
type CommandManager struct {
	mu       sync.RWMutex
	commands []*commandEntry
	order    int
	perm     *Permission
	logger   *slog.Logger
	prefix   func() string
	// hooks are per-plugin access hooks from plugin manifests.
	hooks map[string][]AccessHook
}

// NewCommandManager creates a manager using perm for role checks and prefix
// as the default prefix provider.
func NewCommandManager(perm *Permission, prefix func() string, logger *slog.Logger) *CommandManager {
	if perm == nil {
		perm = NewPermission()
	}
	return &CommandManager{perm: perm, logger: logger, prefix: prefix, hooks: map[string][]AccessHook{}}
}

// SetPrefix swaps the default prefix provider (config hot reload).
func (m *CommandManager) SetPrefix(fn func() string) {
	m.mu.Lock()
	m.prefix = fn
	m.mu.Unlock()
}

// defaultPrefix returns the configured default prefix ("." when unset).
func (m *CommandManager) defaultPrefix() string {
	m.mu.RLock()
	fn := m.prefix
	m.mu.RUnlock()
	if fn == nil {
		return "."
	}
	if p := fn(); p != "" {
		return p
	}
	return "."
}

// Register adds a command owned by plugin and returns an unregister func.
func (m *CommandManager) Register(plugin string, cmd *Command) func() {
	if cmd == nil || cmd.Name == "" {
		return func() {}
	}
	m.mu.Lock()
	m.order++
	e := &commandEntry{cmd: cmd, plugin: plugin, order: m.order}
	m.commands = append(m.commands, e)
	sort.SliceStable(m.commands, func(i, j int) bool {
		a, b := m.commands[i], m.commands[j]
		if a.cmd.Priority != b.cmd.Priority {
			return a.cmd.Priority < b.cmd.Priority
		}
		return a.order < b.order
	})
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for i, x := range m.commands {
			if x == e {
				m.commands = append(m.commands[:i], m.commands[i+1:]...)
				return
			}
		}
	}
}

// SetAccessHooks stores manifest-declared access hooks for a plugin.
func (m *CommandManager) SetAccessHooks(plugin string, hooks []AccessHook) {
	m.mu.Lock()
	if len(hooks) == 0 {
		delete(m.hooks, plugin)
	} else {
		m.hooks[plugin] = hooks
	}
	m.mu.Unlock()
}

// List returns all registered commands (for help / webui).
type RegisteredCommand struct {
	Plugin      string   `json:"plugin"`
	Name        string   `json:"name"`
	Aliases     []string `json:"aliases,omitempty"`
	Description string   `json:"description,omitempty"`
	Usage       string   `json:"usage,omitempty"`
	Permission  Role     `json:"permission"`
	Priority    int      `json:"priority"`
	Match       string   `json:"match,omitempty"`
	Prefixes    []string `json:"prefixes,omitempty"`
}

// List returns a copy of every registered command, ordered for display.
func (m *CommandManager) List() []RegisteredCommand {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RegisteredCommand, 0, len(m.commands))
	for _, e := range m.commands {
		rc := RegisteredCommand{
			Plugin:      e.plugin,
			Name:        e.cmd.Name,
			Aliases:     append([]string{}, e.cmd.Aliases...),
			Description: e.cmd.Description,
			Usage:       e.cmd.Usage,
			Permission:  e.cmd.Permission,
			Priority:    e.cmd.Priority,
			Prefixes:    append([]string{}, e.cmd.Prefixes...),
		}
		if e.cmd.Match != nil {
			rc.Match = e.cmd.Match.String()
		}
		out = append(out, rc)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Plugin != out[j].Plugin {
			return out[i].Plugin < out[j].Plugin
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Count returns the number of registered commands.
func (m *CommandManager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.commands)
}

// dispatchResult carries a successful match.
type commandMatch struct {
	entry  *commandEntry
	body   string
	args   []string
	match  []string
	prefix string
}

// Dispatch tries to handle a message event as a command. It returns true when
// a command matched (even if the caller lacked permission and the event was
// silently dropped, mirroring mioku/karin semantics).
func (m *CommandManager) Dispatch(e *Event) bool {
	if e == nil || e.Message == nil {
		return false
	}
	text := strings.TrimSpace(e.Message.Text())
	if text == "" {
		return false
	}
	match := m.find(text)
	if match == nil {
		return false
	}
	entry := match.entry
	cmd := entry.cmd

	// Role requirement first; privileged users still need the role.
	if m.perm != nil && !m.perm.Allows(e, cmd.Permission) {
		return true
	}
	// Access-control (owners/admins bypass inside Allowed).
	if m.perm != nil && !m.perm.Allowed(e, entry.plugin, cmd.Name) {
		return true
	}
	if !m.hooksAllow(entry.plugin, match.body, e) {
		return true
	}
	if cmd.Handler == nil {
		return true
	}
	ctx := &CommandContext{
		Ctx:     e,
		Event:   e,
		Command: cmd,
		Text:    text,
		Body:    match.body,
		Args:    match.args,
		Match:   match.match,
		Prefix:  match.prefix,
	}
	defer func() {
		if r := recover(); r != nil && m.logger != nil {
			m.logger.Error("command handler panic", "plugin", entry.plugin, "command", cmd.Name, "err", r)
		}
	}()
	cmd.Handler(ctx)
	return true
}

// find locates the first command whose prefix+matcher accept text.
func (m *CommandManager) find(text string) *commandMatch {
	m.mu.RLock()
	entries := make([]*commandEntry, len(m.commands))
	copy(entries, m.commands)
	prefixFn := m.prefix
	m.mu.RUnlock()

	// 前缀提供函数在锁外调用：它可能回调管理器（SetPrefix/Count），
	// 在读锁内调用会与写锁互相等待。
	defaultPrefix := "."
	if prefixFn != nil {
		defaultPrefix = prefixFn()
		if defaultPrefix == "" {
			defaultPrefix = "."
		}
	}

	for _, entry := range entries {
		prefixes := normalizePrefixes(entry.cmd.Prefixes, defaultPrefix)
		body, prefix := stripPrefix(text, prefixes)
		if body == "" && prefix == "" {
			continue
		}
		if entry.cmd.Match != nil {
			loc := entry.cmd.Match.FindStringSubmatch(body)
			if loc == nil {
				// 正则里可能自带前缀（如 ^\.echo），这里回退到原始文本再匹配一次。
				loc = entry.cmd.Match.FindStringSubmatch(text)
			}
			if loc == nil {
				continue
			}
			args := loc[1:]
			if len(args) == 0 {
				args = splitFields(body)
			}
			return &commandMatch{entry: entry, body: body, args: args, match: loc, prefix: prefix}
		}
		candidates := append([]string{entry.cmd.Name}, entry.cmd.Aliases...)
		for _, cand := range candidates {
			if rest, ok := literalWord(body, cand); ok {
				return &commandMatch{entry: entry, body: body, args: splitFields(rest), prefix: prefix}
			}
		}
	}
	return nil
}

// hooksAllow evaluates manifest accessHooks for a plugin against the event.
func (m *CommandManager) hooksAllow(plugin, text string, e *Event) bool {
	m.mu.RLock()
	hooks := m.hooks[plugin]
	m.mu.RUnlock()
	if len(hooks) == 0 {
		return true
	}
	for _, h := range hooks {
		matched := false
		if h.Match != "" {
			if strings.HasPrefix(h.Match, "/") && strings.HasSuffix(h.Match, "/") && len(h.Match) > 2 {
				re, err := regexp.Compile(h.Match[1 : len(h.Match)-1])
				if err != nil {
					// 非法正则会让钩子永远不生效，这里显式记录错误。
					if m.logger != nil {
						m.logger.Warn("access hook regex invalid", "plugin", plugin, "hook", h.ID, "err", err)
					}
				} else if re.MatchString(text) {
					matched = true
				}
			} else if text == h.Match || strings.HasPrefix(text, h.Match) {
				matched = true
			}
		}
		if h.Event != "" && (e.Type == h.Event || routeIn(e.Routes, h.Event)) {
			matched = true
		}
		if !matched {
			continue
		}
		if !m.perm.Allowed(e, plugin, h.ID) {
			return false
		}
	}
	return true
}

func routeIn(routes []string, want string) bool {
	for _, r := range routes {
		if r == want {
			return true
		}
	}
	return false
}

// normalizePrefixes expands the prefix configuration for a command.
func normalizePrefixes(prefixes []string, def string) []string {
	if prefixes == nil {
		return []string{def}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return []string{def}
	}
	// Longest first so ".help" beats "" when both are configured.
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// stripPrefix returns the body after the longest matching prefix.
func stripPrefix(text string, prefixes []string) (body, prefix string) {
	for _, p := range prefixes {
		if p == "" {
			return strings.TrimSpace(text), ""
		}
		if strings.HasPrefix(text, p) {
			return strings.TrimSpace(strings.TrimPrefix(text, p)), p
		}
	}
	return "", ""
}

// literalWord matches word at the start of body, requiring end-of-string or
// whitespace after it.
func literalWord(body, word string) (rest string, ok bool) {
	body = strings.TrimSpace(body)
	if word == "" || !strings.HasPrefix(body, word) {
		return "", false
	}
	if len(body) == len(word) {
		return "", true
	}
	if body[len(word)] == ' ' || body[len(word)] == '\t' {
		return strings.TrimSpace(body[len(word):]), true
	}
	return "", false
}

func splitFields(s string) []string {
	fields := strings.Fields(s)
	if fields == nil {
		return []string{}
	}
	return fields
}

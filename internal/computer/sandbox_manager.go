package computer

// SandboxManager maps control-plane agents' sandbox_targets rows to live SSH
// executors and keeps the MultiExecutor's per-agent target tables in sync.
//
// Selection semantics:
//   - tool argument sandbox_target/target;
//   - group-scoped sandbox_target override (context);
//   - agent config sandbox_target (or default_sandbox);
//   - unique enabled target;
//   - local fallback when no target is enabled.
//
// Targets are isolated per agent: the request's agent id (context) selects the
// agent's target table/default, so same-named targets on different agents never
// mix. Explicit/group targets naming a missing or disabled target fail closed
// with a clear error. Multiple enabled targets without an explicit default fail
// closed with a clear error. Disabling/deleting a target closes its executor on
// refresh. Credentials only live in memory (decrypted by accounts); never logged.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/accounts"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/paths"
)

const sandboxRefreshTTL = 500 * time.Millisecond

type sandboxHandle struct {
	target accounts.RuntimeSandboxTarget
	svc    *Service
}

func (h *sandboxHandle) close() {
	if h == nil || h.svc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = h.svc.Stop(ctx)
}

// targetExecutor adapts a per-target computer.Service to Executor and closes
// the whole service (which closes its SSHExecutor) on Close.
type targetExecutor struct {
	svc *Service
}

func (t targetExecutor) Kind() string { return t.svc.Executor().Kind() }
func (t targetExecutor) RunCommand(ctx context.Context, command string, timeout time.Duration) (*Result, error) {
	return t.svc.Executor().RunCommand(ctx, command, timeout)
}
func (t targetExecutor) ReadFile(ctx context.Context, req FileReadRequest) (map[string]any, error) {
	return t.svc.Executor().ReadFile(ctx, req)
}
func (t targetExecutor) WriteFile(ctx context.Context, req FileWriteRequest) (map[string]any, error) {
	return t.svc.Executor().WriteFile(ctx, req)
}
func (t targetExecutor) ListDir(ctx context.Context, req DirListRequest) (map[string]any, error) {
	return t.svc.Executor().ListDir(ctx, req)
}
func (t targetExecutor) SearchFiles(ctx context.Context, req SearchRequest) (map[string]any, error) {
	return t.svc.Executor().SearchFiles(ctx, req)
}
func (t targetExecutor) Stat(ctx context.Context, path string) (*StatResult, error) {
	return t.svc.Executor().Stat(ctx, path)
}
func (t targetExecutor) Ping(ctx context.Context) error { return t.svc.Executor().Ping(ctx) }
func (t targetExecutor) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return t.svc.Stop(ctx)
}

type agentSandboxState struct {
	handles     map[string]*sandboxHandle
	defaultName string
	selection   error
}

// SandboxManager owns SSH target services for all control-plane agents.
type SandboxManager struct {
	mu      sync.Mutex
	svc     *accounts.Service
	agentID uint // primary/default agent (legacy AgentID==0 contexts)
	local   Executor
	baseCfg config.ComputerConfig
	log     *logger.Logger
	multi   *MultiExecutor

	agents      map[uint]*agentSandboxState
	lastRefresh time.Time
	onChanged   func(hasTargets bool)
}

// SetOnTargetsChanged registers a callback invoked after each refresh with
// whether any SSH target is currently active (used to toggle sandbox service
// availability when the local config is disabled).
func (m *SandboxManager) SetOnTargetsChanged(fn func(hasTargets bool)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onChanged = fn
	m.mu.Unlock()
}

// NewSandboxManager creates a manager bound to one primary agent; Refresh
// discovers and reconciles every agent in the control-plane database. Multi()
// is the routing executor to install on the main computer.Service.
func NewSandboxManager(svc *accounts.Service, agentID uint, local Executor, baseCfg config.ComputerConfig, log *logger.Logger) *SandboxManager {
	if log == nil {
		log = logger.Get("computer.sandbox")
	}
	m := &SandboxManager{
		svc: svc, agentID: agentID, local: local, baseCfg: baseCfg, log: log,
		agents: map[uint]*agentSandboxState{},
	}
	m.multi = NewMultiExecutor(local)
	m.multi.SetBeforePick(m.ensureFresh)
	return m
}

// Multi returns the routing executor.
func (m *SandboxManager) Multi() *MultiExecutor {
	if m == nil {
		return nil
	}
	return m.multi
}

// AgentID returns the primary agent id (legacy AgentID==0 routing default).
func (m *SandboxManager) AgentID() uint {
	if m == nil {
		return 0
	}
	return m.agentID
}

func (m *SandboxManager) stateLocked(agentID uint) *agentSandboxState {
	if m.agents == nil {
		m.agents = map[uint]*agentSandboxState{}
	}
	st := m.agents[agentID]
	if st == nil {
		st = &agentSandboxState{handles: map[string]*sandboxHandle{}}
		m.agents[agentID] = st
	}
	return st
}

// AgentTargets returns the names of live SSH targets for one agent.
func (m *SandboxManager) AgentTargets(agentID uint) []string {
	if m == nil || agentID == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.agents[agentID]
	if st == nil {
		return nil
	}
	out := make([]string, 0, len(st.handles))
	for name := range st.handles {
		out = append(out, name)
	}
	return out
}

// AgentDefaultTarget returns the selected default target name for one agent
// (empty = local).
func (m *SandboxManager) AgentDefaultTarget(agentID uint) string {
	if m == nil || agentID == 0 {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if st := m.agents[agentID]; st != nil {
		return st.defaultName
	}
	return ""
}

// Targets returns the names of live SSH targets for the primary agent.
func (m *SandboxManager) Targets() []string {
	if m == nil {
		return nil
	}
	return m.AgentTargets(m.agentID)
}

// DefaultTarget returns the selected default target name for the primary
// agent (empty = local).
func (m *SandboxManager) DefaultTarget() string {
	if m == nil {
		return ""
	}
	return m.AgentDefaultTarget(m.agentID)
}

// HasTargets reports whether at least one SSH target is active for any agent.
func (m *SandboxManager) HasTargets() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, st := range m.agents {
		if st != nil && len(st.handles) > 0 {
			return true
		}
	}
	return false
}

func (m *SandboxManager) ensureFresh() {
	if m == nil {
		return
	}
	m.mu.Lock()
	stale := time.Since(m.lastRefresh) >= sandboxRefreshTTL
	m.mu.Unlock()
	if stale {
		_ = m.Refresh(context.Background())
	}
}

func sameSandboxTarget(a, b accounts.RuntimeSandboxTarget) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Host == b.Host && a.Port == b.Port &&
		a.User == b.User && a.AuthType == b.AuthType && a.PrivateKey == b.PrivateKey &&
		a.Password == b.Password && a.WorkingDir == b.WorkingDir &&
		a.HostKeyFingerprint == b.HostKeyFingerprint && a.KnownHostsPath == b.KnownHostsPath &&
		a.AllowNetwork == b.AllowNetwork && strings.Join(a.AllowedTools, ",") == strings.Join(b.AllowedTools, ",")
}

// Refresh reconciles the live executors with the enabled sandbox_targets of
// every control-plane agent (discovered via accounts). Removed/disabled
// targets and deleted agents have their executors closed. Agents whose default
// sandbox_target changed are updated on the next refresh.
func (m *SandboxManager) Refresh(ctx context.Context) error {
	if m == nil || m.svc == nil {
		if m != nil && m.multi != nil {
			m.multi.SetTargets(map[string]Executor{}, "", nil)
		}
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastRefresh = time.Now()

	agentIDs, err := m.svc.AgentIDs()
	if err != nil {
		// Fall back to the primary agent if agent enumeration fails.
		if m.agentID != 0 {
			agentIDs = []uint{m.agentID}
		} else {
			agentIDs = nil
		}
	}
	wantAgents := make(map[uint]struct{}, len(agentIDs))
	for _, id := range agentIDs {
		if id != 0 {
			wantAgents[id] = struct{}{}
		}
	}
	if len(wantAgents) == 0 && m.agentID == 0 {
		// Legacy no-control-plane mode with no agents: keep whatever primary
		// state exists (usually none).
	}

	// Close and drop states for deleted agents.
	for id, st := range m.agents {
		if _, ok := wantAgents[id]; ok {
			continue
		}
		if st != nil {
			for _, h := range st.handles {
				h.close()
			}
		}
		delete(m.agents, id)
		if m.multi != nil {
			m.multi.ClearAgentTargets(id)
		}
	}

	var firstErr error
	for _, id := range agentIDs {
		if id == 0 {
			continue
		}
		if err := m.refreshAgentLocked(ctx, id); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// Legacy AgentID==0 contexts use the primary agent's table.
	if m.agentID != 0 {
		if st := m.agents[m.agentID]; st != nil {
			m.multi.SetTargets(m.executorMapLocked(st), st.defaultName, st.selection)
		} else {
			m.multi.SetTargets(map[string]Executor{}, "", nil)
		}
	} else {
		m.multi.SetTargets(map[string]Executor{}, "", nil)
	}
	if m.onChanged != nil {
		m.onChanged(m.anyTargetsLocked())
	}
	return firstErr
}

func (m *SandboxManager) anyTargetsLocked() bool {
	for _, st := range m.agents {
		if st != nil && len(st.handles) > 0 {
			return true
		}
	}
	return false
}

func (m *SandboxManager) refreshAgentLocked(ctx context.Context, agentID uint) error {
	st := m.stateLocked(agentID)
	loaded, err := m.svc.RuntimeSandboxTargets(agentID)
	if err != nil {
		st.selection = fmt.Errorf("加载 Agent 沙盒目标失败: %w", err)
		m.multi.SetAgentTargets(agentID, m.executorMapLocked(st), st.defaultName, st.selection)
		return err
	}

	want := make(map[string]accounts.RuntimeSandboxTarget, len(loaded))
	for _, row := range loaded {
		want[row.Name] = row
	}

	// Close and drop targets that were disabled/deleted.
	for name, handle := range st.handles {
		row, ok := want[name]
		if !ok || !sameSandboxTarget(row, handle.target) {
			m.log.Infof("关闭 SSH 沙盒执行器: agent=%d target=%s reason=%s", agentID, name,
				map[bool]string{true: "disabled_or_deleted", false: "changed"}[!ok])
			handle.close()
			delete(st.handles, name)
		}
	}

	// Create newly added / changed targets.
	for name, row := range want {
		if _, ok := st.handles[name]; ok {
			continue
		}
		handle, herr := m.buildHandle(ctx, agentID, row)
		if herr != nil {
			// Never log credentials; the error from SSHOptions validation is sanitized.
			m.log.Warnf("跳过不可用的 SSH 沙盒目标: agent=%d target=%s err=%v", agentID, name, herr)
			continue
		}
		st.handles[name] = handle
	}

	configuredDefault := strings.TrimSpace(m.svc.AgentDefaultSandboxTarget(agentID))
	st.defaultName, st.selection = "", nil
	switch {
	case configuredDefault != "":
		if _, ok := st.handles[configuredDefault]; ok {
			st.defaultName = configuredDefault
		} else {
			st.selection = fmt.Errorf("Agent 默认沙盒目标 %q 不存在或已禁用", configuredDefault)
		}
	case len(st.handles) == 1:
		for name := range st.handles {
			st.defaultName = name
		}
	case len(st.handles) > 1:
		st.selection = errors.New("存在多个沙盒目标，请通过工具参数 sandbox_target/target、群级 sandbox_target 或 Agent 配置 sandbox_target 指定")
	}
	m.multi.SetAgentTargets(agentID, m.executorMapLocked(st), st.defaultName, st.selection)
	return nil
}

func (m *SandboxManager) executorMapLocked(st *agentSandboxState) map[string]Executor {
	if st == nil {
		return map[string]Executor{}
	}
	out := make(map[string]Executor, len(st.handles))
	for name, h := range st.handles {
		out[name] = targetExecutor{svc: h.svc}
	}
	return out
}

func (m *SandboxManager) buildHandle(ctx context.Context, agentID uint, target accounts.RuntimeSandboxTarget) (*sandboxHandle, error) {
	opts := SSHOptions{
		Host: target.Host, Port: target.Port, User: target.User, AuthType: target.AuthType,
		PrivateKeyPEM: []byte(target.PrivateKey), Password: target.Password,
		HostKeyFingerprint: target.HostKeyFingerprint, KnownHostsPath: target.KnownHostsPath,
		WorkingDir: target.WorkingDir, AllowNetwork: target.AllowNetwork,
	}
	cfg := m.baseCfg
	cfg.Enabled = true
	cfg.SaveState = true
	cfg.WorkDir = filepath.Join(paths.Data(), "computer", "sandboxes", fmt.Sprintf("%d-%d", agentID, target.ID))
	svc, err := NewSSHService(cfg, opts)
	if err != nil {
		return nil, err
	}
	if err := svc.Start(ctx); err != nil {
		_ = svc.Stop(context.Background())
		return nil, err
	}
	// SSHExecutor validates WorkingDir as absolute POSIX. Host key verification
	// fails closed when neither fingerprint nor known_hosts is configured.
	return &sandboxHandle{target: target, svc: svc}, nil
}

// Close closes every target service for every agent.
func (m *SandboxManager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	agents := m.agents
	m.agents = map[uint]*agentSandboxState{}
	m.mu.Unlock()
	var firstErr error
	for _, st := range agents {
		if st == nil {
			continue
		}
		for _, h := range st.handles {
			if h != nil && h.svc != nil {
				if err := h.svc.Stop(context.Background()); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
	}
	return firstErr
}

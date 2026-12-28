package computer

// SandboxManager maps an agent's control-plane sandbox_targets rows to live
// SSH executors and keeps the MultiExecutor's target table in sync.
//
// Selection semantics:
//   - tool argument sandbox_target/target;
//   - agent config sandbox_target (or default_sandbox);
//   - unique enabled target;
//   - local fallback when no target is enabled.
//
// Multiple enabled targets without an explicit default fail closed with a
// clear error. Disabling/deleting a target closes its executor on refresh.
// Credentials only live in memory (decrypted by accounts); never logged.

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

// SandboxManager owns SSH target services for one agent.
type SandboxManager struct {
	mu      sync.Mutex
	svc     *accounts.Service
	agentID uint
	local   Executor
	baseCfg config.ComputerConfig
	log     *logger.Logger
	multi   *MultiExecutor

	handles     map[string]*sandboxHandle
	defaultName string
	lastRefresh time.Time
	selection   error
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

// NewSandboxManager creates a manager bound to one agent. Multi() is the
// routing executor to install on the main computer.Service.
func NewSandboxManager(svc *accounts.Service, agentID uint, local Executor, baseCfg config.ComputerConfig, log *logger.Logger) *SandboxManager {
	if log == nil {
		log = logger.Get("computer.sandbox")
	}
	m := &SandboxManager{
		svc: svc, agentID: agentID, local: local, baseCfg: baseCfg, log: log,
		handles: map[string]*sandboxHandle{},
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

// AgentID returns the bound agent id.
func (m *SandboxManager) AgentID() uint {
	if m == nil {
		return 0
	}
	return m.agentID
}

// Targets returns the names of live SSH targets.
func (m *SandboxManager) Targets() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.handles))
	for name := range m.handles {
		out = append(out, name)
	}
	return out
}

// DefaultTarget returns the selected default target name (empty = local).
func (m *SandboxManager) DefaultTarget() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.defaultName
}

// HasTargets reports whether at least one SSH target is active.
func (m *SandboxManager) HasTargets() bool {
	return len(m.Targets()) > 0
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
// the agent. Removed/disabled targets have their executors closed. A refresh
// due to target config changes recreates the changed target.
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

	var rows []accounts.RuntimeSandboxTarget
	if m.agentID != 0 {
		loaded, err := m.svc.RuntimeSandboxTargets(m.agentID)
		if err != nil {
			m.selection = fmt.Errorf("加载 Agent 沙盒目标失败: %w", err)
			m.multi.SetTargets(m.executorMapLocked(), m.defaultName, m.selection)
			return err
		}
		rows = loaded
	}

	want := make(map[string]accounts.RuntimeSandboxTarget, len(rows))
	for _, row := range rows {
		want[row.Name] = row
	}

	// Close and drop targets that were disabled/deleted.
	for name, handle := range m.handles {
		row, ok := want[name]
		if !ok || !sameSandboxTarget(row, handle.target) {
			m.log.Infof("关闭 SSH 沙盒执行器: target=%s reason=%s", name, map[bool]string{true: "disabled_or_deleted", false: "changed"}[!ok])
			handle.close()
			delete(m.handles, name)
		}
	}

	// Create newly added / changed targets.
	for name, row := range want {
		if _, ok := m.handles[name]; ok {
			continue
		}
		handle, err := m.buildHandle(ctx, row)
		if err != nil {
			// Never log credentials; the error from SSHOptions validation is sanitized.
			m.log.Warnf("跳过不可用的 SSH 沙盒目标: target=%s err=%v", name, err)
			continue
		}
		m.handles[name] = handle
	}

	configuredDefault := strings.TrimSpace(m.svc.AgentDefaultSandboxTarget(m.agentID))
	m.defaultName, m.selection = "", nil
	switch {
	case configuredDefault != "":
		if _, ok := m.handles[configuredDefault]; ok {
			m.defaultName = configuredDefault
		} else {
			m.selection = fmt.Errorf("Agent 默认沙盒目标 %q 不存在或已禁用", configuredDefault)
		}
	case len(m.handles) == 1:
		for name := range m.handles {
			m.defaultName = name
		}
	case len(m.handles) > 1:
		m.selection = errors.New("存在多个沙盒目标，请通过工具参数 sandbox_target/target 或 Agent 配置 sandbox_target 指定")
	}
	m.multi.SetTargets(m.executorMapLocked(), m.defaultName, m.selection)
	if m.onChanged != nil {
		m.onChanged(len(m.handles) > 0)
	}
	return nil
}

func (m *SandboxManager) executorMapLocked() map[string]Executor {
	out := make(map[string]Executor, len(m.handles))
	for name, h := range m.handles {
		out[name] = targetExecutor{svc: h.svc}
	}
	return out
}

func (m *SandboxManager) buildHandle(ctx context.Context, target accounts.RuntimeSandboxTarget) (*sandboxHandle, error) {
	opts := SSHOptions{
		Host: target.Host, Port: target.Port, User: target.User, AuthType: target.AuthType,
		PrivateKeyPEM: []byte(target.PrivateKey), Password: target.Password,
		HostKeyFingerprint: target.HostKeyFingerprint, KnownHostsPath: target.KnownHostsPath,
		WorkingDir: target.WorkingDir, AllowNetwork: target.AllowNetwork,
	}
	cfg := m.baseCfg
	cfg.Enabled = true
	cfg.SaveState = true
	cfg.WorkDir = filepath.Join(paths.Data(), "computer", "sandboxes", fmt.Sprintf("%d-%d", m.agentID, target.ID))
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

// Close closes every target service (used when the agent runtime stops).
func (m *SandboxManager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	handles := m.handles
	m.handles = map[string]*sandboxHandle{}
	m.mu.Unlock()
	var firstErr error
	for _, h := range handles {
		if h != nil && h.svc != nil {
			if err := h.svc.Stop(context.Background()); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

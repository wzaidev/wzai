package computer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type targetContextKey struct{}
type groupTargetContextKey struct{}
type agentIDContextKey struct{}

// WithAgentID attaches the control-plane agent id to ctx so MultiExecutor
// selects targets from that agent's sandbox target table.
func WithAgentID(ctx context.Context, agentID uint) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if agentID == 0 {
		return ctx
	}
	return context.WithValue(ctx, agentIDContextKey{}, agentID)
}

// AgentIDFromContext returns the agent id carried by ctx (0 when unset).
func AgentIDFromContext(ctx context.Context) uint {
	if ctx == nil {
		return 0
	}
	v, _ := ctx.Value(agentIDContextKey{}).(uint)
	return v
}

// WithTarget attaches an explicit sandbox target name to ctx (from the tool
// "sandbox_target"/"target" argument). It always takes precedence over a
// group-level target carried by WithGroupTarget.
func WithTarget(ctx context.Context, target string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return ctx
	}
	return context.WithValue(ctx, targetContextKey{}, target)
}

// TargetFromContext returns the explicit target name carried by ctx, if any.
func TargetFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(targetContextKey{}).(string)
	return strings.TrimSpace(v)
}

// WithGroupTarget attaches a group-scoped sandbox target override to ctx.
// Unlike WithTarget, an empty target is still recorded (ok=true) so callers
// can distinguish "group has no override / override cleared" from "this
// request did not come from a group override".
func WithGroupTarget(ctx context.Context, target string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, groupTargetContextKey{}, strings.TrimSpace(target))
}

// GroupTargetFromContext returns the group-scoped target carried by ctx and
// whether the context was marked with a group override (possibly empty).
func GroupTargetFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(groupTargetContextKey{}).(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(v), true
}

// MultiExecutor routes sandbox operations to the local executor or one of the
// configured SSH targets. Selection order:
//  1. explicit target argument on ctx (tool parameter sandbox_target/target);
//  2. group-scoped target override on ctx (group_settings.sandbox_target);
//  3. the agent's configured default target;
//  4. the unique target when exactly one target is enabled;
//  5. local executor when no target is configured.
//
// Explicit and group targets that name a missing/disabled target fail closed
// with a clear error instead of falling back. When several targets exist
// without a default, selection also fails closed instead of guessing.
//
// Targets may be registered per control-plane agent (SetAgentTargets). When
// ctx carries WithAgentID(id>0) the table for that agent is used exclusively,
// so targets with the same name belonging to different agents never mix. The
// legacy table (SetTargets) remains for AgentID==0 / single-agent callers.
type MultiExecutor struct {
	mu           sync.RWMutex
	local        Executor
	targets      map[string]Executor
	defaultName  string
	selectionErr error
	beforePick   func()

	agentTargets map[uint]*agentTargetSet
}

type agentTargetSet struct {
	targets      map[string]Executor
	defaultName  string
	selectionErr error
}

// NewMultiExecutor creates a routing executor with local fallback.
func NewMultiExecutor(local Executor) *MultiExecutor {
	return &MultiExecutor{local: local, targets: map[string]Executor{}}
}

// SetTargets replaces the target table and default selection metadata. The
// caller retains ownership of executors removed from the map (must Close them).
func (e *MultiExecutor) SetTargets(targets map[string]Executor, defaultName string, selectionErr error) {
	cp := make(map[string]Executor, len(targets))
	for k, v := range targets {
		cp[k] = v
	}
	e.mu.Lock()
	e.targets = cp
	e.defaultName = strings.TrimSpace(defaultName)
	e.selectionErr = selectionErr
	e.mu.Unlock()
}

// SetAgentTargets replaces the target table for one control-plane agent.
// An entry is stored even when targets is empty so an agent with no targets
// never falls back to another agent's targets.
func (e *MultiExecutor) SetAgentTargets(agentID uint, targets map[string]Executor, defaultName string, selectionErr error) {
	if agentID == 0 {
		e.SetTargets(targets, defaultName, selectionErr)
		return
	}
	cp := make(map[string]Executor, len(targets))
	for k, v := range targets {
		cp[k] = v
	}
	e.mu.Lock()
	if e.agentTargets == nil {
		e.agentTargets = map[uint]*agentTargetSet{}
	}
	e.agentTargets[agentID] = &agentTargetSet{
		targets: cp, defaultName: strings.TrimSpace(defaultName), selectionErr: selectionErr,
	}
	e.mu.Unlock()
}

// ClearAgentTargets removes the target table for a deleted agent.
func (e *MultiExecutor) ClearAgentTargets(agentID uint) {
	if e == nil || agentID == 0 {
		return
	}
	e.mu.Lock()
	delete(e.agentTargets, agentID)
	e.mu.Unlock()
}

// SetBeforePick registers a refresh callback invoked (throttled by caller)
// before target selection.
func (e *MultiExecutor) SetBeforePick(fn func()) {
	e.mu.Lock()
	e.beforePick = fn
	e.mu.Unlock()
}

// TargetNames returns the configured target names.
func (e *MultiExecutor) TargetNames() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]string, 0, len(e.targets))
	for name := range e.targets {
		out = append(out, name)
	}
	return out
}

// DefaultTarget returns the active default target name (empty means local).
func (e *MultiExecutor) DefaultTarget() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.defaultName
}

// Kind returns the kind of the currently selected backend (without ctx).
func (e *MultiExecutor) Kind() string {
	exec, err := e.pick(context.Background())
	if err != nil || exec == nil {
		return "multi"
	}
	return exec.Kind()
}

func (e *MultiExecutor) pick(ctx context.Context) (Executor, error) {
	e.mu.RLock()
	before := e.beforePick
	e.mu.RUnlock()
	if before != nil {
		before()
	}
	agentID := AgentIDFromContext(ctx)
	e.mu.RLock()
	defer e.mu.RUnlock()
	targets := e.targets
	defaultName := e.defaultName
	selectionErr := e.selectionErr
	if agentID != 0 {
		// Agent-scoped selection: missing agent entry means "no targets",
		// never another agent's targets.
		if set := e.agentTargets[agentID]; set != nil {
			targets = set.targets
			defaultName = set.defaultName
			selectionErr = set.selectionErr
		} else {
			targets = map[string]Executor{}
			defaultName = ""
			selectionErr = nil
		}
	}
	name := TargetFromContext(ctx)
	if name != "" {
		if exec, ok := targets[name]; ok && exec != nil {
			return exec, nil
		}
		return nil, fmt.Errorf("沙盒目标 %q 不存在或已禁用", name)
	}
	if groupTarget, marked := GroupTargetFromContext(ctx); marked && groupTarget != "" {
		if exec, ok := targets[groupTarget]; ok && exec != nil {
			return exec, nil
		}
		return nil, fmt.Errorf("群级沙盒目标 %q 不存在或已禁用", groupTarget)
	}
	if len(targets) == 0 {
		if e.local == nil {
			return nil, errors.New("没有可用的沙盒执行器")
		}
		return e.local, nil
	}
	if defaultName != "" {
		if exec, ok := targets[defaultName]; ok && exec != nil {
			return exec, nil
		}
	}
	if selectionErr != nil {
		return nil, selectionErr
	}
	if len(targets) == 1 {
		for _, exec := range targets {
			return exec, nil
		}
	}
	return nil, errors.New("存在多个沙盒目标，请通过工具参数 sandbox_target/target、群级 sandbox_target 或 Agent 配置 sandbox_target 指定")
}

// RunCommand delegates to the selected executor.
func (e *MultiExecutor) RunCommand(ctx context.Context, command string, timeout time.Duration) (*Result, error) {
	exec, err := e.pick(ctx)
	if err != nil {
		return nil, err
	}
	return exec.RunCommand(ctx, command, timeout)
}

// ReadFile delegates to the selected executor.
func (e *MultiExecutor) ReadFile(ctx context.Context, req FileReadRequest) (map[string]any, error) {
	exec, err := e.pick(ctx)
	if err != nil {
		return nil, err
	}
	return exec.ReadFile(ctx, req)
}

// WriteFile delegates to the selected executor.
func (e *MultiExecutor) WriteFile(ctx context.Context, req FileWriteRequest) (map[string]any, error) {
	exec, err := e.pick(ctx)
	if err != nil {
		return nil, err
	}
	return exec.WriteFile(ctx, req)
}

// ListDir delegates to the selected executor.
func (e *MultiExecutor) ListDir(ctx context.Context, req DirListRequest) (map[string]any, error) {
	exec, err := e.pick(ctx)
	if err != nil {
		return nil, err
	}
	return exec.ListDir(ctx, req)
}

// SearchFiles delegates to the selected executor.
func (e *MultiExecutor) SearchFiles(ctx context.Context, req SearchRequest) (map[string]any, error) {
	exec, err := e.pick(ctx)
	if err != nil {
		return nil, err
	}
	return exec.SearchFiles(ctx, req)
}

// Stat delegates to the selected executor.
func (e *MultiExecutor) Stat(ctx context.Context, path string) (*StatResult, error) {
	exec, err := e.pick(ctx)
	if err != nil {
		return nil, err
	}
	return exec.Stat(ctx, path)
}

// Ping delegates to the selected executor.
func (e *MultiExecutor) Ping(ctx context.Context) error {
	exec, err := e.pick(ctx)
	if err != nil {
		return err
	}
	return exec.Ping(ctx)
}

// Close closes all currently registered targets (local executor is no-op).
func (e *MultiExecutor) Close() error {
	e.mu.Lock()
	targets := e.targets
	e.targets = map[string]Executor{}
	e.mu.Unlock()
	var firstErr error
	for _, exec := range targets {
		if exec == nil {
			continue
		}
		if err := exec.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

var _ Executor = (*MultiExecutor)(nil)

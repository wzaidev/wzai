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

// WithTarget attaches an explicit sandbox target name to ctx (from the tool
// "target" argument).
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

// MultiExecutor routes sandbox operations to the local executor or one of the
// configured SSH targets. Selection order:
//  1. explicit target argument on ctx (tool parameter "target");
//  2. the agent's configured default target;
//  3. the unique target when exactly one target is enabled;
//  4. local executor when no target is configured.
//
// When several targets exist without a default, selection fails closed with a
// clear error instead of guessing.
type MultiExecutor struct {
	mu           sync.RWMutex
	local        Executor
	targets      map[string]Executor
	defaultName  string
	selectionErr error
	beforePick   func()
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
	e.mu.RLock()
	defer e.mu.RUnlock()
	name := TargetFromContext(ctx)
	if name != "" {
		if exec, ok := e.targets[name]; ok && exec != nil {
			return exec, nil
		}
		return nil, fmt.Errorf("沙盒目标 %q 不存在或已禁用", name)
	}
	if len(e.targets) == 0 {
		if e.local == nil {
			return nil, errors.New("没有可用的沙盒执行器")
		}
		return e.local, nil
	}
	if e.defaultName != "" {
		if exec, ok := e.targets[e.defaultName]; ok && exec != nil {
			return exec, nil
		}
	}
	if e.selectionErr != nil {
		return nil, e.selectionErr
	}
	if len(e.targets) == 1 {
		for _, exec := range e.targets {
			return exec, nil
		}
	}
	return nil, errors.New("存在多个沙盒目标，请通过工具参数 target 或 Agent 配置 sandbox_target 指定")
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

package computer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePickExecutor struct {
	name string
}

func (e fakePickExecutor) Kind() string { return e.name }
func (e fakePickExecutor) RunCommand(ctx context.Context, command string, timeout time.Duration) (*Result, error) {
	return &Result{Stdout: e.name}, nil
}
func (e fakePickExecutor) ReadFile(ctx context.Context, req FileReadRequest) (map[string]any, error) {
	return map[string]any{"executor": e.name}, nil
}
func (e fakePickExecutor) WriteFile(ctx context.Context, req FileWriteRequest) (map[string]any, error) {
	return map[string]any{"executor": e.name}, nil
}
func (e fakePickExecutor) ListDir(ctx context.Context, req DirListRequest) (map[string]any, error) {
	return map[string]any{"executor": e.name}, nil
}
func (e fakePickExecutor) SearchFiles(ctx context.Context, req SearchRequest) (map[string]any, error) {
	return map[string]any{"executor": e.name}, nil
}
func (e fakePickExecutor) Stat(ctx context.Context, path string) (*StatResult, error) {
	return &StatResult{Path: path, Mode: e.name}, nil
}
func (e fakePickExecutor) Ping(ctx context.Context) error { return nil }
func (e fakePickExecutor) Close() error                   { return nil }

func newPickTestMulti() *MultiExecutor {
	e := NewMultiExecutor(fakePickExecutor{name: "local"})
	e.SetTargets(map[string]Executor{
		"alpha": fakePickExecutor{name: "alpha"},
		"beta":  fakePickExecutor{name: "beta"},
	}, "alpha", nil)
	return e
}

func TestMultiExecutorPickOrderExplicitGroupDefaultAndMissing(t *testing.T) {
	e := newPickTestMulti()

	// Default target when neither explicit nor group context is present.
	exec, err := e.pick(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "alpha", exec.Kind())

	// Group-level override takes precedence over the agent default.
	exec, err = e.pick(WithGroupTarget(context.Background(), "beta"))
	require.NoError(t, err)
	assert.Equal(t, "beta", exec.Kind())

	// Explicit tool argument takes precedence over group-level override.
	ctx := WithTarget(WithGroupTarget(context.Background(), "beta"), "alpha")
	exec, err = e.pick(ctx)
	require.NoError(t, err)
	assert.Equal(t, "alpha", exec.Kind())

	// Empty group marker means "no group override" -> default target.
	exec, err = e.pick(WithGroupTarget(context.Background(), ""))
	require.NoError(t, err)
	assert.Equal(t, "alpha", exec.Kind())

	// Missing/disabled group target fails closed with a clear error.
	_, err = e.pick(WithGroupTarget(context.Background(), "missing"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "群级沙盒目标")
	assert.Contains(t, err.Error(), "missing")

	// Missing explicit target still fails closed with the explicit error.
	_, err = e.pick(WithTarget(context.Background(), "missing"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "沙盒目标")
}

func TestMultiExecutorGroupTargetIsPerContextNotShared(t *testing.T) {
	e := newPickTestMulti()
	ctxA := WithGroupTarget(context.Background(), "alpha")
	ctxB := WithGroupTarget(context.Background(), "beta")
	execA, err := e.pick(ctxA)
	require.NoError(t, err)
	execB, err := e.pick(ctxB)
	require.NoError(t, err)
	assert.Equal(t, "alpha", execA.Kind())
	assert.Equal(t, "beta", execB.Kind())
	// Plain context is unaffected by the two overrides.
	execDefault, err := e.pick(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "alpha", execDefault.Kind())
}

func TestToolArgumentOverridesGroupTarget(t *testing.T) {
	e := newPickTestMulti()
	base := WithGroupTarget(context.Background(), "beta")
	ctx, err := applyTargetArg(base, map[string]any{"sandbox_target": "alpha"})
	require.NoError(t, err)
	exec, err := e.pick(ctx)
	require.NoError(t, err)
	assert.Equal(t, "alpha", exec.Kind(), "explicit sandbox_target tool arg must win over group override")
	// With no explicit arg the group override still wins over default.
	exec, err = e.pick(base)
	require.NoError(t, err)
	assert.Equal(t, "beta", exec.Kind())
}

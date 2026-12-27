package toolcleanup

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunStartupVacuumIsIdempotent 验证真实接线的重复启动只收尾一次。
func TestRunStartupVacuumIsIdempotent(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	state := &MaintenanceTaskState{Phase: phaseAwaitingVacuum, Status: statusRunning}
	require.NoError(t, SaveState(ctx, state, false, ""))

	done, err := RunStartupVacuumIfNeeded(ctx)
	require.NoError(t, err)
	assert.True(t, done, "待完成 VACUUM 应收尾")

	done, err = RunStartupVacuumIfNeeded(ctx)
	require.NoError(t, err)
	assert.True(t, done, "完成后的第二次启动不应重复执行")

	final, err := GetState(ctx)
	require.NoError(t, err)
	assert.Equal(t, phaseDone, final.Phase)
	assert.Equal(t, statusDone, final.Status)
}

// TestRunStartupVacuumRejectsCanceledContext 验证取消不落成完成状态。
func TestRunStartupVacuumRejectsCanceledContext(t *testing.T) {
	newTestDB(t)
	base := context.Background()
	state := &MaintenanceTaskState{Phase: phaseAwaitingVacuum, Status: statusRunning}
	require.NoError(t, SaveState(base, state, false, ""))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done, err := RunStartupVacuumIfNeeded(ctx)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, done)

	final, err := GetState(base)
	require.NoError(t, err)
	assert.NotEqual(t, statusDone, final.Status, "取消后的维护不得标记完成")
}

package imagemaintenance

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunIfNeededRejectsCanceledContext 验证后台批量规整响应取消，而不是继续改库。
func TestRunIfNeededRejectsCanceledContext(t *testing.T) {
	newTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := RunIfNeeded(ctx)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
	state, err := GetState(context.Background())
	require.NoError(t, err)
	assert.Equal(t, statusPending, state.Status, "取消启动时不得写入 running/done")
}

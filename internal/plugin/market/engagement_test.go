// Package market 本地互动统计的单元测试。
package market

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestEngagementStoreIncrementsAndPersists 验证安装计数递增与持久化。
func TestEngagementStoreIncrementsAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engagement.json")
	store, err := NewEngagementStore(path)
	require.NoError(t, err)

	count, err := store.RecordInstall("tester.demo")
	require.NoError(t, err)
	require.Equal(t, 1, count)

	count, err = store.RecordInstall("tester.demo")
	require.NoError(t, err)
	require.Equal(t, 2, count)
	require.Equal(t, 2, store.Count("tester.demo"))
	require.Equal(t, 2, store.Total())

	count, err = store.RecordInstall("tester.other")
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, 3, store.Total())
	require.Len(t, store.Snapshot(), 2)

	// 重新打开后计数仍然存在。
	reopened, err := NewEngagementStore(path)
	require.NoError(t, err)
	require.Equal(t, 2, reopened.Count("tester.demo"))
	require.Equal(t, 3, reopened.Total())

	// 非法插件 ID。
	_, err = store.RecordInstall("   ")
	require.Error(t, err)
}

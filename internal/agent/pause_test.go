package agent

// 本文件钉住「**暂停必须真的暂停**」✓ ——
//
// ⚠️ 这是一个**真缺陷**（本轮修的）✓：
// `Pause()` 只把 `s.paused` 置为 true ✓，而 `paused` **只被 `State()` 读去显示** ✓
// ⇒ `Available()` 与 `Ask()` **都不看它** ✗✗ ⇒
// 「暂停」这个开关**形同虚设** ✗（外接 Agent 该停的时候照样被调用 ✗）。
// ⇒ 这是一个**假的安全开关** ✗✗ —— 比没有更危险 ✓。
//
// ⇒ 现在：`Available()` 返回 false ✓、`Ask()` 明确拒绝 ✓。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPauseActuallyStopsTheAgent 验证：暂停后 Agent **真的不接活**。
//
// ⚠️ 同时钉住「不该被拦的」✓：恢复之后必须**又能用了** ✓
// （否则就成了「一旦暂停就再也回不来」✗）。
func TestPauseActuallyStopsTheAgent(t *testing.T) {
	service, _ := newServiceWithFake(t)
	require.NoError(t, service.Start(context.Background()))
	require.True(t, service.Available(), "刚启动时应当可用")

	// 暂停。
	service.Pause()
	assert.True(t, service.Paused(), "Paused() 应当报告已暂停")
	assert.False(t, service.Available(),
		"暂停后 Available() 必须为 false（以前 paused 完全不参与判定 ⇒ 暂停形同虚设）")

	// 暂停期间 Ask 必须**明确拒绝**（而不是照常发出去 ✗）。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := service.Ask(ctx, "chat-1", "暂停期间的话")
	require.Error(t, err, "暂停期间的请求必须被拒绝")
	assert.Contains(t, err.Error(), "暂停",
		"错误信息应当说明是暂停导致的（模型/运维要知道原因）")

	// 状态快照里也要能看到暂停 ✓（这是运维唯一的可见性入口 ✓）。
	assert.Equal(t, true, service.State()["paused"], "状态快照应报告已暂停")
	assert.Equal(t, false, service.State()["available"], "状态快照的 available 应为 false")

	// 恢复之后**又能用了** ✓（防止「暂停＝永久停机」✗）。
	service.Resume()
	assert.False(t, service.Paused(), "恢复后 Paused() 应为 false")
	require.True(t, service.Available(), "恢复后必须重新可用")

	reply, err := service.Ask(ctx, "chat-1", "恢复后的话")
	require.NoError(t, err, "恢复后的请求必须被接受")
	assert.Equal(t, "你好，世界", reply)
}

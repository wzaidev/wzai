package computer

// 本文件钉住「压缩后重置读去重 ⇒ 重新给全文」这条行为。
//
// 背景：沙盒的 `read_file` 有读去重 ✓ —— 同一文件没变时第二次只回摘要 ✓（省 token ✓）。
// 但**上下文压缩**会把先前读到的正文挤出上下文 ✓ ⇒
// 此时若还回摘要 ⇒ 模型会去引用**它已经看不到**的内容 ✗✗。
//
// ⇒ 所以压缩后必须能重置一次 ✓（Hermes 的 `reset_file_dedup` ✓）。
// 这个测试钉住**重置这个动作本身的效果** ✓ ——
// 至于「压缩时有没有调它」⇒ 由 `internal/maisaka` 侧的接线钉住 ✓。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResetReadTrackingRestoresFullContent 验证：
// 重置之后，同一个文件再读**重新给全文** ✓（而不是摘要 ✓）。
func TestResetReadTrackingRestoresFullContent(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, _ := newFileTools(t, service)

	content := strings.Repeat("line of text\n", 50)
	target := filepath.Join(service.Workspace(), "reset.txt")
	require.NoError(t, os.WriteFile(target, []byte(content), 0o644))

	// 第一次读：全文 ✓。
	raw, err := readTool.Execute(context.Background(), map[string]any{"path": "reset.txt"})
	require.NoError(t, err)
	first, ok := raw.(map[string]any)
	require.True(t, ok)
	require.Equal(t, content, first["content"], "第一次读应当拿到全文")

	// 第二次读（文件没变）⇒ 只给摘要 ✓。
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "reset.txt"})
	require.NoError(t, err)
	second, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "unchanged", second["status"], "文件没变时第二次应当只回摘要")

	// 重置（上下文压缩后应当调一次）⇒ 再读必须重新给全文 ✓。
	service.ResetReadTracking()
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "reset.txt"})
	require.NoError(t, err)
	third, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, content, third["content"],
		"重置之后必须重新给全文（否则模型会引用它已经看不到的内容）")
}

// TestResetReadTrackingIsSafeWhenNothingWasRead 验证：
// 什么都没读过时重置**不会 panic** ✓（压缩可能发生在任何时候 ✓）。
func TestResetReadTrackingIsSafeWhenNothingWasRead(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, _ := newFileTools(t, service)

	assert.NotPanics(t, service.ResetReadTracking, "空账本重置不应 panic")

	// 重置之后第一次读仍然是全文 ✓。
	target := filepath.Join(service.Workspace(), "fresh.txt")
	require.NoError(t, os.WriteFile(target, []byte("fresh content"), 0o644))
	raw, err := readTool.Execute(context.Background(), map[string]any{"path": "fresh.txt"})
	require.NoError(t, err)
	first, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "fresh content", first["content"], "第一次读要拿到全文")
}

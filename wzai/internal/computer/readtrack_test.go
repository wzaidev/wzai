// 本文件覆盖读取去重（实现见 readtrack.go，对应 Hermes tools/file_tools_read_tracking.py）：
//
//   - TestRepeatedReadOfSameFileDoesNotReturnFullContentAgain：重复读同一文件只回摘要；
//   - TestReadTrackingInvalidatesWhenFileChanges：文件变了之后摘要失效，重新给全文。
//
// 目的是**省上下文**（不是安全）✓：同一个文件被反复读时，
// 每次都把全文塞进模型上下文 ⇒ token 成本爆炸 ✓。
package computer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRepeatedReadOfSameFileDoesNotReturnFullContentAgain 验证重复读取只回摘要：
//
//   - 第一次读 ⇒ 全文 ✓；
//   - 第二次读（文件没变）⇒ **摘要** ✓：没有正文 ✓，且长度明显更小 ✓（关键断言 ✓）。
func TestRepeatedReadOfSameFileDoesNotReturnFullContentAgain(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, _ := newFileTools(t, service)

	// 用一个不太小的文件，让“省了多少上下文”看得出来 ✓。
	content := strings.Repeat("line of text\n", 200)
	target := filepath.Join(service.Workspace(), "big.txt")
	require.NoError(t, os.WriteFile(target, []byte(content), 0o644))

	// 第一次读：全文 ✓。
	raw, err := readTool.Execute(context.Background(), map[string]any{"path": "big.txt"})
	require.NoError(t, err)
	first, ok := raw.(map[string]any)
	require.True(t, ok)
	require.Equal(t, content, first["content"], "第一次读应给全文")
	firstJSON, err := json.Marshal(first)
	require.NoError(t, err)

	// 第二次读同一个文件（文件没变）⇒ 只给摘要 ✓。
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "big.txt"})
	require.NoError(t, err)
	second, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "unchanged", second["status"], "文件没变时应回摘要")
	assert.Equal(t, false, second["content_returned"], "摘要应明确说明这次没有返回正文")
	assert.NotContains(t, second, "content", "摘要里不应有正文")
	assert.NotContains(t, strings.Join(fmtValues(second), " "), content[:64],
		"摘要里不应出现正文片段")

	secondJSON, err := json.Marshal(second)
	require.NoError(t, err)
	assert.Less(t, len(secondJSON), len(firstJSON)/10,
		"摘要应比全文小一个数量级（全文 %d 字节 vs 摘要 %d 字节）", len(firstJSON), len(secondJSON))
}

// TestReadTrackingInvalidatesWhenFileChanges 验证文件变了之后摘要失效：
// 读一次 → 文件被改 → 再读 ⇒ **重新给全文** ✓（不能给过期的摘要 ✓）。
func TestReadTrackingInvalidatesWhenFileChanges(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, _ := newFileTools(t, service)

	target := filepath.Join(service.Workspace(), "changing.txt")
	require.NoError(t, os.WriteFile(target, []byte("v1\n"), 0o644))

	// 第一次读：全文 ✓。
	raw, err := readTool.Execute(context.Background(), map[string]any{"path": "changing.txt"})
	require.NoError(t, err)
	first, ok := raw.(map[string]any)
	require.True(t, ok)
	require.Equal(t, "v1\n", first["content"], "第一次读应给全文")

	// 第二次读（还没变）⇒ 摘要 ✓（确认去重确实生效 ✓）。
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "changing.txt"})
	require.NoError(t, err)
	summary, ok := raw.(map[string]any)
	require.True(t, ok)
	require.Equal(t, "unchanged", summary["status"], "文件没变时应回摘要")

	// 文件被改掉 ⇒ 摘要失效 ⇒ 再读要给**新的全文** ✓。
	require.NoError(t, os.WriteFile(target, []byte("v2-changed\n"), 0o644))
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "changing.txt"})
	require.NoError(t, err)
	third, ok := raw.(map[string]any)
	require.True(t, ok)
	require.Equal(t, "v2-changed\n", third["content"],
		"文件变了之后必须重新给全文，不能给过期的摘要")
}

// fmtValues 把摘要里的值拼成一行（用于断言摘要不含正文片段 ✓）。
func fmtValues(payload map[string]any) []string {
	values := make([]string, 0, len(payload))
	for _, value := range payload {
		values = append(values, fmt.Sprint(value))
	}
	return values
}

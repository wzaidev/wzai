package maisaka

// 本文件验证"通用工具输出统一截断"（对齐 Hermes 的
// tools/tool_output_limits.py + tools/tool_output_truncate.py）：
//   - 超限时头尾保留、中间省略，并明示省略量；
//   - 未超限时逐字不变；
//   - 回归红线：read_tool_result 的 2000/2800 语义不受影响。

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/maisaka/tools"
)

// oversizeTool 是一个只返回超长输出的假电脑沙盒工具。
//
// 用来验证"所有工具结果的统一出口"（executeBuiltinTool）确实过了截断。
type oversizeTool struct{}

func (t *oversizeTool) Name() string        { return "run_command" }
func (t *oversizeTool) Description() string { return "返回超长输出的测试工具" }
func (t *oversizeTool) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}

func (t *oversizeTool) Execute(_ context.Context, _ map[string]any) (any, error) {
	lines := []string{"HEAD-第一行-" + strings.Repeat("头", 3000)}
	for i := 0; i < 2600; i++ {
		lines = append(lines, fmt.Sprintf("第%d行-%s", i, strings.Repeat("内", 40)))
	}
	lines = append(lines, "TAIL-最后一行-"+strings.Repeat("尾", 3000))
	return lines, nil
}

// TestToolOutputLimitKeepsHeadAndTailAndAnnounces 验证超限输出被截断到上限以内，
// 头尾都保留、中间被省略，并且结果里明示了「已截断」与原始长度。
func TestToolOutputLimitKeepsHeadAndTailAndAnnounces(t *testing.T) {
	// 造一个同时超"单行长度 / 行数 / 总字节"三个上限的输出：
	// 第一行超长（触发单行上限），整体行数超 2000（触发行数上限），
	// 加上每行内容又足够长，使总字节数远超 50KB（触发字节上限）。
	var sb strings.Builder
	sb.WriteString("HEAD-第一行-")
	sb.WriteString(strings.Repeat("头", 3000))
	sb.WriteString("\n")
	for i := 0; i < 2600; i++ {
		fmt.Fprintf(&sb, "第%d行-%s\n", i, strings.Repeat("内", 40))
	}
	sb.WriteString("TAIL-最后一行-")
	sb.WriteString(strings.Repeat("尾", 3000))
	sb.WriteString("\n")
	raw := sb.String()

	rawBytes := len(raw)
	rawLines := countToolOutputLines(raw)
	require.Greater(t, rawBytes, ToolOutputMaxBytes, "原始输出必须超字节上限")
	require.Greater(t, rawLines, ToolOutputMaxLines, "原始输出必须超行数上限")

	out := TruncateToolOutput(raw)

	// 1) 截断后的结果必须落在上限以内。
	assert.LessOrEqual(t, len(out), ToolOutputMaxBytes, "截断后字节数必须不超上限")
	assert.LessOrEqual(t, countToolOutputLines(out), ToolOutputMaxLines, "截断后行数必须不超上限")
	for _, line := range strings.Split(out, "\n") {
		assert.LessOrEqual(t, len(line), ToolOutputMaxLineLength, "截断后单行长度必须不超上限")
	}

	// 2) 头尾都还在（Hermes 的 HEAD_RATIO 头尾保留语义）。
	assert.Contains(t, out, "HEAD-第一行-", "头部必须保留")
	assert.Contains(t, out, "TAIL-最后一行-", "尾部必须保留")

	// 3) 中间被省略：中间的行号不应再出现。
	assert.NotContains(t, out, "第1300行-", "中间内容必须被省略")
	assert.Contains(t, out, toolOutputGapMarker, "中间省略处必须留占位标记")

	// 4) 必须明示「已截断」与原始长度（否则模型会把节选当成完整结果）。
	assert.Contains(t, out, "已截断", "结果必须写明已截断")
	assert.Contains(t, out, fmt.Sprintf("共 %d 字节 / %d 行", rawBytes, rawLines),
		"结果必须写明原始字节数与行数")
	assert.Contains(t, out, "省略", "结果必须写明省略量")

	// 5) 接线验证：所有工具结果的统一出口（executeBuiltinTool）确实过了这道截断。
	rt := NewRuntime(RuntimeOptions{SessionID: "s1", Platform: "test"})
	rt.SetComputerTools(map[string]contracts.Tool{"run_command": &oversizeTool{}})
	got := rt.executeBuiltinTool(context.Background(), "run_command", map[string]any{"command": "echo hi"})
	assert.Contains(t, got, "已截断", "工具结果回灌前必须先截断")
	assert.Contains(t, got, "HEAD-第一行-", "工具结果的头部必须保留")
	assert.Contains(t, got, "TAIL-最后一行-", "工具结果的尾部必须保留")
	assert.LessOrEqual(t, len(got), ToolOutputMaxBytes, "回灌给模型的结果必须不超字节上限")
}

// TestToolOutputLimitLeavesShortOutputUntouched 验证未超限的输出逐字不变，
// 并锁住 read_tool_result 的 2000/2800 语义（回归红线）。
func TestToolOutputLimitLeavesShortOutputUntouched(t *testing.T) {
	// 未超限的输出：逐字不变，也不加任何截断标记。
	short := "普通工具输出：一切正常。\n第二行也正常。"
	out := TruncateToolOutput(short)
	assert.Equal(t, short, out, "未超限的输出必须逐字不变")
	assert.NotContains(t, out, "已截断", "未超限的输出不得出现截断标记")

	// 未超限但很长（仍在上限以内）的输出同样逐字不变。
	var sb strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&sb, "第%d行\n", i)
	}
	within := sb.String()
	assert.Equal(t, within, TruncateToolOutput(within), "未超限的输出必须逐字不变")

	// 回归红线：read_tool_result 的 2000/2800 语义是"读回结果本身"那一层的
	// 既有行为，本次改动不得影响它。
	assert.Equal(t, 2000, tools.ReadDefaultMaxChars, "read_tool_result 默认长度必须仍是 2000")
	assert.Equal(t, 2800, tools.ReadMaxCharsLimit, "read_tool_result 上限必须仍是 2800")

	// 默认按 2000 字一段读，且末尾提示还有后续可读。
	stored := tools.StoredToolResult{
		ResultID: "r1",
		ToolName: "query_memory",
		Content:  strings.Repeat("甲", 5000),
	}
	segment := tools.ReadByOffset(stored, 0, tools.ReadDefaultMaxChars)
	assert.Contains(t, segment, strings.Repeat("甲", 2000), "默认应读满 2000 字")
	assert.NotContains(t, segment, strings.Repeat("甲", 2001), "默认不应超过 2000 字")
	assert.Contains(t, segment, "offset=2000", "应提示下一段位置")
}

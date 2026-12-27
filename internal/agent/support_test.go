// 本文件覆盖执行记录裁剪、Planner 状态持久化、图片附件转换与 Planner 增量逻辑。
package agent

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/llm"
)

// TestHistoryTrimByMaxMessages 验证按 MaxHistoryMessages 裁剪并落盘。
func TestHistoryTrimByMaxMessages(t *testing.T) {
	root := t.TempDir()
	history := NewHistory(root, 3)
	require.NoError(t, history.Load())

	for i := 0; i < 5; i++ {
		record := HistoryRecord{
			ID:   string(rune('a' + i)),
			Kind: "step",
			Items: []HistoryItem{{Parts: []HistoryPart{{
				Type: "text",
				Text: "记录",
			}}}},
		}
		require.NoError(t, history.Append(record))
	}
	require.Equal(t, 3, history.Len())

	records := history.Records()
	require.Equal(t, []string{"c", "d", "e"}, []string{records[0].ID, records[1].ID, records[2].ID})

	// 重新加载后仍然只有 3 条，说明裁剪已写回文件。
	reloaded := NewHistory(root, 3)
	require.NoError(t, reloaded.Load())
	require.Equal(t, 3, reloaded.Len())
	require.Equal(t, "e", reloaded.Records()[2].ID)
}

// TestHistoryIgnoresDuplicateIDs 验证重复 ID 不会重复提交。
func TestHistoryIgnoresDuplicateIDs(t *testing.T) {
	history := NewHistory(t.TempDir(), 10)
	require.NoError(t, history.Load())
	record := HistoryRecord{ID: "same", Kind: "step"}
	require.NoError(t, history.Append(record))
	require.NoError(t, history.Append(record))
	require.Equal(t, 1, history.Len())
}

// TestHistoryPackUnpackImages 验证图片按哈希落盘并可回填 base64。
func TestHistoryPackUnpackImages(t *testing.T) {
	root := t.TempDir()
	history := NewHistory(root, 10)
	require.NoError(t, history.Load())

	data := testPNG()
	items := []HistoryItem{{Parts: []HistoryPart{{
		Type: "image",
		Text: base64.StdEncoding.EncodeToString(data),
	}}}}
	packed, err := history.PackImages(items)
	require.NoError(t, err)
	require.Len(t, packed, 1)
	require.NotEmpty(t, packed[0].Parts[0].ImageFile)
	require.Equal(t, "image/png", packed[0].Parts[0].MIMEType)

	file := filepath.Join(root, "images", packed[0].Parts[0].ImageFile)
	_, err = os.Stat(file)
	require.NoError(t, err)

	unpacked, err := history.UnpackImages(packed)
	require.NoError(t, err)
	decoded, err := base64.StdEncoding.DecodeString(unpacked[0].Parts[0].Text)
	require.NoError(t, err)
	require.Equal(t, data, decoded)
}

// TestPlannerStateRoundTrip 验证 Planner 状态保存/加载/重置。
func TestPlannerStateRoundTrip(t *testing.T) {
	root := t.TempDir()
	state := NewPlannerStateAt(root, "session-abc")
	require.NoError(t, state.Load())
	require.Equal(t, "session-abc", state.Data.ChatID)
	require.Empty(t, state.Data.SessionID)

	state.Data.Seen = map[string]int{"k1": 2}
	state.Data.Policy = "policy-hash"
	state.Data.Pending = true
	state.Data.SessionID = "external-1"
	state.Data.StopReason = "end_turn"
	require.NoError(t, state.Save())

	reloaded := NewPlannerStateAt(root, "session-abc")
	require.NoError(t, reloaded.Load())
	require.Equal(t, 2, reloaded.Data.Seen["k1"])
	require.Equal(t, "policy-hash", reloaded.Data.Policy)
	require.True(t, reloaded.Data.Pending)
	require.Equal(t, "external-1", reloaded.Data.SessionID)
	require.Equal(t, "end_turn", reloaded.Data.StopReason)

	require.NoError(t, reloaded.Reset())
	_, err := os.Stat(reloaded.Path)
	require.True(t, os.IsNotExist(err))

	// 重置后再加载回到默认值。
	require.NoError(t, reloaded.Load())
	require.Empty(t, reloaded.Data.SessionID)
	require.False(t, reloaded.Data.Pending)
}

// TestPlannerStateRejectsMismatchedChat 验证归属不匹配会报错。
func TestPlannerStateRejectsMismatchedChat(t *testing.T) {
	root := t.TempDir()
	state := NewPlannerStateAt(root, "chat-a")
	require.NoError(t, state.Load())
	require.NoError(t, state.Save())

	raw, err := os.ReadFile(state.Path)
	require.NoError(t, err)
	var data map[string]any
	require.NoError(t, json.Unmarshal(raw, &data))
	data["chat_id"] = "chat-b"
	raw, err = json.Marshal(data)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(state.Path, raw, 0o644))

	other := NewPlannerStateAt(root, "chat-a")
	require.Error(t, other.Load())
}

// TestImageAttachmentConversion 验证图片附件到 base64 内容块与共享组件的转换。
func TestImageAttachmentConversion(t *testing.T) {
	data := testPNG()
	attachment, err := NewImageAttachment(data, "")
	require.NoError(t, err)
	require.Equal(t, "image/png", attachment.MIMEType)
	require.Equal(t, "png", attachment.Format)
	require.Equal(t, message.HashBytes(data), attachment.Hash)

	part := attachment.PromptPart()
	require.Equal(t, "image", part.Type)
	require.Equal(t, "image/png", part.MimeType)
	decoded, err := base64.StdEncoding.DecodeString(part.Data)
	require.NoError(t, err)
	require.Equal(t, data, decoded)

	component := attachment.Component()
	require.Equal(t, "image", component.FormatName())
	require.Equal(t, attachment.Hash, component.BinaryHash)

	// 共享组件转回 ACP 内容块。
	parts, err := PromptPartsFromComponents([]message.Component{
		&message.TextComponent{Text: "看图"},
		component,
	}, true)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	require.Equal(t, "text", parts[0].Type)

	// 未声明图片能力时必须报错。
	_, err = PromptPartsFromComponents([]message.Component{component}, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "图片输入能力")
}

// TestSaveAndLoadImageAttachment 验证图片按哈希保存与读取。
func TestSaveAndLoadImageAttachment(t *testing.T) {
	dir := t.TempDir()
	attachment, err := SaveImageAttachment(dir, testPNG())
	require.NoError(t, err)
	require.NotEmpty(t, attachment.Path)

	loaded, err := LoadImageAttachment(attachment.Path)
	require.NoError(t, err)
	require.Equal(t, attachment.Hash, loaded.Hash)
	require.Equal(t, attachment.MIMEType, loaded.MIMEType)
}

// TestRejectsInvalidImage 验证非图片数据被拒绝。
func TestRejectsInvalidImage(t *testing.T) {
	_, err := NewImageAttachment([]byte("not an image"), "")
	require.Error(t, err)
	_, err = NewImageAttachment(nil, "")
	require.Error(t, err)
}

// TestSelectDeltaKeepsDuplicateMessages 验证重复内容按出现次数同步。
func TestSelectDeltaKeepsDuplicateMessages(t *testing.T) {
	items := []PlannerItem{
		{ItemID: "1", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("在吗")}},
		{ItemID: "2", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("在吗")}},
	}
	delta, seen := SelectDelta(items, map[string]int{}, nil, nil, nil)
	require.Len(t, delta, 2)
	require.Len(t, seen, 1)

	// 第二次同步时两条重复内容都已见过，不再发送。
	delta, seen = SelectDelta(items, seen, nil, nil, nil)
	require.Empty(t, delta)
	require.Equal(t, 2, seen[ContentKeys(items[:1], nil)[0]])

	// 新增一条相同内容时只发送新增的那一条。
	items = append(items, PlannerItem{ItemID: "3", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("在吗")}})
	delta, _ = SelectDelta(items, seen, nil, nil, nil)
	require.Len(t, delta, 1)
	require.Equal(t, "3", delta[0].ItemID)
}

// TestSelectDeltaResendsChangedSystem 验证系统消息变化时重发。
func TestSelectDeltaResendsChangedSystem(t *testing.T) {
	system := []PlannerItem{{ItemID: "sys", Role: llm.RoleSystem, Parts: []llm.Part{llm.TextPart("新提示")}}}
	delta, seen := SelectDelta(system, map[string]int{}, nil, nil, nil)
	require.Len(t, delta, 1)
	_ = seen

	// previousSystem 与当前不同，即使内容已见过也要重发。
	previous := []string{"old-key"}
	delta, _ = SelectDelta(system, map[string]int{ContentKeys(system, nil)[0]: 1}, previous, nil, nil)
	require.Len(t, delta, 1)
}

// TestBuildPromptImages 验证图片作为独立 ACP 内容块发送。
func TestBuildPromptImages(t *testing.T) {
	items := []PlannerItem{{
		Role: llm.RoleUser,
		Parts: []llm.Part{
			llm.TextPart("看图"),
			llm.ImageBase64Part("image/png", base64.StdEncoding.EncodeToString(testPNG())),
		},
	}}
	prompt, err := BuildPrompt(items, "策略", true)
	require.NoError(t, err)
	require.Len(t, prompt, 3)
	require.Equal(t, "text", prompt[0].Type)
	require.Equal(t, "策略", prompt[0].Text)
	require.Equal(t, "text", prompt[1].Type)
	require.Equal(t, "image", prompt[2].Type)

	_, err = BuildPrompt(items, "", false)
	require.Error(t, err)
}

// TestPlannerDecisions 验证工具决策校验与回执。
func TestPlannerDecisions(t *testing.T) {
	tools := []llm.ToolOption{{
		Name: "read_file",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
			"required": []string{"path"},
		},
	}}
	decisions := NewPlannerDecisions(tools)
	decisions.SetActive(true)

	decision, err := decisions.Invoke("read_file", map[string]any{"path": "a.txt"})
	require.NoError(t, err)
	require.NotEmpty(t, decision.CallID)
	require.Len(t, decisions.Calls(), 1)
	require.Len(t, decisions.ToolCalls(), 1)

	_, err = decisions.Invoke("read_file", map[string]any{})
	require.Error(t, err)
	_, err = decisions.Invoke("unknown", map[string]any{"path": "a"})
	require.Error(t, err)

	decisions.SetActive(false)
	_, err = decisions.Invoke("read_file", map[string]any{"path": "a.txt"})
	require.Error(t, err)
}

// testPNG 返回一张最小 PNG（1x1 透明像素）。
func testPNG() []byte {
	data, _ := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==",
	)
	return data
}

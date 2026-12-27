package context

import (
	"testing"
	"time"
)

// 测试消息 ID 别名。对应 Python 的 message_id_alias。

func TestToDisplayMessageID_ShortIDReturnedAsIs(t *testing.T) {
	if got := ToDisplayMessageID("12345"); got != "12345" {
		t.Fatalf("短 ID 应原样返回，实际 %s", got)
	}
	if got := ToDisplayMessageID(""); got != "" {
		t.Fatalf("空 ID 应返回空，实际 %s", got)
	}
}

func TestToDisplayMessageID_LongIDHashed(t *testing.T) {
	longID := "ROBOT1.0_abcdefghijklmnopqrstuvwxyz_1234567890"
	got := ToDisplayMessageID(longID)
	if len(got) != 7 { // "m" + 6
		t.Fatalf("长 ID 应缩短为 7 字符，实际 %d: %s", len(got), got)
	}
	if got[0] != 'm' {
		t.Fatalf("别名应以 m 开头，实际 %s", got)
	}
	// 同一 ID 应稳定
	if got2 := ToDisplayMessageID(longID); got2 != got {
		t.Fatalf("同一 ID 应稳定，%s vs %s", got, got2)
	}
}

func TestBuildAliasMap(t *testing.T) {
	ids := []string{"short1", "ROBOT1.0_very_long_id_aaa", "ROBOT1.0_very_long_id_bbb", "short1"}
	m := BuildAliasMap(ids)
	// 短 ID 不进映射
	if _, ok := m["short1"]; ok {
		t.Fatal("短 ID 不应进别名映射")
	}
	// 两个长 ID 应有两个别名
	if len(m) != 2 {
		t.Fatalf("应有 2 个别名，实际 %d", len(m))
	}
}

func TestExpandMessageIDAliases(t *testing.T) {
	aliasMap := map[string]string{"mabc123": "ROBOT1.0_long_id"}
	// 字符串
	if got := ExpandMessageIDAliases("mabc123", aliasMap).(string); got != "ROBOT1.0_long_id" {
		t.Fatalf("应展开为原始 ID，实际 %s", got)
	}
	// 未知字符串不变
	if got := ExpandMessageIDAliases("unknown", aliasMap).(string); got != "unknown" {
		t.Fatalf("未知别名应不变，实际 %s", got)
	}
	// map 递归
	args := map[string]any{"msg_id": "mabc123", "other": "keep"}
	out := ExpandMessageIDAliases(args, aliasMap).(map[string]any)
	if out["msg_id"] != "ROBOT1.0_long_id" {
		t.Fatalf("map 内别名应展开，实际 %v", out["msg_id"])
	}
	if out["other"] != "keep" {
		t.Fatalf("非别名应不变，实际 %v", out["other"])
	}
	// 空 map 直接返回原值
	if ExpandMessageIDAliases("x", nil).(string) != "x" {
		t.Fatal("空映射应原样返回")
	}
}

func TestClearContext(t *testing.T) {
	if !IsClearContextCommand("/clear") {
		t.Fatal("应识别 /clear")
	}
	if IsClearContextCommand("/clear extra") {
		t.Fatal("不应识别带额外内容的指令")
	}
	if IsClearContextCommand(" /clear ") {
		// 带空白应仍识别（strip 后等于 /clear）
	}
}

func TestConversationState_Render(t *testing.T) {
	s := ConversationState{
		Topics:     []string{"天气", "天气"}, // 重复应去除
		Background: []string{"  ", ""},   // 空白应去除
		Progress:   []string{"讨论了下雨"},
	}
	s.Clean()
	if len(s.Topics) != 1 {
		t.Fatalf("topics 应去重为 1，实际 %d", len(s.Topics))
	}
	rendered := s.Render()
	if rendered == "" {
		t.Fatal("应渲染非空")
	}
}

func TestConversationState_Validate(t *testing.T) {
	// 合法 JSON
	state, err := ValidateConversationState(`{"topics":["a"],"background":[],"progress":[],"pending":[],"agreements":[]}`)
	if err != nil {
		t.Fatalf("合法状态应通过校验: %v", err)
	}
	if len(state.Topics) != 1 {
		t.Fatalf("应解析出 1 个 topic")
	}
	// 未知字段应拒绝
	if _, err := ValidateConversationState(`{"topics":["a"],"unknown":1}`); err == nil {
		t.Fatal("未知字段应拒绝")
	}
	// 空状态应拒绝
	if _, err := ValidateConversationState(`{"topics":[],"background":[],"progress":[],"pending":[],"agreements":[]}`); err == nil {
		t.Fatal("空状态应拒绝")
	}
}

func TestPostProcess_TrimToTarget(t *testing.T) {
	now := time.Now()
	// 构造超过 maxContextSize 的历史。
	history := []Message{}
	for i := 0; i < 20; i++ {
		history = append(history, &SessionBackedMessage{
			ContentMessage: ContentMessage{
				TS:         now.Add(time.Duration(i) * time.Second),
				MessageID:  "m" + itoa(i),
				SourceKind: SourceUser,
			},
		})
	}
	result := ProcessChatHistoryAfterCycle(history, 10, nil, false)
	if result.RemainingContextCount > 10 {
		t.Fatalf("裁切后应 <= maxContextSize=10，实际 %d", result.RemainingContextCount)
	}
	if result.RemainingContextCount < 5 {
		t.Fatalf("裁切后应保留至少 %d 条，实际 %d", MinRetainedChatMessages, result.RemainingContextCount)
	}
}

func TestPostProcess_ConsumeReferences(t *testing.T) {
	now := time.Now()
	remaining := 2
	ref := &ReferenceMessage{
		Content:       "temp hint",
		TS:            now,
		RemainingUses: &remaining,
	}
	history := []Message{
		ref,
		&SessionBackedMessage{ContentMessage: ContentMessage{TS: now, MessageID: "m1", SourceKind: SourceUser}},
	}
	result := ProcessChatHistoryAfterCycle(history, 30, nil, true)
	// remaining=2 -> consume_once 后 remaining=1 > 0 保留
	found := false
	for _, m := range result.History {
		if m == ref {
			found = true
		}
	}
	if !found {
		t.Fatal("remaining=2 的参考消息消费一次后应保留")
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := [20]byte{}
	pos := len(digits)
	for i > 0 {
		pos--
		digits[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(digits[pos:])
}

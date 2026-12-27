package maisaka

// 守嘴注入块的单元测试。
//
// 核心主张：**心里知道 ≠ 能说出口**。
// 注入块必须做到：
//   - 不可引用的内容仍然出现在上下文里（agent 知道 → 不失忆）；
//   - 但被明确标记为“不能说出来”，并告诉模型怎么回应
//     （不矢口否认、不复述、别提私聊线索）。

import (
	"strings"
	"testing"
)

// TestInjectionSeparatesQuotableAndRestricted 验证注入块分区。
func TestInjectionSeparatesQuotableAndRestricted(t *testing.T) {
	items := []MemoryRecallItem{
		{Content: "用户喜欢深色主题", Quotable: true},
		{Content: "他下周就要离职了", Quotable: false},
	}
	block := FormatMemoryInjection(items, true)
	if block == "" {
		t.Fatal("注入块不应为空")
	}
	if !strings.Contains(block, "用户喜欢深色主题") {
		t.Fatal("可引用内容应出现")
	}
	if !strings.Contains(block, "他下周就要离职了") {
		t.Fatal("不可引用内容也应出现（不失忆）")
	}
	if !strings.Contains(block, "心里知道") {
		t.Fatalf("应标明“知道但不能说”: %q", block)
	}
	// 两个分区必须分开，不能让模型误以为都能引用。
	idxQuotable := strings.Index(block, "用户喜欢深色主题")
	idxRestricted := strings.Index(block, "他下周就要离职了")
	if idxRestricted <= idxQuotable {
		t.Fatal("受限内容应排在可引用内容之后（分区明确）")
	}
}

// TestInjectionTellsModelNotToDeny 验证提示词要求模型不矢口否认。
//
// 这是“不失忆”的关键：如果模型被教成“不知道”，它会说“我不知道”，很假。
func TestInjectionTellsModelNotToDeny(t *testing.T) {
	items := []MemoryRecallItem{{Content: "他下周就要离职了", Quotable: false}}
	block := FormatMemoryInjection(items, true)
	if !strings.Contains(block, "不要说“我不知道”") {
		t.Fatalf("应明确要求模型不要矢口否认: %q", block)
	}
	if !strings.Contains(block, "私下聊过") {
		t.Fatalf("应给出替代话术: %q", block)
	}
}

// TestInjectionForbidsLeakingClues 验证禁止暗示“有人私下说过”。
func TestInjectionForbidsLeakingClues(t *testing.T) {
	items := []MemoryRecallItem{{Content: "他下周就要离职了", Quotable: false}}
	block := FormatMemoryInjection(items, true)
	if !strings.Contains(block, "泄密线索") {
		t.Fatalf("应禁止暗示私聊来源: %q", block)
	}
}

// TestInjectionOwnSecretHasSofterRule 验证“自己的私事”用更宽松的规则。
//
// 本人在场时，可以确认“我们私下聊过”——本人就在场，不算泄密。
func TestInjectionOwnSecretHasSofterRule(t *testing.T) {
	items := []MemoryRecallItem{
		{Content: "别人告诉我的秘密", Quotable: false, Own: false},
		{Content: "我自己说的事", Quotable: false, Own: true},
	}
	block := FormatMemoryInjection(items, true)
	if !strings.Contains(block, "你自己之前私下说的事") {
		t.Fatalf("应单独分区“自己的私事”: %q", block)
	}
	if !strings.Contains(block, "他本人就在场") {
		t.Fatalf("应说明本人在场不算泄密: %q", block)
	}
}

// TestInjectionPrivateChatRules 验证私聊场合的规则不同于群聊。
func TestInjectionPrivateChatRules(t *testing.T) {
	items := []MemoryRecallItem{{Content: "别的私聊里的内容", Quotable: false}}
	block := FormatMemoryInjection(items, false)
	if strings.Contains(block, "他本人就在场") {
		t.Fatalf("私聊不应出现群聊专属规则: %q", block)
	}
	if !strings.Contains(block, "不要在当前对话里复述具体内容") {
		t.Fatalf("私聊也应禁止复述其它场合的原文: %q", block)
	}
}

// TestInjectionEmpty 验证空内容返回空串。
func TestInjectionEmpty(t *testing.T) {
	if got := FormatMemoryInjection(nil, true); got != "" {
		t.Fatalf("空输入应返回空串，实际 %q", got)
	}
	if got := FormatMemoryInjection([]MemoryRecallItem{{Content: "   "}}, true); got != "" {
		t.Fatalf("空白内容应返回空串，实际 %q", got)
	}
}

// TestInjectionOnlyRestricted 验证只有受限内容时也正常输出。
func TestInjectionOnlyRestricted(t *testing.T) {
	items := []MemoryRecallItem{{Content: "只有受限内容", Quotable: false}}
	block := FormatMemoryInjection(items, true)
	if !strings.Contains(block, "只有受限内容") {
		t.Fatalf("应包含受限内容: %q", block)
	}
	if !strings.Contains(block, "心里知道") {
		t.Fatalf("应带标记: %q", block)
	}
}

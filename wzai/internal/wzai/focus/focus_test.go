package focus

import "testing"

// 测试专注模式管理与共享组身份计算。

func TestManager_EnabledForChat(t *testing.T) {
	m := NewManager(Config{Enabled: true, OnPrivate: true})
	if !m.Enabled() {
		t.Fatal("应启用")
	}
	group := true
	if !m.EnabledForChat(&group) {
		t.Fatal("群聊应启用")
	}
	private := false
	if !m.EnabledForChat(&private) {
		t.Fatal("私聊应启用（OnPrivate=true）")
	}
	m2 := NewManager(Config{Enabled: true, OnPrivate: false})
	if m2.EnabledForChat(&private) {
		t.Fatal("私聊不应启用（OnPrivate=false）")
	}
}

func TestManager_Whitelist(t *testing.T) {
	m := NewManager(Config{
		Enabled:   true,
		Whitelist: []Target{{Platform: "qq", ItemID: "group_*", RuleType: "session_id"}},
	})
	if m.EnabledForSession("other", boolPtr(true)) {
		t.Fatal("不在白名单应不启用")
	}
	if !m.EnabledForSession("group_123", boolPtr(true)) {
		t.Fatal("白名单通配匹配应启用")
	}
}

func TestManager_ScopeKey_Global(t *testing.T) {
	m := NewManager(Config{Enabled: true})
	if key := m.ScopeKey("s1", "qq", "g1", true); key != "global" {
		t.Fatalf("无 groups 配置应返回 global，实际 %s", key)
	}
}

func TestManager_ScopeKey_GroupIdentity(t *testing.T) {
	m := NewManager(Config{
		Enabled: true,
		Groups: []Group{{
			Targets: []Target{{Platform: "qq", ItemID: "g1", RuleType: "session_id"}},
		}},
	})
	key1 := m.ScopeKey("s1", "qq", "g1", true)
	if key1 == "global" || key1 == "session:s1" {
		t.Fatalf("应返回 group 身份，实际 %s", key1)
	}
	// 同一规则应稳定
	key2 := m.ScopeKey("s2", "qq", "g1", true)
	if key1 != key2 {
		t.Fatalf("同一组规则应稳定，%s vs %s", key1, key2)
	}
}

func TestManager_ScopeKey_SessionFallback(t *testing.T) {
	m := NewManager(Config{
		Enabled: true,
		Groups: []Group{{
			Targets: []Target{{Platform: "qq", ItemID: "g1", RuleType: "session_id"}},
		}},
	})
	if key := m.ScopeKey("s1", "qq", "g2", true); key != "session:s1" {
		t.Fatalf("不匹配任何组应返回 session 身份，实际 %s", key)
	}
}

func TestCheckpointFileName(t *testing.T) {
	name := CheckpointFileName("global")
	// sha256 = 32 bytes = 64 hex chars + ".json" = 69 chars
	if len(name) != 69 {
		t.Fatalf("文件名应为 64 位 hex + .json，实际 %d: %s", len(name), name)
	}
}

func TestCheckpoint_Validate(t *testing.T) {
	c := Checkpoint{Version: CheckpointVersion, ScopeID: "global"}
	if err := c.Validate("global"); err != nil {
		t.Fatalf("匹配应通过: %v", err)
	}
	if err := c.Validate("other"); err == nil {
		t.Fatal("scope 不匹配应失败")
	}
	c.Version = 999
	if err := c.Validate("global"); err == nil {
		t.Fatal("版本不匹配应失败")
	}
}

func TestContextEntry_Size(t *testing.T) {
	e := ContextEntry{
		Messages: []EntryMessage{
			{Counted: true},
			{Counted: false},
			{Counted: true},
		},
	}
	if e.Size() != 2 {
		t.Fatalf("Size 应为 2，实际 %d", e.Size())
	}
}

func boolPtr(b bool) *bool { return &b }

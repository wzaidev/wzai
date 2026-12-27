package maisaka

// 守嘴发言前守卫（第二道防线）的单元测试。
//
// 这层与“可见域过滤”是互补的：
//   - 可见域过滤管“内容能不能进上下文/能不能引用”；
//   - 发言前守卫管“这句话说出来会不会漏嘴”。
//
// 能力边界（诚实说明）：只拦原样引用（含大小写/空白归一后的包含关系）；
// 模型换一种说法讲出来拦不住——那需要语义级审核。

import (
	"strings"
	"testing"

	"github.com/maibot/maibot/internal/visibility"
)

// TestGuardBlocksPrivateQuoteInGroup 验证群里回复引用私密内容被拦截。
func TestGuardBlocksPrivateQuoteInGroup(t *testing.T) {
	registry := visibility.NewSecretRegistry()
	var blockedReason string
	guard := NewDiscretionGuard(registry, func(reason string) { blockedReason = reason })

	guard.RegisterSecret("他下周就要离职了")

	safe, blocked := guard.Check(true, "我听说他下周就要离职了，这是真的吗")
	if !blocked {
		t.Fatal("群里引用私密内容应被拦截")
	}
	if safe != BlockedNotice {
		t.Fatalf("拦截后应返回兜底话术，实际 %q", safe)
	}
	if !strings.Contains(blockedReason, "受限内容") {
		t.Fatalf("应记录拦截原因，实际 %q", blockedReason)
	}
}

// TestGuardAllowsPrivateChat 验证私聊不拦截。
func TestGuardAllowsPrivateChat(t *testing.T) {
	registry := visibility.NewSecretRegistry()
	guard := NewDiscretionGuard(registry, nil)
	guard.RegisterSecret("他下周就要离职了")

	text := "他下周就要离职了"
	safe, blocked := guard.Check(false, text)
	if blocked {
		t.Fatal("私聊不应被拦截")
	}
	if safe != text {
		t.Fatalf("私聊回复应原样放行，实际 %q", safe)
	}
}

// TestGuardAllowsUnrelatedContent 验证无关内容放行。
func TestGuardAllowsUnrelatedContent(t *testing.T) {
	registry := visibility.NewSecretRegistry()
	guard := NewDiscretionGuard(registry, nil)
	guard.RegisterSecret("他下周就要离职了")

	text := "今天群里在讨论数据库迁移方案"
	safe, blocked := guard.Check(true, text)
	if blocked {
		t.Fatal("无关内容不应被拦截")
	}
	if safe != text {
		t.Fatalf("无关内容应原样放行，实际 %q", safe)
	}
}

// TestGuardNilSafety 验证 nil 守卫安全。
func TestGuardNilSafety(t *testing.T) {
	var guard *DiscretionGuard
	text := "随便说点什么"
	safe, blocked := guard.Check(true, text)
	if blocked || safe != text {
		t.Fatal("nil 守卫应原样放行")
	}
	if guard.RegisterSecret("x") {
		t.Fatal("nil 守卫不应登记成功")
	}
	if guard.StripRestricted("x") != "x" {
		t.Fatal("nil 守卫不应改写文本")
	}
}

// TestGuardStripRestricted 验证注入文本里的私密片段被剔除。
func TestGuardStripRestricted(t *testing.T) {
	registry := visibility.NewSecretRegistry()
	guard := NewDiscretionGuard(registry, nil)
	guard.RegisterSecret("他下周就要离职了")

	text := "【内部参考】\n- 他下周就要离职了\n- 用户喜欢猫"
	out := guard.StripRestricted(text)
	if strings.Contains(out, "他下周就要离职了") {
		t.Fatalf("私密片段应被剔除: %q", out)
	}
	if !strings.Contains(out, "用户喜欢猫") {
		t.Fatalf("其它内容应保留: %q", out)
	}
}

// TestGuardIgnoresShortSecrets 验证过短内容不登记（避免误报）。
func TestGuardIgnoresShortSecrets(t *testing.T) {
	registry := visibility.NewSecretRegistry()
	guard := NewDiscretionGuard(registry, nil)
	if guard.RegisterSecret("好的") {
		t.Fatal("过短内容不应登记")
	}
	text := "好的，我知道了"
	safe, blocked := guard.Check(true, text)
	if blocked {
		t.Fatalf("过短内容不应触发拦截: %q", safe)
	}
}

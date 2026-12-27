package visibility

// 守嘴机制的单元测试（两轴模型：知道 ≠ 能说）。
//
// 核心主张：
//   - Recall：agent 心里是否知道这条内容（跨场合仍然知道 → 不失忆）；
//   - Quotable：当前场合能否直接说出来（→ 不漏嘴）；
//   - Own：这条内容是不是当前说话人自己的私事。

import (
	"context"
	"testing"
)

// TestParseScope 验证宽容解析。
func TestParseScope(t *testing.T) {
	if ParseScope("PUBLIC", ScopeSession) != ScopePublic {
		t.Fatal("PUBLIC 应解析为 public")
	}
	if ParseScope(" private ", ScopeSession) != ScopePrivate {
		t.Fatal("private 应解析为 private")
	}
	if ParseScope("", ScopePrivate) != ScopePrivate {
		t.Fatal("空值应回退到 fallback")
	}
	if ParseScope("乱写", ScopeSession) != ScopeSession {
		t.Fatal("未知值应回退到 fallback")
	}
}

// TestDefaultScopeForChat 验证私聊默认 private、群聊默认 session。
func TestDefaultScopeForChat(t *testing.T) {
	if got := DefaultScopeForChat(false); got != ScopePrivate {
		t.Fatalf("私聊默认应是 private，得到 %s", got)
	}
	if got := DefaultScopeForChat(true); got != ScopeSession {
		t.Fatalf("群聊默认应是 session，得到 %s", got)
	}
}

// TestRecallKeepsPrivateInGroup 验证核心需求：群里仍然“知道”私聊内容。
//
// 这条是“不失忆”的根据：硬过滤会让 agent 说“我不知道”，很假。
func TestRecallKeepsPrivateInGroup(t *testing.T) {
	groupAud := Audience{IsGroup: true, SessionID: "group1"}

	if !Recall(ScopePrivate, "dm1", groupAud) {
		t.Fatal("群里也应知道私聊内容存在（不失忆）")
	}
	if !Recall(ScopeSession, "group2", groupAud) {
		t.Fatal("群里也应知道其它群会话的存在")
	}
	if !Recall(ScopePublic, "", groupAud) {
		t.Fatal("公开内容总是可知道")
	}
	if Recall(ScopePrivate, "", groupAud) {
		t.Fatal("没有归属的脏数据不应被知道")
	}
}

// TestQuotableBlocksPrivateInGroup 验证核心需求：群里不能说私聊内容。
func TestQuotableBlocksPrivateInGroup(t *testing.T) {
	groupAud := Audience{IsGroup: true, SessionID: "group1"}
	privateAud := Audience{IsGroup: false, SessionID: "dm1"}

	if Quotable(ScopePrivate, "dm1", groupAud) {
		t.Fatal("私聊内容在群聊里不能引用")
	}
	if !Quotable(ScopePrivate, "dm1", privateAud) {
		t.Fatal("私聊内容在原私聊里可引用")
	}
	if Quotable(ScopePrivate, "dm2", privateAud) {
		t.Fatal("别人的私聊内容在另一个私聊里不可引用")
	}
}

// TestQuotableSessionScope 验证 session 可见域。
func TestQuotableSessionScope(t *testing.T) {
	groupAud := Audience{IsGroup: true, SessionID: "group1"}
	otherGroup := Audience{IsGroup: true, SessionID: "group2"}

	if !Quotable(ScopeSession, "group1", groupAud) {
		t.Fatal("本群 session 内容应可引用")
	}
	if Quotable(ScopeSession, "group2", groupAud) {
		t.Fatal("别的群 session 内容不可引用")
	}
	if !Quotable(ScopeSession, "group2", otherGroup) {
		t.Fatal("另一个群应能引用自己的 session 内容")
	}
	if !Quotable(ScopePublic, "any", groupAud) {
		t.Fatal("public 内容处处可引用")
	}
}

// TestQuotableEmptySessionNever 验证无归属内容不可引用。
func TestQuotableEmptySessionNever(t *testing.T) {
	aud := Audience{IsGroup: true, SessionID: "g1"}
	if Quotable(ScopeSession, "", aud) {
		t.Fatal("空 session_id 的 session 内容不应放行")
	}
	if Quotable(ScopePrivate, "", aud) {
		t.Fatal("空 session_id 的 private 内容不应放行")
	}
}

// TestAccessOfTwoAxes 验证访问状态的两个维度。
func TestAccessOfTwoAxes(t *testing.T) {
	groupAud := Audience{IsGroup: true, SessionID: "g1"}

	acc := AccessOf(ScopePrivate, "dm1", groupAud)
	if !acc.Recall {
		t.Fatal("应可知道")
	}
	if acc.Quotable {
		t.Fatal("不应可引用")
	}

	acc = AccessOf(ScopePublic, "", groupAud)
	if !acc.Recall || !acc.Quotable {
		t.Fatal("公开内容应既可知道又可引用")
	}
}

// TestAccessOwnDistinguishesWhoseSecret 验证归属判定。
func TestAccessOwnDistinguishesWhoseSecret(t *testing.T) {
	alice := Audience{IsGroup: true, SessionID: "g1", UserID: "u-alice"}
	bob := Audience{IsGroup: true, SessionID: "g1", UserID: "u-bob"}

	acc := AccessOfOwned(ScopePrivate, "dm-alice", "u-alice", alice)
	if !acc.Own {
		t.Fatal("归属人应识别为本人")
	}
	if acc.Quotable {
		t.Fatal("本人在场也不等于可以复述内容")
	}

	acc = AccessOfOwned(ScopePrivate, "dm-alice", "u-alice", bob)
	if acc.Own {
		t.Fatal("别人的私事不应被认作自己的")
	}
	if !acc.Recall {
		t.Fatal("仍应知道这件事存在")
	}
}

// TestPartitionSplitsQuotableAndRestricted 验证分区。
func TestPartitionSplitsQuotableAndRestricted(t *testing.T) {
	aud := Audience{IsGroup: true, SessionID: "g1"}
	items := []Entry{
		{Scope: ScopePublic, SessionID: "", Content: "公开"},
		{Scope: ScopeSession, SessionID: "g1", Content: "本群"},
		{Scope: ScopeSession, SessionID: "g2", Content: "他群"},
		{Scope: ScopePrivate, SessionID: "dm", Content: "私密"},
	}
	quotable, restricted := Partition(items, aud)
	if len(quotable) != 2 {
		t.Fatalf("可引用应为 2 条，实际 %d", len(quotable))
	}
	if len(restricted) != 2 {
		t.Fatalf("受限应为 2 条，实际 %d", len(restricted))
	}
}

// TestVisibleKeepsStrictSemantics 验证旧 API 仍是严格语义。
func TestVisibleKeepsStrictSemantics(t *testing.T) {
	groupAud := Audience{IsGroup: true, SessionID: "g1"}
	if Visible(ScopePrivate, "dm1", groupAud) {
		t.Fatal("Visible 应等价于 Quotable")
	}
}

// TestFilter 验证批量过滤（严格语义）。
func TestFilter(t *testing.T) {
	type item struct {
		scope     Scope
		sessionID string
	}
	items := []item{
		{ScopePublic, "x"},
		{ScopeSession, "g1"},
		{ScopePrivate, "dm1"},
	}
	out := Filter(items, Audience{IsGroup: true, SessionID: "g1"}, func(i item) (Scope, string) {
		return i.scope, i.sessionID
	})
	// public 与本群(g1)的 session 可引用；private 不可。
	if len(out) != 2 {
		t.Fatalf("严格过滤应保留 2 条（public + 本群 session），实际 %d", len(out))
	}
	for _, o := range out {
		if o.scope == ScopePrivate {
			t.Fatal("private 不应被保留")
		}
	}
}

// TestStricter 验证合并时取更保守的可见域。
func TestStricter(t *testing.T) {
	if got := Stricter(ScopePrivate, ScopePublic); got != ScopePrivate {
		t.Fatalf("应取更保守的 private，得到 %s", got)
	}
	if got := Stricter(ScopePublic, ScopeSession); got != ScopeSession {
		t.Fatalf("应取更保守的 session，得到 %s", got)
	}
}

// TestMaxScope 验证取更公开的可见域。
func TestMaxScope(t *testing.T) {
	if got := MaxScope(ScopePrivate, ScopePublic); got != ScopePublic {
		t.Fatalf("应取 public，得到 %s", got)
	}
	if got := MaxScope(ScopeSession, ScopePrivate); got != ScopeSession {
		t.Fatalf("应取 session，得到 %s", got)
	}
}

// TestAudienceContext 验证场合可通过 context 传递。
func TestAudienceContext(t *testing.T) {
	aud := Audience{IsGroup: true, SessionID: "g1", UserID: "u1"}
	ctx := WithAudience(context.Background(), aud)
	got, ok := AudienceFrom(ctx)
	if !ok {
		t.Fatal("应能从 context 取到场合")
	}
	if got != aud {
		t.Fatalf("场合不一致: %#v", got)
	}
	if _, ok := AudienceFrom(context.Background()); ok {
		t.Fatal("没有场合时不应返回 ok")
	}
	if fallback := AudienceOr(context.Background(), aud); fallback != aud {
		t.Fatal("无场合时应返回 fallback")
	}
}

// TestSecretRegistryRegisterAndDetect 验证敏感片段登记与检测。
func TestSecretRegistryRegisterAndDetect(t *testing.T) {
	r := NewSecretRegistry()
	if !r.Register("他在裁员名单上") {
		t.Fatal("正常长度的私密内容应被登记")
	}
	if r.Register("他在裁员名单上") {
		t.Fatal("重复内容不应再次登记")
	}
	if r.Len() != 1 {
		t.Fatalf("登记表长度应为 1，实际 %d", r.Len())
	}
	if _, hit := r.Detect("我听说他在裁员名单上"); !hit {
		t.Fatal("应检测到包含私密片段")
	}
	if _, hit := r.Detect("今天天气不错"); hit {
		t.Fatal("无关文本不应命中")
	}
}

// TestSecretRegistryIgnoresShortText 验证过短内容不登记（避免误报）。
func TestSecretRegistryIgnoresShortText(t *testing.T) {
	r := NewSecretRegistry()
	if r.Register("好的") {
		t.Fatal("过短内容不应登记")
	}
	if r.Len() != 0 {
		t.Fatalf("登记表应为空，实际 %d", r.Len())
	}
}

// TestSecretRegistryNormalizesWhitespaceAndCase 验证空白/大小写归一。
func TestSecretRegistryNormalizesWhitespaceAndCase(t *testing.T) {
	r := NewSecretRegistry()
	r.Register("Secret   Plan")
	if _, hit := r.Detect("secret plan"); !hit {
		t.Fatal("大小写与空白差异也应命中")
	}
}

// TestSecretRegistryBounded 验证登记表有界。
func TestSecretRegistryBounded(t *testing.T) {
	r := NewSecretRegistry()
	for i := 0; i < maxSecretCount+50; i++ {
		r.Register("私密内容编号 " + itoa(i) + " abcdefgh")
	}
	if r.Len() > maxSecretCount {
		t.Fatalf("登记表应不超过 %d，实际 %d", maxSecretCount, r.Len())
	}
}

// TestNilSafety 验证 nil 接收者安全。
func TestNilSafety(t *testing.T) {
	var r *SecretRegistry
	if r.Register("x") {
		t.Fatal("nil 登记表不应登记成功")
	}
	if _, hit := r.Detect("x"); hit {
		t.Fatal("nil 登记表不应命中")
	}
	if r.Len() != 0 {
		t.Fatal("nil 登记表长度应为 0")
	}
}

// itoa 是测试用的整数转字符串。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}

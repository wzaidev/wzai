// 适配器策略与头像缓存提供者的单元测试。
package platformio

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestAdapterPolicyEvaluate 验证默认动作、聊天覆盖、平台通配与私聊暂停语义。
func TestAdapterPolicyEvaluate(t *testing.T) {
	policy := NewAdapterPolicy()
	key := MustRouteKey("qq", "bot-1", "")

	// 默认动作：群聊/私聊都放行。
	decision := policy.Evaluate(key, "group", "chat-1")
	require.Equal(t, PolicyPass, decision.Action)
	require.Equal(t, "default:group", decision.Source)

	decision = policy.Evaluate(key, "private", "chat-1")
	require.Equal(t, PolicyPass, decision.Action)
	require.Equal(t, "default:private", decision.Source)

	// 未知聊天类型归一化为 group。
	require.Equal(t, "default:group", policy.Evaluate(key, "channel", "chat-1").Source)

	// 修改默认动作。
	policy.SetDefaultAction("private", PolicyMonitor)
	decision = policy.Evaluate(key, "private", "chat-1")
	require.Equal(t, PolicyMonitor, decision.Action)
	require.True(t, policy.IsTargetAllowed(key, "private", "chat-1"))
	require.False(t, policy.ShouldReply(key, "private", "chat-1"))

	// 聊天级覆盖优先于默认动作（平台名大小写不敏感）。
	policy.SetChatOverride("QQ", "chat-1", PolicyDrop, false)
	decision = policy.Evaluate(key, "group", "chat-1")
	require.Equal(t, PolicyDrop, decision.Action)
	require.Equal(t, "chat:qq:chat-1", decision.Source)
	require.False(t, policy.IsTargetAllowed(key, "group", "chat-1"))
	require.False(t, policy.ShouldReply(key, "group", "chat-1"))

	// 平台通配覆盖命中其它平台的目标。
	policy.SetChatOverride("*", "chat-2", PolicyMonitor, false)
	decision = policy.Evaluate(MustRouteKey("wx", "", ""), "group", "chat-2")
	require.Equal(t, PolicyMonitor, decision.Action)
	require.Equal(t, "chat:*:chat-2", decision.Source)

	// 私聊暂停只影响回复，不影响接收。
	policy.SetChatOverride("qq", "chat-3", PolicyPass, true)
	require.True(t, policy.IsTargetAllowed(key, "private", "chat-3"))
	require.False(t, policy.ShouldReply(key, "private", "chat-3"))
	require.True(t, policy.ShouldReply(key, "group", "chat-3"))

	// 移除覆盖后回到默认动作。
	policy.RemoveChatOverrides("qq", "chat-1")
	require.Equal(t, PolicyPass, policy.Evaluate(key, "group", "chat-1").Action)
	require.Equal(t, map[string]PolicyAction{
		"group":   PolicyPass,
		"private": PolicyMonitor,
	}, policy.DefaultActions())
}

// TestAdapterPolicySaveLoadRoundTrip 验证策略 JSON 持久化与恢复。
func TestAdapterPolicySaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "adapter_policy.json")

	policy := NewAdapterPolicy()
	policy.SetDefaultAction("private", PolicyMonitor)
	policy.SetChatOverride("QQ", "chat-1", PolicyDrop, true)
	require.NoError(t, policy.SaveToFile(path))

	restored := NewAdapterPolicy()
	require.NoError(t, restored.LoadFromFile(path))
	key := MustRouteKey("qq", "", "")
	decision := restored.Evaluate(key, "group", "chat-1")
	require.Equal(t, PolicyDrop, decision.Action)
	require.True(t, decision.Paused)
	require.Equal(t, PolicyMonitor, restored.Evaluate(key, "private", "other").Action)

	// 文件缺失时按空策略处理，不报错。
	require.NoError(t, NewAdapterPolicy().LoadFromFile(filepath.Join(dir, "missing.json")))

	// 非法 JSON 报错。
	badPath := filepath.Join(dir, "bad.json")
	require.NoError(t, os.WriteFile(badPath, []byte("{not-json"), 0o644))
	require.Error(t, NewAdapterPolicy().LoadFromFile(badPath))
}

// TestAvatarProviderCacheAndStaleFallback 验证头像抓取、缓存命中与过期回退。
func TestAvatarProviderCacheAndStaleFallback(t *testing.T) {
	var hits int32
	image := []byte("fake-png-bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write(image)
	}))
	defer server.Close()

	provider := NewAvatarProvider()
	ctx := context.Background()

	// 首次未命中缓存：发起抓取。
	data, err := provider.Get(ctx, "QQ", "bot-1", server.URL)
	require.NoError(t, err)
	require.Equal(t, image, data)
	require.EqualValues(t, 1, atomic.LoadInt32(&hits))

	// 第二次命中缓存（平台大小写不同也映射到同一缓存键）。
	data, err = provider.Get(ctx, "qq", "bot-1", server.URL)
	require.NoError(t, err)
	require.Equal(t, image, data)
	require.EqualValues(t, 1, atomic.LoadInt32(&hits))

	// 强制缓存过期：抓取失败时回退到旧缓存数据。
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()
	provider.ttl = -time.Second // 让已有缓存视为过期
	data, err = provider.Get(ctx, "qq", "bot-1", failing.URL)
	require.NoError(t, err)
	require.Equal(t, image, data)
	require.EqualValues(t, 2, atomic.LoadInt32(&hits))

	// 无缓存且抓取失败时报错。
	provider.Invalidate("qq", "bot-1")
	_, err = provider.Get(ctx, "qq", "bot-1", failing.URL)
	require.Error(t, err)

	// 未提供 URL 时报错。
	_, err = provider.Get(ctx, "qq", "bot-1", "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "未提供头像 URL")
}

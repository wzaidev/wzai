package tools

// 本文件钉住「可达性探针真的挡住了工具」这条接线。
//
// 背景：没有探针时，缺凭据 / 缺二进制的工具会**带着 schema 出现在 prompt 里**，
// 模型一调就 400 —— 白烧一轮 ✗（对应 Hermes 的 check_fn ✓）。
//
// 这里钉住：探针判定不可用的工具**不进**模型清单 ✓；可用的照常在 ✓；
// 没配探针时**行为不变** ✓（全部工具照常暴露 ✓ —— 这是回归红线 ✓）。

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
)

// stubProbe 是可控的可用性探针桩。
type stubProbe struct {
	// unavailable 是判定为不可用的工具名集合。
	unavailable map[string]bool
	// calls 记录被问过的工具名。
	calls []string
	// scopes 记录探针调用绑定到的可用性作用域。
	scopes []string
	mu     sync.Mutex
}

func (s *stubProbe) Available(ctx context.Context, name string) bool {
	s.mu.Lock()
	s.calls = append(s.calls, name)
	s.scopes = append(s.scopes, contracts.AvailabilityScopeFromContext(ctx))
	s.mu.Unlock()
	return !s.unavailable[name]
}

func (s *stubProbe) recordedScopes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.scopes...)
}

// TestProbeHidesUnavailableToolsFromTheSurface 验证：
// 探针判定不可用的工具**不进**清单，可用的照常在。
func TestProbeHidesUnavailableToolsFromTheSurface(t *testing.T) {
	entries := []Entry{
		{Name: "alpha", Visibility: VisibilityVisible},
		{Name: "beta", Visibility: VisibilityVisible},
	}
	probe := &stubProbe{unavailable: map[string]bool{"beta": true}}
	ctx := AvailabilityContext{Probe: probe}

	got := FilterEntries(entries, CatalogConfig{}, nil, nil, &ctx)
	require.Len(t, got, 1, "不可用的工具应当被挡在清单外")
	assert.Equal(t, "alpha", got[0].Name)
	assert.Contains(t, probe.calls, "beta", "被挡的工具也应当真的问过探针")
}

// TestProbeAbsentKeepsAllTools 验证：
// **没配探针**时行为不变（全部工具照常暴露）—— 这是回归红线。
func TestProbeAbsentKeepsAllTools(t *testing.T) {
	entries := []Entry{
		{Name: "alpha", Visibility: VisibilityVisible},
		{Name: "beta", Visibility: VisibilityVisible},
	}
	got := FilterEntries(entries, CatalogConfig{}, nil, nil, &AvailabilityContext{})
	assert.Len(t, got, 2, "没有探针时不应有任何工具被挡下")
}

// TestProbeUsesSessionAsAvailabilityScope 验证 check_fn 缓存的作用域随会话传入，
// 同进程另一个会话不能复用本会话的探针结论。
func TestProbeUsesSessionAsAvailabilityScope(t *testing.T) {
	entries := []Entry{{Name: "backend_tool", Visibility: VisibilityVisible}}
	probe := &stubProbe{}
	ctx := AvailabilityContext{
		SessionID: "session-a",
		Probe:     probe,
	}
	require.Len(t, FilterEntries(entries, CatalogConfig{}, nil, nil, &ctx), 1)
	assert.Equal(t, []string{"session-a"}, probe.recordedScopes(),
		"探针必须绑定会话作用域，缓存才不会跨会话污染")
}

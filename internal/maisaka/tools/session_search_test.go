package tools

// 本文件覆盖 session_search 工具的目录门控与参数处理。
//
// 契约：
//   - 未启用时工具不出现在模型可见的工具列表里；
//   - 启用后出现在 action 阶段可见工具中；
//   - 缺少 query 时返回失败而不是空成功。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/visibility"
)

// fakeSessionSearch 是 SessionSearchAccess 的测试实现。
type fakeSessionSearch struct {
	hits         []SessionSearchHit
	lastQuery    string
	lastLimit    int
	lastDays     int
	lastExcl     string
	lastAudience visibility.Audience
}

func (f *fakeSessionSearch) SearchSessions(_ context.Context, query string, limit, days int, exclude string, aud visibility.Audience) ([]SessionSearchHit, error) {
	f.lastQuery = query
	f.lastLimit = limit
	f.lastDays = days
	f.lastExcl = exclude
	f.lastAudience = aud
	return f.hits, nil
}

// TestSessionSearchGated 验证目录门控。
func TestSessionSearchGated(t *testing.T) {
	off := CatalogConfig{}
	names := map[string]bool{}
	for _, e := range AllEntries(off) {
		names[e.Name] = true
	}
	if !names["session_search"] {
		t.Fatal("session_search 应在目录中注册")
	}
	if IsEnabledByConfig("session_search", off) {
		t.Fatal("未启用时不应暴露 session_search")
	}

	on := CatalogConfig{SessionSearchEnabled: true}
	if !IsEnabledByConfig("session_search", on) {
		t.Fatal("启用后应暴露 session_search")
	}
	found := false
	for _, spec := range AllSpecs(on, nil) {
		if spec.Name == "session_search" {
			found = true
		}
	}
	if !found {
		t.Fatal("session_search 应出现在模型可见工具里")
	}
}

// TestSessionSearchHandler 验证参数传递与结果渲染。
func TestSessionSearchHandler(t *testing.T) {
	search := &fakeSessionSearch{hits: []SessionSearchHit{{
		SessionID: "s1", Platform: "onebot", UserName: "小明", GroupName: "部署群",
		Text: "数据库迁移到 PostgreSQL 16", Timestamp: time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC),
	}}}
	ctx := &RuntimeContext{SessionID: "current", SessionSearch: search}

	res := HandleSessionSearch(ctx, Invocation{
		ToolName:  "session_search",
		Arguments: map[string]any{"query": "数据库迁移", "limit": float64(5), "days": float64(7)},
	})
	if !res.Success {
		t.Fatalf("应成功: %s", res.ErrorMessage)
	}
	if search.lastQuery != "数据库迁移" || search.lastLimit != 5 || search.lastDays != 7 {
		t.Fatalf("参数未正确传递: %#v", search)
	}
	if search.lastExcl != "current" {
		t.Fatalf("默认应排除当前会话，实际 %q", search.lastExcl)
	}
	if !strings.Contains(res.Content, "PostgreSQL") {
		t.Fatalf("结果未包含命中原文: %q", res.Content)
	}
}

// TestSessionSearchIncludeCurrent 验证 include_current 取消排除。
func TestSessionSearchIncludeCurrent(t *testing.T) {
	search := &fakeSessionSearch{}
	ctx := &RuntimeContext{SessionID: "current", SessionSearch: search}
	res := HandleSessionSearch(ctx, Invocation{
		ToolName:  "session_search",
		Arguments: map[string]any{"query": "x", "include_current": true},
	})
	if !res.Success {
		t.Fatalf("应成功: %s", res.ErrorMessage)
	}
	if search.lastExcl != "" {
		t.Fatalf("include_current=true 时不应排除，实际 %q", search.lastExcl)
	}
}

// TestSessionSearchEmptyQuery 验证空查询失败。
func TestSessionSearchEmptyQuery(t *testing.T) {
	ctx := &RuntimeContext{SessionSearch: &fakeSessionSearch{}}
	res := HandleSessionSearch(ctx, Invocation{Arguments: map[string]any{"query": "  "}})
	if res.Success {
		t.Fatal("空 query 应失败")
	}
}

// TestSessionSearchNotInjected 验证未注入能力时安全失败。
func TestSessionSearchNotInjected(t *testing.T) {
	res := HandleSessionSearch(&RuntimeContext{}, Invocation{Arguments: map[string]any{"query": "x"}})
	if res.Success {
		t.Fatal("未注入时应失败")
	}
}

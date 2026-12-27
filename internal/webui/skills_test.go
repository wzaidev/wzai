package webui

// 技能路由测试：未注入服务时 503；注入后 CRUD / toggle / 检索全流程。

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/skills"
)

// newSkillHarness 在测试目录创建带技能服务的 WebUI 环境。
func newSkillHarness(t *testing.T) *testHarness {
	t.Helper()
	h := newHarness(t)
	root := filepath.Join(t.TempDir(), "skills")
	h.api.deps.Skills = skills.New(root, filepath.Join(t.TempDir(), "skills_state.json"))
	// 重新构造路由以带上技能依赖。
	h.router = routerFromAPI(h.api, testStaticFS{})
	return h
}

func TestSkillsRoutesUnavailable503(t *testing.T) {
	h := newHarness(t) // 未注入 Skills
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/skills", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/skills", map[string]any{"name": "x", "description": "y"}))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills/abc", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doReq(h.router, h.authReq(http.MethodPatch, "/api/skills/abc", map[string]any{"body": "b"}))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doReq(h.router, h.authReq(http.MethodDelete, "/api/skills/abc", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/skills/abc/toggle", map[string]any{"enabled": false}))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestSkillsRoutesCRUD(t *testing.T) {
	h := newSkillHarness(t)

	// 空列表。
	w := doReq(h.router, h.authReq(http.MethodGet, "/api/skills", nil))
	require.Equal(t, http.StatusOK, w.Code)
	body := decodeJSON(t, w)
	require.Equal(t, float64(0), body["total"])

	// 创建。
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/skills", map[string]any{
		"name":        "deploy-docs",
		"description": "部署文档站。",
		"body":        "# 步骤",
		"category":    "devops",
	}))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, true, decodeJSON(t, w)["success"])

	// 缺字段。
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/skills", map[string]any{"name": "x"}))
	require.Equal(t, http.StatusBadRequest, w.Code)

	// 列表出现新技能。
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills", nil))
	body = decodeJSON(t, w)
	require.Equal(t, float64(1), body["total"])
	entry := body["data"].([]any)[0].(map[string]any)
	require.Equal(t, "deploy-docs", entry["name"])
	require.Equal(t, "devops", entry["category"])
	require.Equal(t, true, entry["usable"])

	// 分类过滤。
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills?category=devops", nil))
	require.Equal(t, float64(1), decodeJSON(t, w)["total"])
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills?category=other", nil))
	require.Equal(t, float64(0), decodeJSON(t, w)["total"])

	// 检索。
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills?q=deploy", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.NotEmpty(t, decodeJSON(t, w)["hits"])

	// 详情（含正文）。
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills/deploy-docs", nil))
	require.Equal(t, http.StatusOK, w.Code)
	detail := decodeJSON(t, w)["data"].(map[string]any)
	require.Equal(t, "# 步骤", detail["body"])

	// 不存在的技能。
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills/nope", nil))
	require.Equal(t, http.StatusNotFound, w.Code)

	// 更新。
	w = doReq(h.router, h.authReq(http.MethodPatch, "/api/skills/deploy-docs", map[string]any{
		"body": "# 新步骤",
	}))
	require.Equal(t, http.StatusOK, w.Code)
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills/deploy-docs", nil))
	require.Equal(t, "# 新步骤", decodeJSON(t, w)["data"].(map[string]any)["body"])

	// 空更新。
	w = doReq(h.router, h.authReq(http.MethodPatch, "/api/skills/deploy-docs", map[string]any{}))
	require.Equal(t, http.StatusBadRequest, w.Code)

	// 禁用。
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/skills/deploy-docs/toggle", map[string]any{"enabled": false}))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, false, decodeJSON(t, w)["enabled"])
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills", nil))
	entry = decodeJSON(t, w)["data"].([]any)[0].(map[string]any)
	require.Equal(t, false, entry["usable"])

	// 非法 toggle 请求体。
	w = doReq(h.router, h.authReq(http.MethodPost, "/api/skills/deploy-docs/toggle", map[string]any{}))
	require.Equal(t, http.StatusBadRequest, w.Code)

	// 删除。
	w = doReq(h.router, h.authReq(http.MethodDelete, "/api/skills/deploy-docs", nil))
	require.Equal(t, http.StatusOK, w.Code)
	w = doReq(h.router, h.authReq(http.MethodGet, "/api/skills", nil))
	require.Equal(t, float64(0), decodeJSON(t, w)["total"])
}

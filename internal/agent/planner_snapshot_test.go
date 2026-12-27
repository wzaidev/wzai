package agent

// 本文件覆盖 ACPPlannerSnapshot 的深拷贝/复用语义：
//   - NewACPPlannerSnapshot / DetachedSnapshot 与原输入及外部修改完全隔离；
//   - WithExtraItems 不修改原快照；
//   - GenerateWith 复用原配置/前缀/历史 ID，追加额外条目并按传入 generator 调用。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

func TestACPPlannerSnapshotDetachedAndGenerateWith(t *testing.T) {
	cfg := config.DefaultAgentConfig()
	cfg.PlannerEnabled = true
	cfg.PlannerSessions = []string{"sess-1"}
	cfg.ACPArgs = []string{"--flag"}
	cfg.ACPEnv = map[string]string{"K": "V"}
	cfg.AllowUsers = []string{"qq:u1"}
	items := []PlannerItem{
		{ItemID: "hist-1", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("历史")}, Meta: map[string]any{"k": "v"}},
	}
	historyIDs := []string{"hist-1"}
	snapshot := NewACPPlannerSnapshot(cfg, items, historyIDs)
	require.NotNil(t, snapshot)

	// 外部修改原配置/条目/ID 不应污染快照。
	cfg.PlannerSessions[0] = "changed"
	cfg.ACPArgs[0] = "--changed"
	cfg.ACPEnv["K"] = "changed"
	cfg.AllowUsers[0] = "qq:u2"
	items[0].Parts[0].Text = "changed"
	items[0].Meta["k"] = "changed"
	historyIDs[0] = "changed"
	assert.Equal(t, []string{"sess-1"}, snapshot.Config.PlannerSessions)
	assert.Equal(t, []string{"--flag"}, snapshot.Config.ACPArgs)
	assert.Equal(t, map[string]string{"K": "V"}, snapshot.Config.ACPEnv)
	assert.Equal(t, []string{"qq:u1"}, snapshot.Config.AllowUsers)
	assert.Equal(t, "历史", snapshot.ContextItems[0].Parts[0].Text)
	assert.Equal(t, "v", snapshot.ContextItems[0].Meta["k"])
	assert.Equal(t, []string{"hist-1"}, snapshot.HistoryItemIDs)

	// DetachedSnapshot 彼此独立。
	detached := snapshot.DetachedSnapshot()
	detached.Config.PlannerSessions[0] = "other"
	detached.ContextItems[0].Parts[0].Text = "detached"
	detached.HistoryItemIDs[0] = "other"
	assert.Equal(t, []string{"sess-1"}, snapshot.Config.PlannerSessions)
	assert.Equal(t, "历史", snapshot.ContextItems[0].Parts[0].Text)
	assert.Equal(t, []string{"hist-1"}, snapshot.HistoryItemIDs)
	assert.Nil(t, (*ACPPlannerSnapshot)(nil).DetachedSnapshot())

	// WithExtraItems 返回追加后的副本，原快照不变。
	extra := []PlannerItem{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("压缩指令")}}}
	reused := snapshot.WithExtraItems(extra)
	require.Len(t, reused.ContextItems, 2)
	assert.Equal(t, "压缩指令", reused.ContextItems[1].Parts[0].Text)
	assert.Len(t, snapshot.ContextItems, 1)
	// 修改额外条目来源也不影响已生成副本。
	extra[0].Parts[0].Text = "changed"
	assert.Equal(t, "压缩指令", reused.ContextItems[1].Parts[0].Text)

	// GenerateWith 使用 detached 副本调用 generator，保持配置/历史 ID 并追加指令。
	var gotCfg config.AgentConfig
	var gotSession string
	var gotItems []PlannerItem
	var gotTools []llm.ToolOption
	var gotHistory []string
	generator := func(
		_ context.Context, gcfg config.AgentConfig, sessionID string,
		gitems []PlannerItem, gtools []llm.ToolOption, ghost []string,
	) (*llm.ChatResponse, error) {
		gotCfg = gcfg
		gotSession = sessionID
		gotItems = gitems
		gotTools = gtools
		gotHistory = ghost
		return &llm.ChatResponse{Content: "ok"}, nil
	}
	tools := []llm.ToolOption{{Name: "reply", Description: "回复"}}
	resp, err := snapshot.GenerateWith(context.Background(), "sess-1",
		[]PlannerItem{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("补充")}}}, tools, generator)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "ok", resp.Content)
	assert.Equal(t, "sess-1", gotSession)
	assert.Equal(t, snapshot.Config.PlannerSessions, gotCfg.PlannerSessions)
	require.Len(t, gotItems, 2)
	assert.Equal(t, "历史", gotItems[0].Parts[0].Text)
	assert.Equal(t, "补充", gotItems[1].Parts[0].Text)
	assert.Equal(t, []string{"hist-1"}, gotHistory)
	require.Len(t, gotTools, 1)
	assert.Equal(t, "reply", gotTools[0].Name)

	// nil 快照调用失败。
	_, err = (*ACPPlannerSnapshot)(nil).GenerateWith(context.Background(), "sess-1", nil, nil, generator)
	require.Error(t, err)
}

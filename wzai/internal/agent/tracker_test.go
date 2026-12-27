package agent

// 本文件对应 Python 版 src/agent/tracker.py 的移植回归测试：
//   1. 计划/摘要/usage/模式/配置选项等纯函数规范化；
//   2. AgentTaskTracker 任务生命周期、工具/思考/用量状态、Plan、会话控件、
//      待审批权限、LRU 最近任务与按聊天隔离的快照。

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTrackerNormalizationHelpers 验证 tracker 中所有规范化/解析辅助函数。
func TestTrackerNormalizationHelpers(t *testing.T) {
	t.Run("摘要", func(t *testing.T) {
		assert.Equal(t, "你好 世界", SummarizeRequestText("  [传话 im]\n  你好   世界  "))
		assert.Equal(t, "普通请求", SummarizeRequestText("普通请求"))
		long := SummarizeRequestText(strings.Repeat("长", 200))
		assert.Equal(t, 120, utf8Len(long), "超过 120 字应截断到 120 字（含省略号）")
		assert.True(t, strings.HasSuffix(long, "…"))

		rec := map[string]any{
			"items": []any{
				map[string]any{"parts": []any{
					map[string]any{"type": "text", "text": "[传话 webui]\n帮我查一下"},
					map[string]any{"type": "image"},
				}},
				"not-a-map",
				map[string]any{"parts": []any{
					map[string]any{"type": "text", "text": "第二个任务"},
					map[string]any{"type": "text", "text": "   "},
				}},
			},
		}
		assert.Equal(t, "帮我查一下 第二个任务", ExtractRecordSummary(rec))
		assert.Equal(t, "", ExtractRecordSummary(nil))
	})

	t.Run("Plan规范化与Markdown解析", func(t *testing.T) {
		entries := NormalizePlanEntries([]any{
			map[string]any{"content": "  步骤一  ", "status": "in_progress", "priority": " high "},
			map[string]any{"content": "步骤二", "status": "weird"},
			map[string]any{"content": "   ", "status": "completed"},
			"bad",
			map[string]any{"content": "步骤三", "status": "completed", "priority": " "},
		})
		require.Len(t, entries, 3)
		assert.Equal(t, "步骤一", entries[0]["content"])
		assert.Equal(t, "in_progress", entries[0]["status"])
		assert.Equal(t, "high", entries[0]["priority"])
		assert.Equal(t, "pending", entries[1]["status"])
		_, hasPriority := entries[1]["priority"]
		assert.False(t, hasPriority, "空 priority 不应写入")
		assert.Equal(t, "completed", entries[2]["status"])

		md := strings.Join([]string{
			"# 标题",
			"",
			"- [x] 已完成",
			"* [~] 进行中A",
			"1. [/] 进行中B",
			"2) [-] 进行中C",
			"+ [ ] 待办",
			"- 普通条目",
			"  not a bullet",
		}, "\n")
		parsed := ParsePlanMarkdown(md)
		require.Len(t, parsed, 6)
		assert.Equal(t, "completed", parsed[0]["status"])
		assert.Equal(t, "in_progress", parsed[1]["status"])
		assert.Equal(t, "in_progress", parsed[2]["status"])
		assert.Equal(t, "in_progress", parsed[3]["status"])
		assert.Equal(t, "pending", parsed[4]["status"])
		assert.Equal(t, "普通条目", parsed[5]["content"])
		assert.Equal(t, "pending", parsed[5]["status"])
		for _, e := range parsed {
			assert.Equal(t, "medium", e["priority"])
		}

		// 没有任何列表项 ⇒ 取第一行非空内容作为 in_progress 步骤（最多 240 字）。
		// 注：与 Python 版一致，回退分支不跳过 # 标题行。
		fallback := ParsePlanMarkdown(strings.Repeat("长", 300) + "\n第二行")
		require.Len(t, fallback, 1)
		assert.Equal(t, "in_progress", fallback[0]["status"])
		assert.Equal(t, 240, utf8Len(fallback[0]["content"].(string)))
		fallback = ParsePlanMarkdown("   \n# only heading\n")
		require.Len(t, fallback, 1)
		assert.Equal(t, "# only heading", fallback[0]["content"])
		assert.Equal(t, "in_progress", fallback[0]["status"])
		assert.Empty(t, ParsePlanMarkdown("   \n"))
	})

	t.Run("usage规范化", func(t *testing.T) {
		// 嵌套 usage + 蛇形/驼峰字段 + 累计 token 自动求和。
		u := NormalizeUsagePayload(map[string]any{
			"usage": map[string]any{
				"inputTokens": 10, "output_tokens": 4.0,
				"cachedReadTokens": 3, "thoughtTokens": 2,
				"used": 50, "size": 200,
			},
		})
		require.NotNil(t, u)
		assert.Equal(t, 10, u["input_tokens"])
		assert.Equal(t, 4, u["output_tokens"])
		assert.Equal(t, 14, u["total_tokens"], "缺 total_tokens 时由 input+output 求和")
		assert.Equal(t, 3, u["cached_read_tokens"])
		assert.Equal(t, 2, u["thought_tokens"])
		assert.Equal(t, 50, u["context_used"])
		assert.Equal(t, 200, u["context_size"])

		// 顶层 fallback 字段 + 显式 total_tokens 优先于求和。
		u = NormalizeUsagePayload(map[string]any{
			"total_tokens": 99, "contextUsed": 5, "contextSize": 10,
		})
		require.NotNil(t, u)
		assert.Equal(t, 99, u["total_tokens"])
		assert.Equal(t, 5, u["context_used"])
		assert.Equal(t, 10, u["context_size"])
		assert.NotContains(t, u, "input_tokens")

		// 负值 / bool / 非整型 float 被忽略；没有有效字段返回 nil。
		assert.Nil(t, NormalizeUsagePayload(map[string]any{
			"inputTokens": -1, "outputTokens": true, "totalTokens": 1.5,
		}))
		assert.Nil(t, NormalizeUsagePayload("bad"))
		assert.Nil(t, NormalizeUsagePayload(map[string]any{}))
	})

	t.Run("会话模式规范化与去重", func(t *testing.T) {
		assert.Nil(t, NormalizeSessionModes("bad"))
		assert.Nil(t, NormalizeSessionModes(map[string]any{"availableModes": "bad"}))
		assert.Nil(t, NormalizeSessionModes(map[string]any{"availableModes": []any{}}))

		modes := NormalizeSessionModes(map[string]any{
			"currentModeId": "unknown",
			"availableModes": []any{
				map[string]any{"id": " plan ", "name": " 规划 ", "description": " 说明 "},
				map[string]any{"id": "plan", "name": "重复应忽略"},
				map[string]any{"id": ""},
				"bad",
				map[string]any{"id": "code"},
			},
		})
		require.NotNil(t, modes)
		assert.Equal(t, "plan", modes["current_mode_id"], "currentModeId 无效时回退第一个可用模式")
		available := toMapSlice(modes["available_modes"])
		require.Len(t, available, 2)
		assert.Equal(t, "plan", available[0]["id"])
		assert.Equal(t, "规划", available[0]["name"])
		assert.Equal(t, "说明", available[0]["description"])
		assert.Equal(t, "code", available[1]["id"])
		assert.Equal(t, "code", available[1]["name"], "缺 name 时以 id 兜底")

		// configOptions 与 modes 相同 or category=mode 且覆盖 modeIds ⇒ 抑制独立模式选择器。
		optsSame := []map[string]any{{
			"type": "select",
			"options": []map[string]any{
				{"value": "plan", "name": "plan"}, {"value": "code", "name": "code"},
			},
		}}
		assert.Nil(t, DeduplicateModesWithConfigOptions(modes, optsSame), "选项完全重合应抑制")
		optsModeCategory := []map[string]any{{
			"type": "select", "category": "mode",
			"options": []map[string]any{
				{"value": "plan"}, {"value": "code"}, {"value": "other"},
			},
		}}
		assert.Nil(t, DeduplicateModesWithConfigOptions(modes, optsModeCategory),
			"category=mode 且包含全部模式应抑制")
		optsUnrelated := []map[string]any{{
			"type":    "select",
			"options": []map[string]any{{"value": "x"}},
		}}
		kept := DeduplicateModesWithConfigOptions(modes, optsUnrelated)
		require.NotNil(t, kept)
		assert.Equal(t, "plan", kept["current_mode_id"])
		// 返回的是副本：改动不应污染原 modes。
		keptAvail := toMapSlice(kept["available_modes"])
		keptAvail[0]["name"] = "被改"
		assert.Equal(t, "规划", toMapSlice(modes["available_modes"])[0]["name"])

		// 只有一个模式 ⇒ 不显示独立选择器。
		one := NormalizeSessionModes(map[string]any{"availableModes": []any{map[string]any{"id": "only"}}})
		assert.Nil(t, DeduplicateModesWithConfigOptions(one, nil))
		assert.Nil(t, DeduplicateModesWithConfigOptions(nil, nil))
	})

	t.Run("配置选项规范化", func(t *testing.T) {
		assert.Empty(t, NormalizeConfigOptions("bad"))
		opts := NormalizeConfigOptions([]any{
			map[string]any{
				"id": "flag", "name": " 开关 ", "description": " 描述 ", "category": " general ",
				"type": "boolean", "currentValue": "非空字符串在 Python bool() 下为真",
			},
			map[string]any{
				"id": "mode", "type": "select", "category": "mode",
				"currentValue": "unknown",
				"options": []any{
					map[string]any{"name": "分组", "options": []any{
						map[string]any{"value": "a", "name": "甲"},
						map[string]any{"value": "b"},
					}},
					map[string]any{"value": "a", "name": "重复"},
					map[string]any{"value": 123},
				},
			},
			map[string]any{"id": "empty-select", "type": "select", "options": []any{}},
			map[string]any{"id": "mode", "type": "boolean"}, // 重复 id 跳过
			map[string]any{"id": ""},
		})
		require.Len(t, opts, 2)
		assert.Equal(t, "flag", opts[0]["id"])
		assert.Equal(t, "开关", opts[0]["name"])
		assert.Equal(t, "描述", opts[0]["description"])
		assert.Equal(t, "general", opts[0]["category"])
		assert.Equal(t, "boolean", opts[0]["type"])
		assert.Equal(t, true, opts[0]["current_value"])

		assert.Equal(t, "mode", opts[1]["id"])
		assert.Equal(t, "select", opts[1]["type"])
		assert.Equal(t, "a", opts[1]["current_value"], "currentValue 无效时回退第一个选项")
		choices := toMapSlice(opts[1]["options"])
		require.Len(t, choices, 2)
		assert.Equal(t, "a", choices[0]["value"])
		assert.Equal(t, "甲", choices[0]["name"])
		assert.Equal(t, "b", choices[1]["value"])
		assert.Equal(t, "b", choices[1]["name"])

		// 非字符串 currentValue ⇒ 空串 ⇒ 回退第一项；boolean 缺省为 false。
		opts2 := NormalizeConfigOptions([]any{
			map[string]any{"id": "b", "type": "boolean"},
			map[string]any{"id": "s", "type": "select", "currentValue": 5,
				"options": []any{map[string]any{"value": "x"}}},
		})
		require.Len(t, opts2, 2)
		assert.Equal(t, false, opts2[0]["current_value"])
		assert.Equal(t, "x", opts2[1]["current_value"])
	})
}

// TestTrackerLifecyclePlansPermissionsAndSnapshot 验证 AgentTaskTracker 全生命周期。
func TestTrackerLifecyclePlansPermissionsAndSnapshot(t *testing.T) {
	// ---- ① 排队/恢复/运行/工具/思考/用量/结束 ----
	t.Run("任务生命周期与作用域状态", func(t *testing.T) {
		tr := NewAgentTaskTracker(2)
		now := 1000.0
		tr.now = func() float64 { return now }

		rec := tr.RegisterQueued("t1", "chatA", "chatA", "[传话 im]\n请查天气")
		assert.Equal(t, TaskStatusQueued, rec.Status)
		assert.Equal(t, "请查天气", rec.Summary)
		assert.Equal(t, 1000.0, rec.CreatedAt)
		require.Equal(t, rec, tr.FindTask("t1"))

		tr.RegisterQueued("t2", "chatA", "chatA", "第二个任务")

		// RestoreState：恢复 backend sessions 与 inbox 中未登记的任务。
		sidB := "sid-b"
		tr.RestoreState([]map[string]any{
			{"id": "t1", "scope_key": "chatA", "reply_to": "chatA"}, // 已存在 ⇒ 不重复创建
			{"id": "t3", "scope_key": "chatB", "reply_to": "chatB", "items": []any{
				map[string]any{"parts": []any{map[string]any{"type": "text", "text": "恢复的任务"}}},
			}},
		}, map[string]any{
			"sessions": map[string]any{
				"chatB": map[string]any{"session_id": "sid-b", "updated_at": 900.0},
			},
		}, func(s string) string { return s }, nil)
		assert.Equal(t, &sidB, tr.BoundSessionID("chatB"))
		t3 := tr.FindTask("t3")
		require.NotNil(t, t3)
		assert.Equal(t, TaskStatusQueued, t3.Status)
		assert.Equal(t, "恢复的任务", t3.Summary)
		assert.Equal(t, "chatB", t3.ScopeKey)
		assert.Equal(t, 900.0, tr.scopes["chatB"].LastActivityAt)
		// 返回的是副本指针。
		bound := tr.BoundSessionID("chatB")
		*bound = "mutated"
		assert.Equal(t, "sid-b", *tr.BoundSessionID("chatB"))

		// 启动任务（含未知 task id 时自动补建记录）。
		now = 1001.0
		sidA := "sid-a"
		tr.BindSession("chatA", &sidA, "chatA")
		tr.MarkRunning("chatA", "chatA", []string{"t1", "t2", "t-ghost"}, &sidA)
		scopeA := tr.scopes["chatA"]
		assert.Equal(t, ScopeStateThinking, scopeA.State)
		assert.Equal(t, []string{"t1", "t2", "t-ghost"}, scopeA.ActiveTaskIDs)
		require.NotNil(t, scopeA.StartedAt)
		assert.Equal(t, 1001.0, *scopeA.StartedAt)
		assert.Equal(t, ScopeStateThinking, tr.AggregateState())
		assert.Equal(t, TaskStatusRunning, tr.FindTask("t1").Status)
		ghost := tr.FindTask("t-ghost")
		require.NotNil(t, ghost)
		assert.Equal(t, TaskStatusRunning, ghost.Status)
		assert.Equal(t, "sid-a", *ghost.ExternalSessionID)

		// 思考预览跨分片拼接 + 最新一行 + 超长截断（… + 最后 239 字）。
		tr.NoteThought("chatA", "第一行\n第二")
		assert.Equal(t, "第二", scopeA.LastThought)
		tr.NoteThought("chatA", "行继续")
		assert.Equal(t, "第二行继续", scopeA.LastThought)
		tr.NoteThought("chatA", "\n"+strings.Repeat("长", 300))
		assert.Equal(t, 240, utf8Len(scopeA.LastThought))
		assert.True(t, strings.HasPrefix(scopeA.LastThought, "…"))
		// 以换行结尾的碎片 ⇒ 保留换行边界；上一片行尾尚未换行，故与「尾巴」拼成同一行。
		tr.NoteThought("chatA", "尾巴\n")
		assert.True(t, strings.HasSuffix(scopeA.LastThought, "尾巴"))
		assert.Equal(t, 240, utf8Len(scopeA.LastThought))
		assert.Equal(t, "\n", scopeA.ThoughtTail)

		// 用量：合法载荷覆盖，非法载荷返回 nil 且不覆盖旧值。
		u := tr.NoteUsage("chatA", map[string]any{"usage": map[string]any{"inputTokens": 7, "outputTokens": 3}})
		assert.Equal(t, 10, u["total_tokens"])
		assert.Nil(t, tr.NoteUsage("chatA", "bad"))
		assert.Equal(t, 10, scopeA.Usage["total_tokens"])

		// 工具更新：按 callID 维护进行中工具集合、状态切换与任务计数去重。
		now = 1002.0
		tr.NoteToolUpdate("chatA", "读文件", "pending", "c1")
		assert.Equal(t, ScopeStateTool, scopeA.State)
		require.NotNil(t, scopeA.ActiveTool)
		assert.Equal(t, "读文件", *scopeA.ActiveTool)
		assert.Equal(t, 1, tr.FindTask("t1").ToolCallsCount)
		tr.NoteToolUpdate("chatA", "读文件", "in_progress", "c1")
		assert.Equal(t, 1, tr.FindTask("t1").ToolCallsCount, "同一 callID 不应重复计数")
		tr.NoteToolUpdate("chatA", "写文件", "in_progress", "c2")
		require.NotNil(t, scopeA.ActiveTool)
		assert.Equal(t, "写文件", *scopeA.ActiveTool, "最新活动工具在末尾")
		assert.Equal(t, 2, tr.FindTask("t1").ToolCallsCount)
		tr.NoteToolUpdate("chatA", "写文件", "completed", "c2")
		require.NotNil(t, scopeA.ActiveTool)
		assert.Equal(t, "读文件", *scopeA.ActiveTool, "c2 完成后回退到仍在进行的 c1")
		assert.Equal(t, ScopeStateTool, scopeA.State)
		tr.NoteToolUpdate("chatA", "读文件", "completed", "c1")
		assert.Nil(t, scopeA.ActiveTool)
		assert.Equal(t, ScopeStateThinking, scopeA.State, "还有活跃任务时回退 thinking")
		// 无 callID 的 pending 每次 +1。
		tr.NoteToolUpdate("chatA", "无ID工具", "pending", "")
		assert.Equal(t, 3, tr.FindTask("t1").ToolCallsCount)
		assert.Equal(t, 3, tr.FindTask("t2").ToolCallsCount)
		tr.NoteToolUpdate("chatA", "无ID工具", "completed", "")
		assert.Equal(t, 3, tr.FindTask("t1").ToolCallsCount, "无 callID 的非 pending 不计数")
		assert.Equal(t, ScopeStateThinking, scopeA.State)
		// NoteActivity 更新时间。
		tr.NoteActivity("chatA")
		assert.Equal(t, 1002.0, scopeA.LastActivityAt)

		// 结束：状态复位、记录终态与耗时、进入 recent。
		now = 1010.0
		stop := "end_turn"
		tr.MarkFinished("chatA", []string{"t1", "t2", "t-ghost"}, TaskStatusCompleted, &stop, "")
		assert.Equal(t, ScopeStateIdle, scopeA.State)
		assert.Empty(t, scopeA.ActiveTaskIDs)
		assert.Nil(t, scopeA.StartedAt)
		assert.Nil(t, scopeA.ActiveTool)
		assert.Equal(t, "end_turn", *scopeA.StopReason)
		assert.Equal(t, ScopeStateIdle, tr.AggregateState())
		finished := tr.FindTask("t2")
		require.NotNil(t, finished, "t2 仍在 maxRecent=2 窗口内")
		assert.Equal(t, TaskStatusCompleted, finished.Status)
		require.NotNil(t, finished.FinishedAt)
		assert.Equal(t, 1010.0, *finished.FinishedAt)
		assert.Equal(t, []string{"t2", "t-ghost"}, tr.recentIDs,
			"maxRecent=2 时应淘汰最老的 recent id（t1），只留最新两条")
		assert.NotContains(t, tr.tasks, "t1", "超过 maxRecent 时最老终态任务记录应被淘汰")

		// 取消排队任务：仅 queued 可取消。
		now = 1011.0
		tr.RegisterQueued("t4", "chatA", "chatA", "排队任务")
		assert.True(t, tr.MarkQueuedCancelled("t4"))
		assert.Equal(t, TaskStatusCancelled, tr.FindTask("t4").Status)
		assert.Equal(t, "已取消排队任务", tr.FindTask("t4").Error)
		assert.False(t, tr.MarkQueuedCancelled("t4"))
		assert.False(t, tr.MarkQueuedCancelled("nope"))
	})

	// ---- ② Plan / 会话模式 / 配置选项 ----
	t.Run("计划与会话控件", func(t *testing.T) {
		tr := NewAgentTaskTracker(10)
		now := 2000.0
		tr.now = func() float64 { return now }

		p1 := tr.UpdatePlan("s1", []any{
			map[string]any{"content": "步骤A", "status": "in_progress"},
		}, nil)
		require.Len(t, p1, 1)
		assert.Equal(t, 2000.0, tr.scopes["s1"].LastActivityAt)
		// 相同内容 ⇒ nil（不误续看门狗）。
		now = 2001.0
		assert.Nil(t, tr.UpdatePlan("s1", []any{
			map[string]any{"content": "步骤A", "status": "in_progress"},
		}, nil))
		assert.Equal(t, 2000.0, tr.scopes["s1"].LastActivityAt, "未变化不应更新时间")

		// 不同 planId 隔离并按加入顺序合并。
		planID2 := " p2 "
		p := tr.UpdatePlan("s1", []any{
			map[string]any{"content": "步骤B", "status": "completed"},
		}, &planID2)
		require.Len(t, p, 2)
		assert.Equal(t, "步骤A", p[0]["content"])
		assert.Equal(t, "步骤B", p[1]["content"])

		// markdown 更新带新 planID。
		mdID := "md"
		p = tr.UpdatePlanMarkdown("s1", "- [x] 完成\n- [ ] 待办", &mdID)
		require.Len(t, p, 4)
		assert.Equal(t, "完成", p[2]["content"])
		assert.Equal(t, "completed", p[2]["status"])
		// 清空单个 planID。
		assert.True(t, tr.ClearPlan("s1", &mdID))
		require.Len(t, tr.scopes["s1"].Plan, 2)
		assert.False(t, tr.ClearPlan("s1", &mdID))
		assert.True(t, tr.ClearPlan("s1", &planID2), "p2 仍在 ⇒ 清除成功应返回 true")
		require.Len(t, tr.scopes["s1"].Plan, 1)
		assert.True(t, tr.ClearPlan("s1", nil))
		assert.Empty(t, tr.scopes["s1"].Plan)
		assert.False(t, tr.ClearPlan("s1", nil), "空计划再清返回 false")
		assert.False(t, tr.ClearPlan("unknown", nil))

		// 会话模式。
		assert.Nil(t, tr.GetSessionModes("s1"))
		modes := tr.SetSessionModes("s1", map[string]any{
			"currentModeId": "code",
			"availableModes": []any{
				map[string]any{"id": "plan", "name": "规划"},
				map[string]any{"id": "code", "name": "编码"},
			},
		})
		require.NotNil(t, modes)
		assert.Equal(t, "code", modes["current_mode_id"])
		got := tr.GetSessionModes("s1")
		require.NotNil(t, got)
		// 返回副本：改动不影响内部。
		toMapSlice(got["available_modes"])[0]["name"] = "被改"
		assert.Equal(t, "规划", toMapSlice(tr.GetSessionModes("s1")["available_modes"])[0]["name"])
		// 更新当前模式。
		assert.False(t, tr.UpdateCurrentMode("s1", "   "))
		assert.True(t, tr.UpdateCurrentMode("s1", " plan "))
		assert.Equal(t, "plan", tr.GetSessionModes("s1")["current_mode_id"])
		assert.True(t, tr.UpdateCurrentMode("s2", "solo"))
		solo := tr.GetSessionModes("s2")
		require.NotNil(t, solo)
		assert.Equal(t, "solo", solo["current_mode_id"])
		assert.Len(t, toMapSlice(solo["available_modes"]), 1)
		assert.Nil(t, tr.SetSessionModes("s1", "bad"))
		assert.Nil(t, tr.GetSessionModes("s1"))

		// 配置选项：select/boolean + 标量更新 + 回滚/清空。
		opts := tr.SetSessionConfigOptions("s1", []any{
			map[string]any{"id": "flag", "type": "boolean", "currentValue": false},
			map[string]any{"id": "mode", "type": "select", "currentValue": "a",
				"options": []any{map[string]any{"value": "a"}, map[string]any{"value": "b"}}},
		})
		require.Len(t, opts, 2)
		assert.True(t, tr.ApplyScalarConfigOption("s1", "flag", false))
		assert.True(t, tr.ApplyScalarConfigOption("s1", "mode", " b "))
		// Python bool(123) 为 True 且 bool 类型直接接受任意值 ⇒ 更新成功且值为 true。
		assert.True(t, tr.ApplyScalarConfigOption("s1", "flag", 123))
		assert.False(t, tr.ApplyScalarConfigOption("s1", "missing", "x"))
		assert.False(t, tr.ApplyScalarConfigOption("unknown", "flag", true))
		assert.False(t, tr.ApplyScalarConfigOption("s1", "  ", true))
		gotOpts := tr.GetSessionConfigOptions("s1")
		assert.Equal(t, true, gotOpts[0]["current_value"])
		assert.Equal(t, "b", gotOpts[1]["current_value"])
		// 返回副本。
		gotOpts[1]["current_value"] = "mutated"
		assert.Equal(t, "b", tr.GetSessionConfigOptions("s1")[1]["current_value"])

		// 回滚会话控件。
		savedModes := map[string]any{
			"current_mode_id": "plan",
			"available_modes": []map[string]any{{"id": "plan", "name": "规划"}},
		}
		savedOpts := []map[string]any{{"id": "o", "type": "boolean", "current_value": false}}
		tr.RestoreSessionControls("s1", savedModes, savedOpts)
		assert.Equal(t, "plan", tr.GetSessionModes("s1")["current_mode_id"])
		assert.Len(t, tr.GetSessionConfigOptions("s1"), 1)
		tr.RestoreSessionControls("s3", nil, nil)
		assert.Nil(t, tr.scopes["s3"], "空回滚且无 scope 时不应创建")
		tr.ClearSessionControls("s1")
		assert.Nil(t, tr.GetSessionModes("s1"))
		assert.Empty(t, tr.GetSessionConfigOptions("s1"))
		assert.Empty(t, tr.GetSessionConfigOptions("unknown"))
	})

	// ---- ③ 待审批权限 ----
	t.Run("待审批权限", func(t *testing.T) {
		tr := NewAgentTaskTracker(10)
		now := 3000.0
		tr.now = func() float64 { return now }

		paths := make([]string, 40)
		for i := range paths {
			paths[i] = fmt.Sprintf("p%d", i)
		}
		within := true
		rec := tr.AddPendingPermission(PendingPermissionOptions{
			RequestID: "r1", ScopeKey: "chatA", ChatID: "chatA",
			SessionID: "sid", ToolCallID: "c1", ToolKind: "edit", Title: "修改文件",
			Detail: "详情", ChangedPaths: paths, PathsUnknown: false, WithinWorkspace: &within,
			Options: []map[string]any{
				{"optionId": "opt1", "kind": "allow_once", "name": " 允许一次 "},
				{"optionId": "opt2", "kind": "reject_once"}, // name 缺省为 kind
				{"optionId": "", "kind": "allow_always"},    // 缺 optionId 丢弃
				{"optionId": "opt3", "kind": ""},            // 缺 kind 丢弃
				nil,
			},
		})
		require.NotNil(t, rec)
		assert.Equal(t, 32, len(rec.ChangedPaths), "changed_paths 最多保留 32 条")
		require.Len(t, rec.Options, 2)
		assert.Equal(t, "opt1", rec.Options[0]["option_id"])
		assert.Equal(t, "允许一次", rec.Options[0]["name"])
		assert.Equal(t, "reject_once", rec.Options[1]["name"])
		assert.Equal(t, "修改文件", tr.PendingPermissionTitle("r1"))
		assert.Equal(t, "", tr.PendingPermissionTitle("missing"))
		assert.True(t, tr.HasPendingPermissions("chatA"))
		assert.False(t, tr.HasPendingPermissions("chatB"))

		// ToDict：等待时长、共享会话脱敏、chat_name 解析。
		now = 3002.34
		d := rec.ToDict(func(id string) string { return "名字:" + id }, now, false)
		assert.Equal(t, "名字:chatA", d["chat_name"])
		assert.Equal(t, "sid", d["session_id"])
		assert.Equal(t, 2.3, d["waiting_sec"])
		assert.Equal(t, []string(paths[:32]), d["changed_paths"])
		shared := &PendingPermissionRecord{
			RequestID: "r2", ScopeKey: SharedScopeKey, SessionID: "shared-sid",
			Title: "共享", CreatedAt: 3000,
		}
		d = shared.ToDict(func(id string) string { return "bad" }, now, true)
		assert.Equal(t, "", d["chat_name"], "shared/direct 且无 chat_id 时 chat_name 为空且不调用 resolver")
		assert.Equal(t, "", d["session_id"], "按聊天隔离快照中共享会话 session_id 必须脱敏")

		// 添加第二条权限（scope chatA）与 chatB 一条。
		tr.AddPendingPermission(PendingPermissionOptions{RequestID: "r2", ScopeKey: "chatA", ChatID: "chatA", Title: "二"})
		tr.AddPendingPermission(PendingPermissionOptions{RequestID: "r3", ScopeKey: "chatB", ChatID: "chatB", Title: "三"})
		assert.Len(t, tr.permissionOrder, 3)

		// 移除单条。
		removed := tr.RemovePendingPermission("r2")
		require.NotNil(t, removed)
		assert.Equal(t, "二", removed.Title)
		assert.Nil(t, tr.RemovePendingPermission("r2"))

		// 按作用域清除。
		cleared := tr.ClearScopePermissions("chatA")
		assert.Equal(t, []string{"r1"}, cleared)
		assert.False(t, tr.HasPendingPermissions("chatA"))
		assert.True(t, tr.HasPendingPermissions("chatB"))

		// ClearScope 清空作用域 + 其待审批权限。
		tr.ClearScope("chatB")
		assert.Nil(t, tr.scopes["chatB"])
		assert.False(t, tr.HasPendingPermissions("chatB"))
		assert.False(t, containsString(tr.scopeOrder, "chatB"))
	})

	// ---- ④ Snapshot（全局与按聊天隔离） ----
	t.Run("快照与跨聊隔离", func(t *testing.T) {
		tr := NewAgentTaskTracker(10)
		now := 4000.0
		tr.now = func() float64 { return now }

		// 两个作用域：
		// chatA：已完成一条最近任务 + 正在运行一条任务；
		// shared：运行中 + 待审批 + 计划/思考/用量。
		tr.RegisterQueued("doneA", "chatA", "chatA", "已完成任务")
		tr.MarkRunning("chatA", "chatA", []string{"doneA"}, ptrStr("sidA"))
		now = 4001.0
		stop := "end_turn"
		tr.MarkFinished("chatA", []string{"doneA"}, TaskStatusCompleted, &stop, "")
		now = 4002.0
		tr.MarkRunning("chatA", "chatA", []string{"runA"}, ptrStr("sidA"))
		tr.NoteToolUpdate("chatA", "工具A", "pending", "callA")
		tr.NoteThought("chatA", "思考A")
		tr.NoteUsage("chatA", map[string]any{"inputTokens": 1, "outputTokens": 2})

		now = 4003.0
		sharedSID := "shared-sid"
		tr.MarkRunning(SharedScopeKey, "", []string{"runShared"}, &sharedSID)
		tr.NoteToolUpdate(SharedScopeKey, "共享工具", "in_progress", "callS")
		tr.SetSessionModes(SharedScopeKey, map[string]any{
			"currentModeId": "plan",
			"availableModes": []any{
				map[string]any{"id": "plan", "name": "规划"},
				map[string]any{"id": "code", "name": "编码"},
			},
		})
		within := true
		tr.AddPendingPermission(PendingPermissionOptions{
			RequestID: "permA", ScopeKey: "chatA", ChatID: "chatA", Title: "A的审批",
			WithinWorkspace: &within,
		})
		now = 4004.0
		tr.AddPendingPermission(PendingPermissionOptions{
			RequestID: "permS", ScopeKey: SharedScopeKey, ChatID: "", SessionID: "shared-sid", Title: "共享审批",
		})
		now = 4005.0
		tr.AddPendingPermission(PendingPermissionOptions{
			RequestID: "permB", ScopeKey: "chatB", ChatID: "chatB", Title: "B的审批",
		})

		inbox := []map[string]any{
			{"id": "qA1", "scope_key": "chatA", "reply_to": "chatA", "items": []any{
				map[string]any{"parts": []any{map[string]any{"type": "text", "text": "A排队1"}}},
			}},
			{"id": "runShared", "scope_key": SharedScopeKey, "reply_to": "chatB"},
			{"id": "qA2", "scope_key": "chatA", "reply_to": "chatA"},
		}
		nameResolver := func(id string) string { return "NAME:" + id }
		scopeResolver := func(s string) string { return s }

		// 全局快照（ChatID=nil）。
		now = 4006.0
		snap := tr.Snapshot(SnapshotOptions{
			Inbox: inbox, ScopeResolver: scopeResolver, ChatNameResolver: nameResolver, RecentLimit: 10,
		})
		assert.Equal(t, 3, snap["total_queued_count"])
		queued := snap["queued_tasks"].([]map[string]any)
		require.Len(t, queued, 3)
		assert.Equal(t, 1, queued[0]["queue_position"])
		assert.Equal(t, "A排队1", queued[0]["summary"])
		assert.Nil(t, queued[0]["external_session_id"], "未登记入台账的临时任务没有外部会话 ID")

		active := snap["active_tasks"].([]map[string]any)
		require.Len(t, active, 2)
		assert.Equal(t, "runA", active[0]["task_id"], "按 started_at 升序：runA(4002) 先于 runShared(4003)")
		assert.Equal(t, "runShared", active[1]["task_id"])
		recent := snap["recent_tasks"].([]map[string]any)
		require.Len(t, recent, 1)
		assert.Equal(t, "doneA", recent[0]["task_id"])
		assert.Equal(t, "sidA", recent[0]["external_session_id"])

		sessions := snap["sessions"].([]map[string]any)
		require.Len(t, sessions, 3, "chatA / shared / chatB（待审批记录会创建 chatB scope，与 Python 版一致）")
		// 活跃的 shared 会话排在最前（state != idle, queued_count=1, 更新时间 4003/4004? 4005?）。
		byScope := map[string]map[string]any{}
		for _, s := range sessions {
			byScope[s["scope_key"].(string)] = s
		}
		assert.Equal(t, "tool", byScope[SharedScopeKey]["state"])
		assert.Equal(t, "tool", byScope["chatA"]["state"], "chatA 有一个 pending 工具调用")
		pending := snap["pending_permissions"].([]map[string]any)
		require.Len(t, pending, 3)
		assert.Equal(t, "permA", pending[0]["request_id"], "按 created_at 升序")
		assert.Equal(t, "permS", pending[1]["request_id"])
		assert.Equal(t, "permB", pending[2]["request_id"])

		// 按 chatA 隔离的快照：只看到 chatA 任务/会话/审批；共享会话详情不可见；共享任务脱敏。
		chatA := "chatA"
		now = 4007.0
		scoped := tr.Snapshot(SnapshotOptions{
			Inbox: inbox, ScopeResolver: scopeResolver, ChatNameResolver: nameResolver,
			ChatID: &chatA, RecentLimit: 10,
		})
		assert.Equal(t, 2, scoped["total_queued_count"], "按 chat 过滤时 total_queued_count 只计自己的排队任务")
		queuedA := scoped["queued_tasks"].([]map[string]any)
		require.Len(t, queuedA, 2)
		assert.Equal(t, 1, queuedA[0]["queue_position"])
		assert.Equal(t, 2, queuedA[1]["queue_position"])
		assert.Equal(t, "NAME:chatA", queuedA[0]["chat_name"])
		activeA := scoped["active_tasks"].([]map[string]any)
		require.Len(t, activeA, 1)
		assert.Equal(t, "runA", activeA[0]["task_id"])
		recentA := scoped["recent_tasks"].([]map[string]any)
		require.Len(t, recentA, 1)
		assert.Equal(t, "doneA", recentA[0]["task_id"])
		sessionsA := scoped["sessions"].([]map[string]any)
		require.Len(t, sessionsA, 1, "按 chat 隔离时不得看到共享会话详情")
		assert.Equal(t, "chatA", sessionsA[0]["scope_key"])
		pendingA := scoped["pending_permissions"].([]map[string]any)
		require.Len(t, pendingA, 1)
		assert.Equal(t, "permA", pendingA[0]["request_id"])

		// 按 chatB 隔离：共享会话仍不可见；能看到属于 chatB 的排队任务记录（共享任务 origin=chatB）。
		chatB := "chatB"
		now = 4008.0
		scopedB := tr.Snapshot(SnapshotOptions{
			Inbox: inbox, ScopeResolver: scopeResolver, ChatNameResolver: nameResolver,
			ChatID: &chatB, RecentLimit: 10,
		})
		queuedB := scopedB["queued_tasks"].([]map[string]any)
		require.Len(t, queuedB, 1)
		assert.Equal(t, "runShared", queuedB[0]["task_id"])
		assert.Equal(t, nil, queuedB[0]["external_session_id"],
			"按聊天隔离时共享作用域任务的外部会话 ID 必须脱敏为 nil")
		// 显式 __shared__ scope 在 usesPerChat=nil 时按 ResolveRecordScope 口径回退为 resolver(origin)=chatB，
		// 但脱敏判定按台账记录原 scope（shared）发生，external_session_id 仍为 nil。
		assert.Equal(t, "chatB", queuedB[0]["scope_key"])
		sessionsB := scopedB["sessions"].([]map[string]any)
		require.Len(t, sessionsB, 1)
		assert.Equal(t, "chatB", sessionsB[0]["scope_key"])
	})

	// ---- ⑤ 重启后共享会话恢复 ----
	t.Run("shared模式恢复", func(t *testing.T) {
		tr := NewAgentTaskTracker(5)
		fa := false
		tr.RestoreState(nil, map[string]any{"session_id": "legacy-shared", "sessions": map[string]any{
			"ignored": map[string]any{"session_id": "x"},
		}}, nil, &fa)
		got := tr.BoundSessionID(SharedScopeKey)
		require.NotNil(t, got)
		assert.Equal(t, "legacy-shared", *got)
		assert.Nil(t, tr.BoundSessionID("ignored"), "usesPerChat=false 时只恢复 shared 会话")
	})
}

func ptrStr(s string) *string { return &s }

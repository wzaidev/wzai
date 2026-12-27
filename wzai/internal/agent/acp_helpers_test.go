package agent

// 本文件对应 Python 版 src/agent/acp_helpers.py 的移植回归测试：
//   1. scope 解析 / 批调度 / 权限摘要 / 错误类型 / ScopeSession 生命周期；
//   2. 大输出截断（UTF-8 安全 + 截断提示）/ ActivityEvent / 看门狗超时状态机。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestACPHelpersScopeBatchAndSession 验证 scope 解析、批调度、权限摘要、错误与 ScopeSession。
func TestACPHelpersScopeBatchAndSession(t *testing.T) {
	t.Run("ResolveRecordScope", func(t *testing.T) {
		identity := func(s string) string { return s }
		tr := true
		fa := false

		// 显式 scope 且 usesPerChat=nil，resolver 认为有效 ⇒ 用显式 scope。
		assert.Equal(t, "chatA", ResolveRecordScope(
			map[string]any{"scope_key": "chatA", "reply_to": "origin"}, identity, nil))
		// 显式 shared/direct 在 nil 模式下不算有效显式 scope ⇒ 回退 resolver(origin)。
		assert.Equal(t, "origin", ResolveRecordScope(
			map[string]any{"scope_key": SharedScopeKey, "reply_to": "origin"}, identity, nil))
		assert.Equal(t, "origin", ResolveRecordScope(
			map[string]any{"scope_key": DirectScopeKey, "reply_to": "origin"}, identity, nil))
		// usesPerChat=false ⇒ 强制 shared。
		assert.Equal(t, SharedScopeKey, ResolveRecordScope(
			map[string]any{"scope_key": "chatA", "reply_to": "origin"}, identity, &fa))
		// usesPerChat=true ⇒ 空显式 scope 也回退 resolver(origin)。
		assert.Equal(t, "chatA", ResolveRecordScope(
			map[string]any{"scope_key": "chatA", "reply_to": "origin"}, identity, &tr))
		assert.Equal(t, "origin", ResolveRecordScope(
			map[string]any{"scope_key": "  ", "reply_to": "origin"}, identity, &tr))
		// resolver 把显式 scope 改写成别的值（例如未登记的假聊天流）⇒ 回退 origin。
		mapping := func(s string) string {
			if s == "fake" {
				return "real"
			}
			return s
		}
		assert.Equal(t, "origin", ResolveRecordScope(
			map[string]any{"scope_key": "fake", "reply_to": "origin"}, mapping, nil))
	})

	t.Run("SelectNextRunnableBatch", func(t *testing.T) {
		identity := func(s string) string { return s }
		inbox := []map[string]any{
			{"id": "a1", "scope_key": "chatA", "reply_to": "im"},
			{"id": "a2", "scope_key": "chatA", "reply_to": "im"},
			{"id": "b1", "scope_key": "chatB", "reply_to": "im"},
			{"id": "a3", "scope_key": "chatA", "reply_to": "webui"},
			{"id": "a4", "scope_key": "chatA", "reply_to": "webui"},
		}
		// chatA 忙碌 ⇒ 选 chatB（只取连续的 chatB/im）。
		scope, batch, ok := SelectNextRunnableBatch(inbox, map[string]struct{}{"chatA": {}}, identity, nil)
		require.True(t, ok)
		assert.Equal(t, "chatB", scope)
		require.Len(t, batch, 1)
		assert.Equal(t, "b1", batch[0]["id"])

		// 都不忙 ⇒ 选最前面的 chatA/im，遇到 reply_to 变化即截断。
		scope, batch, ok = SelectNextRunnableBatch(inbox, nil, identity, nil)
		require.True(t, ok)
		assert.Equal(t, "chatA", scope)
		require.Len(t, batch, 2)
		assert.Equal(t, "a1", batch[0]["id"])
		assert.Equal(t, "a2", batch[1]["id"])

		// 全部忙碌 ⇒ 不可运行。
		_, _, ok = SelectNextRunnableBatch(inbox, map[string]struct{}{"chatA": {}, "chatB": {}}, identity, nil)
		assert.False(t, ok)

		// usesPerChat=false ⇒ 所有记录归属 shared，按 reply_to 切批。
		fa := false
		scope, batch, ok = SelectNextRunnableBatch(inbox, nil, identity, &fa)
		require.True(t, ok)
		assert.Equal(t, SharedScopeKey, scope)
		require.Len(t, batch, 3) // a1,a2,b1 都是 reply_to=im
	})

	t.Run("FormatPermissionDetail", func(t *testing.T) {
		// params.description 优先，trim 并截断到 500 字符。
		long := strings.Repeat("长", 600)
		got := FormatPermissionDetail(map[string]any{}, map[string]any{"description": "  " + long + "  "})
		assert.Equal(t, 500, utf8.RuneCountInString(got))
		assert.True(t, strings.HasPrefix(got, strings.Repeat("长", 10)))
		// rawInput 按 command/cmd/script/path/... 顺序取第一个非空字符串。
		got = FormatPermissionDetail(map[string]any{
			"rawInput": map[string]any{"path": " /tmp/a ", "command": " rm -rf x "},
		}, nil)
		assert.Equal(t, "rm -rf x", got)
		// 没有已知键 ⇒ JSON 序列化；空 map 返回空串。
		got = FormatPermissionDetail(map[string]any{"rawInput": map[string]any{"foo": "bar"}}, nil)
		assert.Equal(t, `{"foo":"bar"}`, got)
		assert.Equal(t, "", FormatPermissionDetail(map[string]any{"rawInput": map[string]any{}}, nil))
		// rawInput 是字符串 ⇒ trim 返回。
		assert.Equal(t, "ls -la", FormatPermissionDetail(map[string]any{"rawInput": "  ls -la  "}, nil))
		assert.Equal(t, "", FormatPermissionDetail(nil, nil))
	})

	t.Run("Errors", func(t *testing.T) {
		batch := []map[string]any{
			{"id": "id-1", "reply_to": "im"},
			{"id": "id-2", "reply_to": "im"},
			{"id": "id-3", "reply_to": "webui"},
			{"id": "id-4"},
		}
		err := NewAgentTurnError("boom", batch, "chatA")
		assert.Equal(t, "boom", err.Error())
		assert.Equal(t, "chatA", err.ScopeKey)
		assert.Equal(t, []string{"id-1", "id-2"}, err.ReplyTargets["im"])
		assert.Equal(t, []string{"id-3"}, err.ReplyTargets["webui"])
		assert.NotContains(t, err.ReplyTargets, "")

		capErr := &AgentCapacityDeferredError{Message: "满额"}
		assert.Equal(t, "满额", capErr.Error())
		assert.NotEmpty(t, (&AgentCapacityDeferredError{}).Error())
	})

	t.Run("ScopeSession", func(t *testing.T) {
		s := &ScopeSession{
			ScopeKey: "chatA", SessionID: "sid", TurnSeq: 7, TurnToken: "t1",
			LastCancelOutcome: "prev", ActiveTaskIDs: map[string]struct{}{"task": {}},
		}
		s.SetTrackedToolCall("c1", map[string]any{"toolCallId": "c1"})
		s.SetTrackedToolCall("c2", map[string]any{"toolCallId": "c2"})
		s.ReplayingSessionID = "replay"

		s.ClearOpenBinding()
		assert.Equal(t, "", s.SessionID, "ClearOpenBinding 必须清除外部会话绑定")
		assert.Equal(t, "", s.ReplayingSessionID)
		assert.Nil(t, s.MCPServer)
		assert.Nil(t, s.TrackedToolCalls, "临时工具调用缓存必须清空")
		assert.Equal(t, 0, s.ControlsVersion)
		// 保留回合序号与取消回执。
		assert.Equal(t, 7, s.TurnSeq)
		assert.Equal(t, "t1", s.TurnToken)
		assert.Equal(t, "prev", s.LastCancelOutcome)
		assert.Contains(t, s.ActiveTaskIDs, "task")

		// LRU 上限 256：第 257 个写入淘汰最旧。
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("call-%d", i)
			s.SetTrackedToolCall(id, map[string]any{"toolCallId": id})
		}
		assert.Len(t, s.TrackedToolCalls, 256)
		assert.Len(t, s.TrackedToolOrder, 256)
		_, hasOldest := s.TrackedToolCalls["call-0"]
		assert.False(t, hasOldest, "超过上限必须淘汰最旧条目")
		_, hasNewest := s.TrackedToolCalls["call-299"]
		assert.True(t, hasNewest)
	})

	t.Run("ActivityEvent", func(t *testing.T) {
		ev := NewActivityEvent()
		ch1 := ev.Wait()
		select {
		case <-ch1:
			t.Fatal("未 Notify 前不应触发")
		default:
		}
		ev.Notify()
		select {
		case <-ch1:
		default:
			t.Fatal("Notify 后原等待通道应关闭")
		}
		ch2 := ev.Wait()
		select {
		case <-ch2:
			t.Fatal("Notify 后新等待者不应立即触发")
		default:
		}
		// nil 安全。
		var nilEv *ActivityEvent
		nilEv.Notify()
		assert.NotNil(t, nilEv.Wait())
	})
}

// TestACPHelpersOutputBoundsAndWatchdogs 验证输出截断、活动块提取与看门狗状态机。
func TestACPHelpersOutputBoundsAndWatchdogs(t *testing.T) {
	t.Run("ExtractBlockText", func(t *testing.T) {
		assert.Equal(t, "hi", ExtractBlockText(map[string]any{"type": "text", "text": "hi"}))
		assert.Equal(t, "", ExtractBlockText(map[string]any{"type": "image"}))
		assert.Equal(t, "ab", ExtractBlockText([]any{
			map[string]any{"type": "text", "text": "a"},
			map[string]any{"type": "image"},
			map[string]any{"type": "text", "text": "b"},
			"not-a-map",
		}))
		assert.Equal(t, "", ExtractBlockText(nil))
	})

	t.Run("输出截断", func(t *testing.T) {
		// 小对象逐字序列化（不截断）。
		small := BoundToolOutput(map[string]any{"ok": true}, MaxPersistedToolOutputBytes)
		assert.Equal(t, `{"ok":true}`, small)

		// 大输出：严格不超字节预算，UTF-8 合法，带截断提示。
		big := map[string]any{"text": strings.Repeat("汉字abc", 5000)}
		got := BoundToolOutput(big, 512)
		assert.LessOrEqual(t, len(got), 512, "截断后字节数不得超过预算")
		assert.True(t, utf8.ValidString(got), "截断绝不能切坏多字节 UTF-8")
		assert.Contains(t, got, "... [truncated ")
		assert.Contains(t, got, " bytes]")
		var parsed map[string]any
		// 截断结果不要求可解析 JSON，但必须仍包含原始内容开头。
		assert.True(t, strings.HasPrefix(got, `{"text":"汉字`))
		_ = json.Unmarshal([]byte(got), &parsed)

		// 最小预算下限 64 字节。
		got = BoundToolOutput(strings.Repeat("x", 1000), 1)
		assert.LessOrEqual(t, len(got), 64)

		// 长字符串预览带字符截断提示；深容器返回 [nested]；列表/字典有上限。
		s := previewLargeValue(strings.Repeat("字", 20), 5, 0).(string)
		assert.Equal(t, "字字字字字... [truncated 15 chars]", s)
		assert.Equal(t, "[nested]", previewLargeValue(map[string]any{"a": 1}, 100, 6),
			"达到深度上限的容器必须缩写为 [nested]")
		deep := any("leaf")
		for i := 0; i < 6; i++ {
			deep = map[string]any{"next": deep}
		}
		// 外层容器仍保留结构，最深层被缩写。
		assert.Equal(t, "[nested]", previewLargeValue(deep, 1000, 0).(map[string]any)["next"].(map[string]any)["next"].(map[string]any)["next"].(map[string]any)["next"].(map[string]any)["next"].(map[string]any)["next"])
		list := make([]any, 0, 70)
		for i := 0; i < 70; i++ {
			list = append(list, i)
		}
		pl := previewLargeValue(list, 1000, 0).([]any)
		assert.Len(t, pl, 65)
		assert.Contains(t, fmt.Sprint(pl[len(pl)-1]), "truncated 6 items")
		dict := map[string]any{}
		for i := 0; i < 70; i++ {
			dict[fmt.Sprintf("k%02d", i)] = i
		}
		pd := previewLargeValue(dict, 1000, 0).(map[string]any)
		assert.Equal(t, 6, pd["__truncated_keys__"])

		// truncateUTF8Bytes 不切坏多字节且遵守预算。
		assert.Equal(t, "汉", truncateUTF8Bytes("汉字", 3))
		assert.Equal(t, "", truncateUTF8Bytes("汉字", 2))
		assert.Equal(t, "abc", truncateUTF8Bytes("abc", 10))
	})

	t.Run("看门狗", func(t *testing.T) {
		// 无超时：等待任务结果。
		task := make(chan PromptTaskResult, 1)
		task <- PromptTaskResult{Value: "ok"}
		val, reason, err := AwaitPromptWithWatchdogs(task, nil, PromptWatchdogOptions{})
		require.NoError(t, err)
		assert.Equal(t, "ok", val)
		assert.Equal(t, "", reason)

		// 任务报错原样返回。
		taskErr := make(chan PromptTaskResult, 1)
		taskErr <- PromptTaskResult{Err: context.Canceled}
		_, reason, err = AwaitPromptWithWatchdogs(taskErr, nil, PromptWatchdogOptions{})
		assert.Equal(t, "", reason)
		assert.ErrorIs(t, err, context.Canceled)

		// turn 超时。
		never := make(chan PromptTaskResult)
		_, reason, err = AwaitPromptWithWatchdogs(never, nil, PromptWatchdogOptions{TurnTimeout: 20 * time.Millisecond})
		require.NoError(t, err)
		assert.Equal(t, "turn", reason)

		// idle 超时。
		_, reason, _ = AwaitPromptWithWatchdogs(never, nil, PromptWatchdogOptions{IdleTimeout: 20 * time.Millisecond})
		assert.Equal(t, "idle", reason)

		// paused 状态下走 approval 超时；turn 超时不被消耗为 turn 原因。
		var paused atomic.Bool
		paused.Store(true)
		_, reason, _ = AwaitPromptWithWatchdogs(never, nil, PromptWatchdogOptions{
			TurnTimeout:     10 * time.Millisecond,
			IdleTimeout:     10 * time.Millisecond,
			IdlePaused:      paused.Load,
			ApprovalTimeout: 25 * time.Millisecond,
		})
		assert.Equal(t, "approval", reason)

		// 活动事件会重置 idle 计时：持续通知后任务完成 ⇒ 成功而非 idle 超时。
		act := NewActivityEvent()
		resCh := make(chan PromptTaskResult, 1)
		doneNotify := make(chan struct{})
		go func() {
			for i := 0; i < 8; i++ {
				time.Sleep(10 * time.Millisecond)
				act.Notify()
			}
			close(doneNotify)
			resCh <- PromptTaskResult{Value: "completed"}
		}()
		val, reason, err = AwaitPromptWithWatchdogs(resCh, act, PromptWatchdogOptions{
			TurnTimeout: 2 * time.Second, IdleTimeout: 60 * time.Millisecond,
		})
		<-doneNotify
		require.NoError(t, err)
		assert.Equal(t, "completed", val)
		assert.Equal(t, "", reason, "持续有活动进展不应判定 idle 超时")

		// ctx 取消。
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err = AwaitPromptWithWatchdogs(never, nil, PromptWatchdogOptions{
			Ctx: ctx, TurnTimeout: time.Second,
		})
		assert.ErrorIs(t, err, context.Canceled)
	})
}

package agent

// 能力门面的单元测试（facade.go / agent.go）。
//
// pkg/agent 是宿主（wzai 的 human 插件）唯一依赖的公开 API，
// 三个不变量最关键：
//  1. **空/未启动/已关停的 Runtime 绝不 panic** —— 插件可能在内核停止后
//     仍调用它（例如关停流程里还有一个待处理的命令），此时必须安静地
//     返回错误/零值，而不是把整个进程带崩；
//  2. **场合过滤真的生效** —— 群里不能把别人的私聊原文打到聊天窗口
//     （知道 ≠ 能说，两轴模型）；
//  3. **写入→读回的往返不丢可见域信息** —— 宿主要能判断一条笔记
//     到底属于谁、能不能说。

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/app"
	"github.com/maibot/maibot/internal/notes"
	"github.com/maibot/maibot/internal/visibility"
)

// ---------------------------------------------------------------------------
// 共享运行时
// ---------------------------------------------------------------------------

var (
	sharedRTOnce sync.Once
	sharedRT     *Runtime
	sharedRTErr  error
	sharedRTDir  string
)

// sharedRuntime 返回整个测试包共用的运行时。
//
// 为什么整个包只起一个内核：internal/paths 与 internal/db 都是**进程级单例**
// （paths 用 sync.Once 冻结实例根目录，db 是全局单例），每个测试各起一个
// 内核会让它们抢同一个数据库文件，断言就会读到别的测试的数据。
//
// 实例目录用 os.MkdirTemp 而不是 t.TempDir：Windows 上日志/数据库文件在
// 进程退出前一直被占用，t.TempDir 的自动清理会因此失败（与 plugin/human
// 的测试采用同样的处理方式）。
func sharedRuntime(t *testing.T) *Runtime {
	t.Helper()
	sharedRTOnce.Do(func() {
		dir, err := os.MkdirTemp("", "wzai-agent-facade-*")
		if err != nil {
			sharedRTErr = err
			return
		}
		sharedRTDir = dir
		// 实例目录必须在第一次访问 paths 之前定下来，
		// 否则数据库会落在进程工作目录（污染仓库）。
		// 用新环境变量名（旧名 MAIBOT_* 只是弃用别名）。
		_ = os.Setenv(EnvInstanceDir, dir)
		_ = os.Setenv(EnvResourceDir, dir)
		sharedRT, sharedRTErr = Start(context.Background(), Options{
			InstanceDir:  dir,
			ResourceDir:  dir,
			DisableWebUI: true,
			Sender:       &fakeSender{},
		})
	})
	require.NoError(t, sharedRTErr, "启动内核失败")
	require.NotNil(t, sharedRT, "运行时不应为空")
	return sharedRT
}

// ---------------------------------------------------------------------------
// 1. 未启动 / 已关停：绝不 panic，且必须报错
// ---------------------------------------------------------------------------

// facadeCall 描述一次公开方法调用。
type facadeCall struct {
	name string
	// call 在给定的 Runtime 上调用一个公开方法。
	call func(rt *Runtime) error
	// wantError 为真表示该方法必须返回错误；
	// 为假表示该方法没有 error 返回值（无返回值/只返回零值的方法）。
	wantError bool
}

// runtimeCalls 枚举 Runtime 上**全部**公开方法。
//
// 覆盖表必须跟着公开 API 一起增长：新增公开方法时忘了加进来，
// 「未启动/已关停时会不会 panic」就又变成了盲区。
func runtimeCalls() []facadeCall {
	ctx := context.Background()
	return []facadeCall{
		{name: "AddNote", call: func(rt *Runtime) error {
			_, err := rt.AddNote(ctx, "fact", "c", "s1", "")
			return err
		}, wantError: true},
		{name: "ListNotes", call: func(rt *Runtime) error {
			_, err := rt.ListNotes(ctx, "", 10)
			return err
		}, wantError: true},
		{name: "ListNotesForAudience", call: func(rt *Runtime) error {
			_, err := rt.ListNotesForAudience(ctx, "", 10, visibility.Audience{}, false)
			return err
		}, wantError: true},
		{name: "CountNotes", call: func(rt *Runtime) error {
			_, err := rt.CountNotes(ctx)
			return err
		}, wantError: true},
		{name: "ConsolidateSkills", call: func(rt *Runtime) error {
			_, err := rt.ConsolidateSkills(true, 0)
			return err
		}, wantError: true},
		{name: "ListSkills", call: func(rt *Runtime) error {
			// 没有 error 返回值：只要求不 panic 且返回空结果。
			if got := rt.ListSkills("", 10); got != nil {
				return errors.New("未启动时应返回空技能列表")
			}
			return nil
		}},
		{name: "GetSkill", call: func(rt *Runtime) error {
			_, err := rt.GetSkill("x")
			return err
		}, wantError: true},
		{name: "AddTrigger", call: func(rt *Runtime) error {
			_, err := rt.AddTrigger(ctx, "once", "n", "s1", "do", nil, 0, "")
			return err
		}, wantError: true},
		{name: "ListTriggers", call: func(rt *Runtime) error {
			_, err := rt.ListTriggers(ctx, "s1")
			return err
		}, wantError: true},
		{name: "RemoveTrigger", call: func(rt *Runtime) error {
			_, err := rt.RemoveTrigger(ctx, 1)
			return err
		}, wantError: true},
		{name: "ApprovalEnabled", call: func(rt *Runtime) error {
			if rt.ApprovalEnabled() {
				return errors.New("未启动时审批门不应可用")
			}
			return nil
		}},
		{name: "ApprovalMode", call: func(rt *Runtime) error {
			if rt.ApprovalMode() != "" {
				return errors.New("未启动时审批模式应为空")
			}
			return nil
		}},
		{name: "ListPendingApprovals", call: func(rt *Runtime) error {
			if got := rt.ListPendingApprovals(); got != nil {
				return errors.New("未启动时不应有待审批项")
			}
			return nil
		}},
		{name: "ResolveApproval", call: func(rt *Runtime) error {
			if rt.ResolveApproval("id", true, false) {
				return errors.New("未启动时不应能审批")
			}
			return nil
		}},
		{name: "ListApprovalAllowlist", call: func(rt *Runtime) error {
			if got := rt.ListApprovalAllowlist(); got != nil {
				return errors.New("未启动时不应有允许列表")
			}
			return nil
		}},
		{name: "AddApprovalAllowlist", call: func(rt *Runtime) error {
			_, err := rt.AddApprovalAllowlist("cmd")
			return err
		}, wantError: true},
		{name: "RemoveApprovalAllowlist", call: func(rt *Runtime) error {
			return rt.RemoveApprovalAllowlist("sig")
		}, wantError: true},
		{name: "ApprovalAuditLog", call: func(rt *Runtime) error {
			if got := rt.ApprovalAuditLog(10); got != nil {
				return errors.New("未启动时不应有审计记录")
			}
			return nil
		}},
		{name: "SetSessionYolo", call: func(rt *Runtime) error {
			rt.SetSessionYolo("s1", true)
			return nil
		}},
		{name: "SessionYolo", call: func(rt *Runtime) error {
			if rt.SessionYolo("s1") {
				return errors.New("未启动时不应有 Yolo 状态")
			}
			return nil
		}},
		{name: "MemorySearch", call: func(rt *Runtime) error {
			_, err := rt.MemorySearch(ctx, "q", 5)
			return err
		}, wantError: true},
		{name: "RunTask", call: func(rt *Runtime) error {
			_, err := rt.RunTask(ctx, "task")
			return err
		}, wantError: true},
		{name: "RunTaskWithTools", call: func(rt *Runtime) error {
			_, err := rt.RunTaskWithTools(ctx, "task", nil)
			return err
		}, wantError: true},
		{name: "Review", call: func(rt *Runtime) error {
			_, err := rt.Review(ctx, "s1", "focus")
			return err
		}, wantError: true},
		{name: "Inject", call: func(rt *Runtime) error {
			return rt.Inject(ctx, InboundMessage{Adapter: "onebotv11", UserID: "u1", Text: "hi"})
		}, wantError: true},
		{name: "AddOperator", call: func(rt *Runtime) error {
			rt.AddOperator("onebotv11", "u1")
			return nil
		}},
	}
}

// TestFacadeUnstartedRuntimeNeverPanics 验证「未启动」的内核不会 panic，
// 并且必须明确报错（而不是静默返回一个看起来正常的空结果）。
//
// 插件可能在内核起来之前就收到了命令；把「内核没跑」伪装成「没有数据」，
// 会让宿主以为用户确实什么都没记 —— 那是静默丢数据。
func TestFacadeUnstartedRuntimeNeverPanics(t *testing.T) {
	// 三种「没起来」：nil 接收者、零值 Runtime（sys == nil）、以及空实例目录。
	runtimes := []struct {
		name string
		rt   *Runtime
	}{
		{name: "nil接收者", rt: nil},
		{name: "零值Runtime", rt: &Runtime{}},
	}
	for _, rcase := range runtimes {
		t.Run(rcase.name, func(t *testing.T) {
			for _, tc := range runtimeCalls() {
				t.Run(tc.name, func(t *testing.T) {
					var err error
					require.NotPanics(t, func() {
						err = tc.call(rcase.rt)
					}, "%s 在未启动的内核上不应 panic", tc.name)
					if tc.wantError {
						require.Error(t, err, "%s 在未启动的内核上应返回错误", tc.name)
						assert.ErrorIs(t, err, ErrRuntimeNotStarted,
							"%s 应返回 ErrRuntimeNotStarted", tc.name)
					} else {
						require.NoError(t, err, "%s 在未启动的内核上不应报错", tc.name)
					}
				})
			}
		})
	}
}

// TestFacadeStoppedRuntimeNeverPanics 验证「已关停」的内核不会 panic，
// 并且返回明确的「已停止」错误。
//
// 关停之后数据库已关闭、审批门已失效；此时继续放行调用只会得到
// 「database is closed」这类难以定位的底层错误，甚至读到半关闭的资源。
func TestFacadeStoppedRuntimeNeverPanics(t *testing.T) {
	// 直接构造一个「已关停」的 Runtime：sys 非空（区分于「未启动」），
	// 但 stopped 标记为真（走的是关停后的分支）。
	rt := &Runtime{sys: app.New(), stopped: true}
	for _, tc := range runtimeCalls() {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() {
				err = tc.call(rt)
			}, "%s 在已关停的内核上不应 panic", tc.name)
			if tc.wantError {
				require.Error(t, err, "%s 在已关停的内核上应返回错误", tc.name)
				assert.ErrorIs(t, err, ErrRuntimeStopped,
					"%s 应返回 ErrRuntimeStopped", tc.name)
			} else {
				require.NoError(t, err, "%s 在已关停的内核上不应报错", tc.name)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. 场合过滤（守嘴机制在公开 API 上的落点）
// ---------------------------------------------------------------------------

// TestFacadeNoteAudienceVisibility 验证场合过滤与可引用标记。
//
// 这是守嘴机制在公开 API 上的落点：
//   - 同一会话私聊里写的**私密**笔记，在那个会话里**可以引用**；
//   - 到了别的场合（另一个私聊 / 群里），agent **仍然知道**它（不失忆），
//     但 Quotable=false；
//   - 开了强制过滤（enforceQuotable）时，非本场合的笔记**根本拿不到**。
func TestFacadeNoteAudienceVisibility(t *testing.T) {
	ctx := context.Background()
	rt := sharedRuntime(t)

	// 造一条**私密**笔记，归属另一个用户的私聊会话。
	// 公开 DTO 里没有「写私密笔记」的入口（AddNote 只能写会话级笔记），
	// 所以这里直接用内部笔记服务造数据。
	svc := rt.notesService()
	require.NotNil(t, svc, "笔记服务应可用")
	const marker = "FACADE-PRIVATE-MARKER"
	id, err := svc.AddScoped(ctx, notes.KindFact, marker, "sess-other-user",
		visibility.ScopePrivate, "facade", 3)
	require.NoError(t, err, "写入私密笔记失败")
	require.NotZero(t, id)

	// findMarker 在结果里找出标记笔记。
	findMarker := func(rows []Note) []Note {
		var out []Note
		for _, row := range rows {
			if row.Content == marker {
				out = append(out, row)
			}
		}
		return out
	}

	cases := []struct {
		name            string
		aud             visibility.Audience
		enforceQuotable bool
		wantQuotable    bool
		wantVisible     bool
	}{
		{
			name:         "自己的私聊会话可引用",
			aud:          visibility.Audience{SessionID: "sess-other-user", UserID: "owner"},
			wantQuotable: true,
			wantVisible:  true,
		},
		{
			name:         "别人的私聊会话只知道不能说",
			aud:          visibility.Audience{SessionID: "sess-mine", UserID: "me"},
			wantQuotable: false,
			wantVisible:  true,
		},
		{
			name:         "群里只知道不能说",
			aud:          visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "me"},
			wantQuotable: false,
			wantVisible:  true,
		},
		{
			name:            "别人的私聊会话强制过滤后拿不到",
			aud:             visibility.Audience{SessionID: "sess-mine", UserID: "me"},
			enforceQuotable: true,
			wantQuotable:    false,
			wantVisible:     false,
		},
		{
			name:            "群里强制过滤后拿不到",
			aud:             visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "me"},
			enforceQuotable: true,
			wantQuotable:    false,
			wantVisible:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 列表路径
			rows, err := rt.ListNotesForAudience(ctx, "", 50, tc.aud, tc.enforceQuotable)
			require.NoError(t, err)
			found := findMarker(rows)
			if tc.wantVisible {
				require.Len(t, found, 1, "该场合应能召回到这条私密笔记")
				assert.Equal(t, tc.wantQuotable, found[0].Quotable, "可引用标记不符")
			} else {
				assert.Empty(t, found, "强制过滤时不应拿到不可引用的笔记")
			}

			// 检索路径：口径必须与列表路径完全一致。
			rows, err = rt.ListNotesForAudience(ctx, marker, 50, tc.aud, tc.enforceQuotable)
			require.NoError(t, err)
			found = findMarker(rows)
			if tc.wantVisible {
				require.Len(t, found, 1, "检索路径应与列表路径口径一致")
				assert.Equal(t, tc.wantQuotable, found[0].Quotable, "可引用标记不符")
			} else {
				assert.Empty(t, found, "强制过滤时检索路径也不应拿到")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. 写入 → 读回的往返
// ---------------------------------------------------------------------------

// TestFacadeListAndSearchAgreeOnAudience 验证「列」与「搜」两条路径的场合口径一致。
//
// internal/notes 的 List 在 aud 为零值时会回退到 ctx 里的场合，
// 而 Search 收到显式 aud 后就不再回退 —— 两条路径的守嘴口径会分叉，
// 表现为「列表里看不到、检索里能看到」。门面上必须先归一化场合再分派。
func TestFacadeListAndSearchAgreeOnAudience(t *testing.T) {
	ctx := context.Background()
	rt := sharedRuntime(t)

	const marker = "FACADE-PARITY-MARKER"
	id, err := rt.AddNote(ctx, "fact", marker, "sess-parity", "facade")
	require.NoError(t, err)
	require.NotZero(t, id)

	// aud 传零值：场合只能来自 ctx。
	groupCtx := visibility.WithAudience(ctx, visibility.Audience{
		IsGroup: true, SessionID: "group-parity", UserID: "u1",
	})

	listed, err := rt.ListNotesForAudience(groupCtx, "", 50, visibility.Audience{}, false)
	require.NoError(t, err)
	found := false
	for _, row := range listed {
		if row.Content == marker {
			found = true
			assert.False(t, row.Quotable, "群里的会话笔记不可直接引用")
		}
	}
	assert.True(t, found, "列表路径应能召回到这条笔记")

	searched, err := rt.ListNotesForAudience(groupCtx, marker, 50, visibility.Audience{}, false)
	require.NoError(t, err)
	require.Len(t, searched, 1, "检索路径应与列表路径口径一致")
	assert.Equal(t, marker, searched[0].Content)
	assert.False(t, searched[0].Quotable, "群里的会话笔记不可直接引用")
}

// TestFacadeNoteRoundTripKeepsVisibility 验证写入→读回的往返不丢可见域信息。
//
// 守嘴的两轴模型要求宿主同时拿到「可见域」和「能不能说」：
// 只有 Quotable 而没有 Scope/SessionID/OwnerUserID，宿主就分不清
// 「这是公开笔记」和「这是别人的私聊笔记」，只能二选一地全说或全不说。
func TestFacadeNoteRoundTripKeepsVisibility(t *testing.T) {
	ctx := context.Background()
	rt := sharedRuntime(t)

	const marker = "FACADE-ROUNDTRIP-MARKER"
	const sessionID = "sess-roundtrip"
	id, err := rt.AddNote(ctx, "fact", marker, sessionID, "facade")
	require.NoError(t, err, "写入笔记失败")
	require.NotZero(t, id)

	// 同一会话读回：可引用，且可见域信息完整。
	rows, err := rt.ListNotesForAudience(ctx, marker, 20,
		visibility.Audience{SessionID: sessionID, UserID: "u1"}, false)
	require.NoError(t, err)
	require.Len(t, rows, 1, "应能读回刚写入的笔记")
	got := rows[0]
	assert.Equal(t, id, got.ID, "ID 不应改变")
	assert.Equal(t, marker, got.Content, "内容不应改变")
	assert.True(t, got.Quotable, "同一会话内应可直接引用")
	assert.Equal(t, string(visibility.ScopeSession), got.Scope, "可见域应透传给调用方")
	assert.Equal(t, sessionID, got.SessionID, "归属会话应透传给调用方")

	// 换到别的场合读回：仍然知道（不失忆），但不能说。
	rows, err = rt.ListNotesForAudience(ctx, marker, 20,
		visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "u1"}, false)
	require.NoError(t, err)
	require.Len(t, rows, 1, "群里 agent 仍应知道这条笔记（不失忆）")
	assert.False(t, rows[0].Quotable, "群里的会话笔记不可直接引用")

	// 强制过滤：拿不到。
	rows, err = rt.ListNotesForAudience(ctx, marker, 20,
		visibility.Audience{IsGroup: true, SessionID: "group-1", UserID: "u1"}, true)
	require.NoError(t, err)
	assert.Empty(t, rows, "强制可引用模式下群里不应拿到会话笔记")

	// 不带场合的 ListNotes：能拿到，但必须标注为不可引用
	//（没有场合就没有「可说」的依据）。
	rows, err = rt.ListNotes(ctx, marker, 20)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].Quotable, "没有场合时不应默认可引用")
	assert.Equal(t, string(visibility.ScopeSession), rows[0].Scope, "可见域应透传给调用方")
}

// ---------------------------------------------------------------------------
// 4. 真实关停之后的行为
// ---------------------------------------------------------------------------

// TestFacadeAfterRealStop 验证真实关停之后，门面不再接受调用。
//
// 这是本文件里最后一个用到运行时的用例：它会真的把内核关掉，
// 因此必须放在最后（关停后数据库句柄被释放，后续用例无法再读写）。
func TestFacadeAfterRealStop(t *testing.T) {
	rt := sharedRuntime(t)

	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, rt.Stop(stopCtx), "关停内核失败")

	status := rt.Status()
	assert.False(t, status.Running, "关停后 Status.Running 应为 false")

	for _, tc := range runtimeCalls() {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() {
				err = tc.call(rt)
			}, "%s 在已关停的内核上不应 panic", tc.name)
			if tc.wantError {
				require.Error(t, err, "%s 在已关停的内核上应返回错误", tc.name)
				assert.ErrorIs(t, err, ErrRuntimeStopped,
					"%s 应返回 ErrRuntimeStopped", tc.name)
			} else {
				require.NoError(t, err, "%s 在已关停的内核上不应报错", tc.name)
			}
		})
	}
}

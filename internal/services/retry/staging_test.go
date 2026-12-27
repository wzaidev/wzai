package retry

// 分段正文暂存 + 续传计划的测试。
//
// 钉住两条硬规则：
//
//  1. **正文不进 outcome** —— outcome 里只有 SegmentRef（序号/标识/长度）
//     + 一个不透明 token；**正文一个字都不许出现在 outcome 的序列化结果里**；
//  2. **续传只发剩下的段** —— 已送达的段（Segments 之前的）**绝不重发**；
//     暂存缺失/过期 ⇒ **不可续传**（fail closed ⇒ 不重发、不猜内容）。
//
// ⚠️ 本文件**不使用固定 sleep**：过期用注入的时钟推进（确定性、有界）。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSegmentStagingKeepsBodiesOutOfOutcome 验证正文**只**活在暂存里。
//
// 表驱动覆盖三类情形：
//   - 正常暂存 ⇒ outcome 序列化结果里**没有正文**；
//   - 单段超长 ⇒ 拒绝暂存（⇒ 不可续传）；
//   - 正文含任意字节（含分隔控制符）⇒ 仍能**原样**取回（段边界不被破坏）。
//
// 关键断言：把 outcome 序列化后，**不得包含任何一段的正文**。
func TestSegmentStagingKeepsBodiesOutOfOutcome(t *testing.T) {
	cases := []struct {
		name string
		// bodies 是要暂存的各段正文。
		bodies []string
		// maxSegmentBytes 是单段长度上限（<=0 用默认）。
		maxSegmentBytes int
		// maxEntries 是暂存条数上限（<=0 用默认）。
		maxEntries int
		// wantErr 表示是否应当报错。
		wantErr bool
	}{
		{
			name:    "正常暂存",
			bodies:  []string{"第一段正文", "第二段正文", "第三段正文"},
			wantErr: false,
		},
		{
			name:            "单段超长 ⇒ 拒绝暂存",
			bodies:          []string{"短", strings.Repeat("长", 100)},
			maxSegmentBytes: 10,
			wantErr:         true,
		},
		{
			name:    "正文含控制符 ⇒ 段边界不破坏",
			bodies:  []string{"带\x1f控制符的正文", "第二段"},
			wantErr: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			staging := NewSegmentStaging(time.Minute, tc.maxEntries, tc.maxSegmentBytes)

			token, refs, err := staging.Put(tc.bodies)
			if tc.wantErr {
				require.Error(t, err, "应当报错")
				assert.Empty(t, token, "失败时不得给出 token")
				return
			}
			require.NoError(t, err, "暂存应当成功")
			require.NotEmpty(t, token, "必须给出 token")
			require.Len(t, refs, len(tc.bodies), "引用条数必须与段数一致")

			// ① 引用**只有**序号/标识/长度 —— 没有正文。
			for i, ref := range refs {
				assert.Equal(t, i, ref.Index, "段序号必须正确")
				assert.NotEmpty(t, ref.ID, "段标识不能为空")
				assert.Equal(t, len(tc.bodies[i]), ref.Length, "段长度必须正确")
				assert.NotContains(t, ref.ID, tc.bodies[i], "段标识不得含正文")
			}

			// ② **正文绝不出现在 outcome 的序列化结果里**。
			outcome := contracts.DeliveryOutcome{
				Kind:        contracts.DeliveryFailedAmbiguous,
				Segments:    1,
				Total:       len(tc.bodies),
				SegmentRefs: refs,
				ResumeToken: token,
			}
			encoded, err := json.Marshal(outcome)
			require.NoError(t, err, "outcome 应当能序列化")
			for _, body := range tc.bodies {
				assert.NotContains(t, string(encoded), body,
					"outcome 的 JSON 里不得出现段正文")
			}

			// ③ 但正文**确实**在暂存里（能原样取回来）。
			bodies, gotRefs, err := staging.Get(token)
			require.NoError(t, err, "应当能取回暂存")
			assert.Equal(t, tc.bodies, bodies, "取回的正文必须与存入的一致")
			assert.Equal(t, refs, gotRefs, "取回的引用必须与存入的一致")
		})
	}

	// 暂存条数上限：放满之后再放 ⇒ 淘汰最老（而不是无限增长）。
	t.Run("条数上限 ⇒ 淘汰最老，不无限增长", func(t *testing.T) {
		staging := NewSegmentStaging(time.Minute, 2, 1024)
		first, _, err := staging.Put([]string{"第一条"})
		require.NoError(t, err)
		_, _, err = staging.Put([]string{"第二条"})
		require.NoError(t, err)
		_, _, err = staging.Put([]string{"第三条"})
		require.NoError(t, err)
		assert.LessOrEqual(t, staging.Len(), 2, "暂存条数不得超过上限")
		// 最老的已被淘汰 ⇒ 取不到。
		_, _, err = staging.Get(first)
		require.Error(t, err, "最老的暂存应当已被淘汰")
	})
}

// TestBuildResumePlanReturnsOnlyRemainingSegments 验证续传计划**只含剩下的段**。
//
// 表驱动覆盖：
//   - 部分投递（已发 1 段 / 共 3 段）⇒ 计划只含**剩下 2 段**；
//   - 整条都没发出去（Segments=0）⇒ 计划含**全部**段；
//   - 全部已送达（Segments=总段数）⇒ 不可续传；
//   - 暂存**过期** ⇒ 不可续传（fail closed）✓；
//   - 暂存**缺失** ⇒ 不可续传（fail closed）✓；
//   - token 与段引用**对不上** ⇒ 不可续传 ✓；
//   - 缺 token / 缺 refs ⇒ 不可续传 ✓。
func TestBuildResumePlanReturnsOnlyRemainingSegments(t *testing.T) {
	cases := []struct {
		name string
		// bodies 是暂存里的各段正文。
		bodies []string
		// segments 是"已成功发出"的段数。
		segments int
		// dropToken 表示模拟 token 失效（暂存取不到）。
		dropToken bool
		// expire 表示把暂存的时钟推进到 TTL 之后（模拟过期，**不 sleep**）。
		expire bool
		// omitToken 表示不填 token。
		omitToken bool
		// omitRefs 表示不填段引用。
		omitRefs bool
		// foreignRefs 表示塞一份**别的批次**的段引用（token 与 refs 对不上）。
		foreignRefs bool
		// wantResumable 是期望的"可否续传"。
		wantResumable bool
		// wantBodies 是期望续传出去的正文（顺序即段序）。
		wantBodies []string
	}{
		{
			name:          "部分投递（已发 1 段 / 共 3 段）⇒ 只续传剩下 2 段",
			bodies:        []string{"第1段", "第2段", "第3段"},
			segments:      1,
			wantResumable: true,
			wantBodies:    []string{"第2段", "第3段"},
		},
		{
			name:          "整条都没发出去 ⇒ 续传全部段",
			bodies:        []string{"第1段", "第2段"},
			segments:      0,
			wantResumable: true,
			wantBodies:    []string{"第1段", "第2段"},
		},
		{
			name:          "全部已送达 ⇒ 不可续传",
			bodies:        []string{"第1段", "第2段"},
			segments:      2,
			wantResumable: false,
		},
		{
			name:          "暂存已过期 ⇒ 不可续传（fail closed）",
			bodies:        []string{"第1段", "第2段"},
			segments:      1,
			expire:        true,
			wantResumable: false,
		},
		{
			name:          "暂存已失效 ⇒ 不可续传（fail closed）",
			bodies:        []string{"第1段", "第2段"},
			segments:      1,
			dropToken:     true,
			wantResumable: false,
		},
		{
			name:          "没有 token ⇒ 不可续传",
			bodies:        []string{"第1段", "第2段"},
			segments:      1,
			omitToken:     true,
			wantResumable: false,
		},
		{
			name:          "没有段引用 ⇒ 不可续传",
			bodies:        []string{"第1段", "第2段"},
			segments:      1,
			omitRefs:      true,
			wantResumable: false,
		},
		{
			name:          "token 与段引用对不上 ⇒ 不可续传",
			bodies:        []string{"第1段", "第2段"},
			segments:      1,
			foreignRefs:   true,
			wantResumable: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			staging := NewSegmentStaging(time.Minute, 16, 1024)
			// 注入时钟 ⇒ 过期可以确定性触发，**不用 sleep**。
			clock := time.Unix(1_700_000_000, 0)
			staging.now = func() time.Time { return clock }

			token, refs, err := staging.Put(tc.bodies)
			require.NoError(t, err, "暂存应当成功")

			outcome := contracts.DeliveryOutcome{
				Kind:        contracts.DeliveryFailedAmbiguous,
				Segments:    tc.segments,
				Total:       len(tc.bodies),
				SegmentRefs: refs,
				ResumeToken: token,
			}
			if tc.omitToken {
				outcome.ResumeToken = ""
			}
			if tc.omitRefs {
				outcome.SegmentRefs = nil
			}
			if tc.foreignRefs {
				_, otherRefs, err := staging.Put([]string{"别的批次"})
				require.NoError(t, err)
				outcome.SegmentRefs = otherRefs
			}
			if tc.dropToken {
				staging.Drop(token)
			}
			if tc.expire {
				// 把时钟推过 TTL（确定性，无 sleep）。
				clock = clock.Add(2 * time.Minute)
			}

			plan := BuildResumePlan(outcome, staging)
			assert.Equal(t, tc.wantResumable, plan.Resumable, "可否续传判断不符")
			if !tc.wantResumable {
				assert.NotEmpty(t, plan.Reason, "不可续传必须给出原因")
				assert.Empty(t, plan.Bodies, "不可续传时不得带任何正文")
				return
			}

			// 续传出去的**只有剩下的段** ✓。
			assert.Equal(t, tc.wantBodies, plan.Bodies, "续传必须只含剩下的段")
			assert.Equal(t, len(tc.wantBodies), len(plan.Refs), "引用条数必须与正文条数一致")
			for i, ref := range plan.Refs {
				assert.Equal(t, tc.segments+i, ref.Index, "续传段的序号必须接得上")
			}

			// 续传成功 ⇒ 暂存被回收（正文不再占内存）。
			var sent []string
			err = Resume(context.Background(), "s1", plan, staging,
				func(_ context.Context, _ string, bodies []string) error {
					sent = bodies
					return nil
				})
			require.NoError(t, err, "续传应当成功")
			assert.Equal(t, tc.wantBodies, sent, "续传出去的内容必须是剩下的段")
			assert.Equal(t, 0, staging.Len(), "续传成功后暂存应当被回收")
		})
	}

	// 续传**失败** ⇒ 保留暂存（还能再试一次）。
	t.Run("续传失败 ⇒ 保留暂存", func(t *testing.T) {
		staging := NewSegmentStaging(time.Minute, 16, 1024)
		token, refs, err := staging.Put([]string{"第1段", "第2段"})
		require.NoError(t, err)
		outcome := contracts.DeliveryOutcome{
			Kind:        contracts.DeliveryFailedAmbiguous,
			Segments:    1,
			Total:       2,
			SegmentRefs: refs,
			ResumeToken: token,
		}
		plan := BuildResumePlan(outcome, staging)
		require.True(t, plan.Resumable, "应当可续传")

		err = Resume(context.Background(), "s1", plan, staging,
			func(context.Context, string, []string) error {
				return errors.New("平台又挂了")
			})
		require.Error(t, err, "续传失败应当报错")
		assert.Equal(t, 1, staging.Len(), "续传失败后暂存应当保留（还能再试）")
	})
}

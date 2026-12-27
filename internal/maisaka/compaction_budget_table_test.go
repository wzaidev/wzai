package maisaka

// token 预算压缩的**边界表驱动**测试。
//
// 覆盖压缩触发点的全部边界：
//   - 大窗口：50% 基础触发点；
//   - 小窗口（< 512K）：抬到 75%；
//   - 64K 上下文地板：地板生效时再被 85% 预算封顶；
//   - 退化输入：零窗口 / 负窗口 / 输出预留超过窗口。
//
// 所有期望值都按**代码实际行为**计算（不是按注释照抄），
// 每一行都注明了推导过程，改动阈值公式时这里会立刻报警。

import (
	"math"
	"testing"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompactionTokenBudgetThresholds 表驱动验证压缩触发点的边界行为。
func TestCompactionTokenBudgetThresholds(t *testing.T) {
	cases := []struct {
		name              string
		contextLength     int
		maxOutputTokens   int
		thresholdPercent  float64
		wantThreshold     int
		wantTriggerReason string
	}{
		{
			// 大窗口：50% 基础触发点，不受 64K 地板影响。
			// budget = 1,000,000 - 100,000 = 900,000；900,000 × 0.5 = 450,000。
			name:              "大窗口走 50% 基础触发点",
			contextLength:     1_000_000,
			maxOutputTokens:   100_000,
			thresholdPercent:  DefaultThresholdPercent,
			wantThreshold:     450_000,
			wantTriggerReason: "50% × 900,000 = 450,000，且 450,000 > 64K 地板",
		},
		{
			// 恰好 512K：**不算**小窗口（判定是 < 512K），保持 50%。
			// budget = 512,000；512,000 × 0.5 = 256,000。
			name:              "窗口恰好 512K 不抬价",
			contextLength:     SmallContextWindowLimit,
			maxOutputTokens:   0,
			thresholdPercent:  DefaultThresholdPercent,
			wantThreshold:     256_000,
			wantTriggerReason: "512,000 不满足 < 512K，保持 50%",
		},
		{
			// 512K - 1：进入小窗口，抬到 75%。
			// budget = 511,999；511,999 × 0.75 = 383,999.25 → 383,999。
			name:              "窗口略小于 512K 抬到 75%",
			contextLength:     SmallContextWindowLimit - 1,
			maxOutputTokens:   0,
			thresholdPercent:  DefaultThresholdPercent,
			wantThreshold:     383_999,
			wantTriggerReason: "511,999 < 512K → 75%",
		},
		{
			// 64K 地板生效：pctValue = 48,000 < 64,000 → 地板抬到 64,000，
			// 但 64,000 > 85% 预算 (54,400) → 用 max(48,000, 54,400) = 54,400。
			name:              "窗口恰好 64K 时地板被 85% 封顶",
			contextLength:     MinimumContextLength,
			maxOutputTokens:   0,
			thresholdPercent:  DefaultThresholdPercent,
			wantThreshold:     54_400,
			wantTriggerReason: "地板 64,000 > 85% 预算 54,400 → 取 54,400",
		},
		{
			// 64K - 1：budget = 63,999；pctValue = 47,999；地板 64,000；
			// 85% 预算 = 54,399 → 取 54,399。
			name:              "窗口略小于 64K 时地板被 85% 封顶",
			contextLength:     MinimumContextLength - 1,
			maxOutputTokens:   0,
			thresholdPercent:  DefaultThresholdPercent,
			wantThreshold:     54_399,
			wantTriggerReason: "地板 64,000 > 85% 预算 54,399 → 取 54,399",
		},
		{
			// 输出预留超过窗口 → 有效窗口 = 整个窗口 = 1,000；
			// pctValue = 750；地板 64,000；85% 预算 = 850 → 取 850。
			name:              "输出预留超过窗口时按整窗计算",
			contextLength:     1_000,
			maxOutputTokens:   5_000,
			thresholdPercent:  DefaultThresholdPercent,
			wantThreshold:     850,
			wantTriggerReason: "预留超窗 → budget=1,000；地板被 85%(850) 封顶",
		},
		{
			// 零窗口 → 不可达 → 返回 0（不触发）。
			name:              "零窗口不触发",
			contextLength:     0,
			maxOutputTokens:   0,
			thresholdPercent:  DefaultThresholdPercent,
			wantThreshold:     0,
			wantTriggerReason: "budget ≤ 0 → 返回 0",
		},
		{
			// 负窗口 → 同上，返回 0，且不得 panic。
			name:              "负窗口不触发",
			contextLength:     -1_000,
			maxOutputTokens:   0,
			thresholdPercent:  DefaultThresholdPercent,
			wantThreshold:     0,
			wantTriggerReason: "budget ≤ 0 → 返回 0",
		},
		{
			// thresholdPercent = 0 → 按默认 50% 处理。
			name:              "触发比例为 0 时回退默认 50%",
			contextLength:     1_000_000,
			maxOutputTokens:   0,
			thresholdPercent:  0,
			wantThreshold:     500_000,
			wantTriggerReason: "比例 ≤ 0 → 用默认 0.5",
		},
		{
			// thresholdPercent = 1 → pctValue = 整个窗口 → 不可达 → 退到 85%。
			name:              "触发比例为 1 时退到 85%",
			contextLength:     1_000_000,
			maxOutputTokens:   0,
			thresholdPercent:  1,
			wantThreshold:     850_000,
			wantTriggerReason: "pctValue = 整窗 → 不可达 → 退到 85%(850,000)",
		},
		{
			// 极大窗口：比例 = 1 时也不能因 int64 溢出算出负阈值。
			//
			// 注意期望值用的是 **float64 舍入后**的结果：阈值由浮点运算得出，
			// 而 float64 在 2^63 量级无法精确表示 int64（MaxInt64 会被舍入成 2^63），
			// 所以精确的「(MaxInt64 × 0.85) 向下取整」这个整数是算不出来的。
			// 这里真正要守的不变量是「不得溢出成负数」与「不得超过有效窗口」，
			// 两者在下面单独断言。
			name:              "极大窗口不溢出",
			contextLength:     math.MaxInt64,
			maxOutputTokens:   0,
			thresholdPercent:  1,
			wantThreshold:     7_839_866_231_326_559_232, // floor(float64(MaxInt64) × 0.85)
			wantTriggerReason: "int64 上限附近不得溢出成负数",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeThresholdTokens(tc.contextLength, tc.maxOutputTokens, tc.thresholdPercent)
			assert.Equal(t, tc.wantThreshold, got, "触发点不符：%s", tc.wantTriggerReason)

			// 触发点永远不能为负（负数会让比较恒假，压缩彻底失效）。
			assert.GreaterOrEqual(t, got, 0, "触发点不得为负")

			// 有效窗口已知时，触发点不得超过窗口本身。
			budget := EffectiveInputWindow(tc.contextLength, tc.maxOutputTokens)
			if budget > 0 {
				assert.LessOrEqual(t, got, budget, "触发点不得超过有效窗口")
			}
		})
	}
}

// TestCompactionBudgetNeverExceedsCap 验证预算封顶与触发判定的一致性。
//
// 两件事：
//  1. 无论已用 token 多少，触发点恒 ≤ 85% 预算（地板生效时），
//     且判定在阈值处**单调**：低于不触发、达到即触发；
//  2. 压缩窗口计划内部自洽：可压缩区非负、头尾保护区被尊重。
func TestCompactionBudgetNeverExceedsCap(t *testing.T) {
	// ---- 1. 触发点与封顶 ----
	contextLengths := []int{
		1_000,                    // 极小窗口
		MinimumContextLength,     // 地板边界
		MinimumContextLength - 1, // 地板边界下侧
		100_000,                  // 典型小窗口
		SmallContextWindowLimit - 1,
		SmallContextWindowLimit,
		1_000_000, // 大窗口
	}

	for _, contextLength := range contextLengths {
		threshold := ComputeThresholdTokens(contextLength, 0, DefaultThresholdPercent)
		budget := EffectiveInputWindow(contextLength, 0)
		require.Greater(t, budget, 0, "窗口应有效")
		require.Greater(t, threshold, 0, "有效窗口的触发点应 ≥ 1")

		// 触发点不得超过整个窗口。
		assert.LessOrEqual(t, threshold, budget,
			"窗口 %d：触发点 %d 超过有效窗口 %d", contextLength, threshold, budget)

		// 地板生效时（预算小到 64K 地板会超 85%）必须被 85% 封顶。
		cap := int(float64(budget) * 0.85)
		if cap < MinimumContextLength {
			// 地板生效：取 max(百分比值, 85%)，因此 ≤ 85% 预算。
			assert.LessOrEqual(t, threshold, cap,
				"窗口 %d：地板生效时触发点 %d 应被 85%% 预算 %d 封顶", contextLength, threshold, cap)
		}

		// 判定单调：低于阈值不触发，达到/超过阈值必触发。
		assert.False(t, ShouldCompactByTokens(threshold-1, threshold),
			"窗口 %d：低于阈值不应触发", contextLength)
		assert.True(t, ShouldCompactByTokens(threshold, threshold),
			"窗口 %d：达到阈值应触发", contextLength)
		assert.True(t, ShouldCompactByTokens(threshold+1, threshold),
			"窗口 %d：超过阈值应触发", contextLength)

		// 已用 token 越多，判定只会从"不触发"翻到"触发"，不会来回跳。
		for used := 0; used <= budget; used += budget / 8 {
			triggered := ShouldCompactByTokens(used, threshold)
			if used < threshold {
				assert.False(t, triggered, "窗口 %d：已用 %d < 阈值 %d 不应触发", contextLength, used, threshold)
			} else {
				assert.True(t, triggered, "窗口 %d：已用 %d ≥ 阈值 %d 应触发", contextLength, used, threshold)
			}
		}
	}

	// ---- 2. 压缩窗口计划自洽 ----
	history := make([]maisakaCtx.Message, 0, 40)
	for i := 0; i < 40; i++ {
		history = append(history, userMsg("边界消息 "+testItoa(i)))
	}

	window := PlanCompactionWindow(history, DefaultProtectFirstN, DefaultProtectLastN)
	require.Greater(t, window.CompressEnd, window.CompressStart, "长会话应规划出可压缩区")

	// 可压缩区非负。
	assert.GreaterOrEqual(t, window.CompressEnd-window.CompressStart, 0, "可压缩区长度不得为负")

	// 头部保护区被尊重（起点只会向后对齐，不会侵入头部）。
	assert.GreaterOrEqual(t, window.CompressStart, DefaultProtectFirstN,
		"压缩起点不得侵入头部保护区")

	// 尾部保护区被尊重（终点只会向前对齐，不会侵入尾部）。
	assert.LessOrEqual(t, window.CompressEnd, len(history)-DefaultProtectLastN,
		"压缩终点不得侵入尾部保护区")

	// 计划落地后头尾仍然完整。
	compressed := CompressMiddle(history, window, "边界摘要", maisakaCtx.NewConversationState())
	assert.Equal(t, DefaultProtectFirstN+1+(len(history)-DefaultProtectLastN), len(compressed),
		"压缩后应为 头部 + 1 条摘要 + 尾部")
	assert.Equal(t, "边界消息 0", compressed[0].ProcessedPlainText(), "头部首条应保持不变")
	assert.Equal(t, "边界消息 "+testItoa(len(history)-1), compressed[len(compressed)-1].ProcessedPlainText(),
		"尾部末条应保持不变")
}

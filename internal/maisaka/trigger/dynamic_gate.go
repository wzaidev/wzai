package trigger

// 本文件移植 src/maisaka/turn_trigger/dynamic_gate.py。
//
// 按回复频率动态调整 Planner 放行阈值：让窗口内实际的 reply 次数贴近
// "不设门控时预计的 reply 次数 × 回复频率"。

import (
	"fmt"
	"sort"
)

// ReplyWindowSeconds 统计预计回复数与实际回复数的滑动窗口长度。
const ReplyWindowSeconds = 3600.0

// ForcedTurnExpectedReplies 一次 @ 强制触发预计产生的 reply 次数（拟合均值）。
const ForcedTurnExpectedReplies = 0.91

// MinWindowScoreCount 窗口内已评分的批次少于该值时，改用离线静态阈值表。
const MinWindowScoreCount = 20

// VirtualRoundSeconds 估算"不设门控时 Planner 会判定几次"所用的轮次时长。
const VirtualRoundSeconds = 40.0

// MaxCountedMessageIDs 已计入预计回复数的消息 ID 最多保留多少个。
const MaxCountedMessageIDs = 2000

// staticKeepRatioThresholds 离线统计：保留比例对应的概率阈值。
var staticKeepRatioThresholds = []struct {
	Ratio     float64
	Threshold float64
}{
	{0.0, 1.0},
	{0.1, 0.605},
	{0.2, 0.482},
	{0.3, 0.430},
	{0.4, 0.376},
	{0.5, 0.336},
	{0.6, 0.313},
	{0.7, 0.290},
	{0.8, 0.250},
	{0.9, 0.206},
	{1.0, 0.0},
}

// staticThreshold 按离线统计表线性插值出保留比例对应的概率阈值。
func staticThreshold(keepRatio float64) float64 {
	for i := 0; i < len(staticKeepRatioThresholds)-1; i++ {
		low := staticKeepRatioThresholds[i]
		high := staticKeepRatioThresholds[i+1]
		if keepRatio <= high.Ratio {
			progress := 0.0
			if high.Ratio != low.Ratio {
				progress = (keepRatio - low.Ratio) / (high.Ratio - low.Ratio)
			}
			return low.Threshold + (high.Threshold-low.Threshold)*progress
		}
	}
	return 0.0
}

// GateDecision 是动态门控的一次判定，对应 DynamicGateDecision。
type GateDecision struct {
	ShouldTrigger   bool
	Probability     float64
	Threshold       float64
	ExpectedReplies float64 // 窗口内不设门控时预计的 reply 次数
	TargetReplies   float64 // 窗口内按回复频率折算后的目标 reply 次数
	ActualReplies   int     // 窗口内实际的 reply 次数
	KeepRatio       float64 // 当前允许保留的主动回复比例
}

// Detail 返回判定详情，对应 Python 的 DynamicGateDecision.detail。
func (d GateDecision) Detail() string {
	return formatGateDetail(d)
}

// DynamicReplyGate 是单个聊天流的动态回复门控状态，对应 DynamicReplyGate。
//
// 预计回复数按虚拟轮次累计；阈值由前馈（目标回复数扣除 @ 强制触发占用后的剩余比例）
// 与反馈（实际回复高于目标就收紧，只收紧不放宽）两部分决定。
type DynamicReplyGate struct {
	windowSeconds       float64
	proactiveScores     []timestampedScore // (时间, 概率)
	forcedExpectations  []timestampedScore // (时间, 强制期望)
	replyTimes          []float64
	countedMessageIDs   map[string]struct{}
	countedMessageOrder []string // 用于按插入顺序淘汰
	openRoundStartedAt  *float64
}

type timestampedScore struct {
	At    float64
	Score float64
}

// NewDynamicReplyGate 创建动态门控。
func NewDynamicReplyGate(windowSeconds float64) *DynamicReplyGate {
	if windowSeconds <= 0 {
		windowSeconds = ReplyWindowSeconds
	}
	return &DynamicReplyGate{
		windowSeconds:     windowSeconds,
		countedMessageIDs: make(map[string]struct{}),
	}
}

// TakeUncountedMessageIDs 返回尚未计入预计回复数的消息 ID，并把它们标记为已计入。
func (g *DynamicReplyGate) TakeUncountedMessageIDs(messageIDs []string) []string {
	var newIDs []string
	for _, id := range messageIDs {
		if id == "" {
			continue
		}
		if _, ok := g.countedMessageIDs[id]; ok {
			continue
		}
		newIDs = append(newIDs, id)
		g.countedMessageIDs[id] = struct{}{}
		g.countedMessageOrder = append(g.countedMessageOrder, id)
	}
	for len(g.countedMessageOrder) > MaxCountedMessageIDs {
		old := g.countedMessageOrder[0]
		g.countedMessageOrder = g.countedMessageOrder[1:]
		delete(g.countedMessageIDs, old)
	}
	return newIDs
}

// IsRoundOpen 当前是否仍处在一个尚未结束的虚拟轮次内。
func (g *DynamicReplyGate) IsRoundOpen(now float64) bool {
	return g.openRoundStartedAt != nil && now-*g.openRoundStartedAt < VirtualRoundSeconds
}

// RecordProactiveDemand 记录当前虚拟轮次预计带来的 reply 次数。
//
// 轮次仍未结束时，覆盖该轮次已记录的概率；否则开启新的轮次。
func (g *DynamicReplyGate) RecordProactiveDemand(probability, now float64) {
	if g.IsRoundOpen(now) && len(g.proactiveScores) > 0 {
		g.proactiveScores[len(g.proactiveScores)-1].Score = probability
		return
	}
	t := now
	g.openRoundStartedAt = &t
	g.proactiveScores = append(g.proactiveScores, timestampedScore{At: now, Score: probability})
}

// CloseRound Planner 已实际运行，结束当前虚拟轮次。
func (g *DynamicReplyGate) CloseRound() {
	g.openRoundStartedAt = nil
}

// RecordForcedTurn 记录一次 @ 强制触发预计带来的 reply 次数；当前虚拟轮次同时结束。
func (g *DynamicReplyGate) RecordForcedTurn(now float64) {
	g.CloseRound()
	g.forcedExpectations = append(g.forcedExpectations, timestampedScore{At: now, Score: ForcedTurnExpectedReplies})
}

// RecordReply 记录 Planner 实际调用了一次 reply。
func (g *DynamicReplyGate) RecordReply(now float64) {
	g.replyTimes = append(g.replyTimes, now)
}

// prune 清除窗口外的过期记录。
func (g *DynamicReplyGate) prune(now float64) {
	expireBefore := now - g.windowSeconds
	g.proactiveScores = pruneTimestamped(g.proactiveScores, expireBefore)
	g.forcedExpectations = pruneTimestamped(g.forcedExpectations, expireBefore)
	g.replyTimes = pruneFloats(g.replyTimes, expireBefore)
}

// Evaluate 判断当前这批待处理消息是否放行进入 Planner。
func (g *DynamicReplyGate) Evaluate(probability, frequency, now float64) GateDecision {
	g.prune(now)

	proactiveScores := make([]float64, 0, len(g.proactiveScores))
	for _, s := range g.proactiveScores {
		proactiveScores = append(proactiveScores, s.Score)
	}
	expectedProactive := sum(proactiveScores)
	expectedForced := 0.0
	for _, s := range g.forcedExpectations {
		expectedForced += s.Score
	}
	expectedTotal := expectedProactive + expectedForced
	actualReplies := len(g.replyTimes)
	normalizedFrequency := clampFloat(frequency, 0, 1)
	targetReplies := normalizedFrequency * expectedTotal

	var keepRatio float64
	switch {
	case normalizedFrequency >= 1.0:
		keepRatio = 1.0
	case expectedProactive <= 0:
		keepRatio = normalizedFrequency
	default:
		feedforwardRatio := (targetReplies - expectedForced) / expectedProactive
		feedbackFactor := clampFloat(1.0+(targetReplies-float64(actualReplies))/maxFloat64(1.0, targetReplies), 0, 1)
		keepRatio = clampFloat(feedforwardRatio*feedbackFactor, 0, 1)
	}

	threshold := resolveThreshold(proactiveScores, expectedProactive, keepRatio)
	return GateDecision{
		ShouldTrigger:   probability >= threshold,
		Probability:     probability,
		Threshold:       threshold,
		ExpectedReplies: expectedTotal,
		TargetReplies:   targetReplies,
		ActualReplies:   actualReplies,
		KeepRatio:       keepRatio,
	}
}

// resolveThreshold 按概率从高到低累计到保留额度处，得到当前阈值。
func resolveThreshold(proactiveScores []float64, expectedProactive, keepRatio float64) float64 {
	if keepRatio >= 1.0 {
		return 0.0
	}
	if keepRatio <= 0.0 {
		return 1.0
	}
	if len(proactiveScores) < MinWindowScoreCount {
		return staticThreshold(keepRatio)
	}

	budget := keepRatio * expectedProactive
	sorted := make([]float64, len(proactiveScores))
	copy(sorted, proactiveScores)
	sort.Sort(sort.Reverse(sort.Float64Slice(sorted)))

	accumulated := 0.0
	for _, score := range sorted {
		accumulated += score
		if accumulated >= budget {
			return score
		}
	}
	return 0.0
}

// ---- 辅助函数 ----

func pruneTimestamped(in []timestampedScore, expireBefore float64) []timestampedScore {
	out := in[:0]
	for _, s := range in {
		if s.At >= expireBefore {
			out = append(out, s)
		}
	}
	return out
}

func pruneFloats(in []float64, expireBefore float64) []float64 {
	out := in[:0]
	for _, v := range in {
		if v >= expireBefore {
			out = append(out, v)
		}
	}
	return out
}

func sum(xs []float64) float64 {
	total := 0.0
	for _, x := range xs {
		total += x
	}
	return total
}

// formatGateDetail 对应 Python 的 detail 属性，保持与原版一致的中文格式。
func formatGateDetail(d GateDecision) string {
	return fmt.Sprintf("概率=%.2f 阈值=%.2f 预计回复=%.1f 目标=%.1f 已回复=%d 保留比例=%.2f",
		d.Probability, d.Threshold, d.ExpectedReplies, d.TargetReplies, d.ActualReplies, d.KeepRatio)
}

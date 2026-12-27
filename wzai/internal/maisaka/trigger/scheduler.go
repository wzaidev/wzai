package trigger

// 本文件移植 src/maisaka/turn_trigger/scheduler.py 与 gates.py 的判定流水线。
//
// Python 的 MessageTurnScheduler 直接持有 runtime 引用并调用大量私有方法；
// Go 版本把"当前运行时快照"抽成 Snapshot 结构，由调用方（runtime）填充后
// 交给 Scheduler.Evaluate 做纯判定，从而保持可测试与解耦。

// AgentState 对应 Python runtime 的 _STATE_RUNNING / _STATE_WAIT / _STATE_STOP。
type AgentState string

const (
	StateRunning AgentState = "running"
	StateWait    AgentState = "wait"
	StateStop    AgentState = "stop"
)

// PendingMessage 是待处理消息的最小快照，供门控统计用。
type PendingMessage struct {
	MessageID   string
	Platform    string
	UserID      string
	IsAt        bool
	IsMentioned bool
	IsNotify    bool
	ReceivedAt  *float64 // 秒级时间戳；nil 表示未知
	PlainText   string
}

// HistoryStats 是近期历史的统计快照，对应 gates._summarize_recent_history。
type HistoryStats struct {
	RecentSelfCount    int
	RecentHistoryCount int
	SecondsSinceBot    float64
}

// RuntimeSnapshot 是 Scheduler.Evaluate 所需的运行时快照。
type RuntimeSnapshot struct {
	State                AgentState
	IsGroupSession       bool
	PendingMessages      []PendingMessage
	HistoryStats         HistoryStats
	QuietPeriodRemaining float64 // 消息防抖剩余秒数
	ReplyFrequency       float64 // 生效回复频率
	FrequencySilent      bool    // 频率为 0 时静默消费
	ForcedTurn           bool    // @ 强制触发
	FocusActive          bool
}

// Scheduler 决定外部消息何时进入 Maisaka 内部循环，对应 MessageTurnScheduler。
//
// 每次检查依次经过：消息防抖 → 快速反应续接 wait → 静默消费 → @ 强制触发
// → 空闲退避 → 动态门控。每一步只返回判定。
type Scheduler struct {
	gate      *DynamicReplyGate
	idle      *IdleBackoffController
	roundMsgs map[string]struct{} // 当前虚拟轮次内已到达的外部消息 ID
	now       func() float64
}

// NewScheduler 创建调度器。
//
// idleCfg 为空闲退避配置；nowFn 为可注入时钟。
func NewScheduler(idleCfg IdleBackoffConfig, nowFn func() float64) *Scheduler {
	if nowFn == nil {
		nowFn = defaultNowSeconds
	}
	return &Scheduler{
		gate:      NewDynamicReplyGate(ReplyWindowSeconds),
		idle:      NewIdleBackoffController(idleCfg, nowFn),
		roundMsgs: make(map[string]struct{}),
		now:       nowFn,
	}
}

// Gate 返回内部动态门控（测试与外部记录 reply/forced_turn 用）。
func (s *Scheduler) Gate() *DynamicReplyGate { return s.gate }

// Idle 返回内部空闲退避控制器。
func (s *Scheduler) Idle() *IdleBackoffController { return s.idle }

// RecordReply 记录 Planner 实际调用了一次 reply。
func (s *Scheduler) RecordReply() {
	s.gate.RecordReply(s.now())
}

// RecordForcedTurn @ 强制触发时，把这批消息计入预计回复数。
func (s *Scheduler) RecordForcedTurn(msgs []PendingMessage) {
	external := filterExternal(msgs)
	ids := make([]string, 0, len(external))
	for _, m := range external {
		ids = append(ids, m.MessageID)
	}
	if len(s.gate.TakeUncountedMessageIDs(ids)) > 0 {
		s.gate.RecordForcedTurn(s.now())
	}
}

// RecordCycleResult 转发到空闲退避控制器。
func (s *Scheduler) RecordCycleResult(cycleEndReason string, isIdleReason, isGroupSession, focusActive bool) {
	s.idle.RecordCycleResult(cycleEndReason, isIdleReason, isGroupSession, focusActive)
}

// Evaluate 按流水线顺序返回第一个给出结论的判定，对应 scheduler._evaluate。
func (s *Scheduler) Evaluate(snap RuntimeSnapshot) GateResult {
	// 1. 先收齐本批：防抖剩余 > 0 时延迟。
	if snap.QuietPeriodRemaining > 0 {
		return GateResult{
			Decision:     DecisionDelay,
			Detail:       formatFloat("等待消息防抖收齐本批 剩余=%.3fs", snap.QuietPeriodRemaining),
			DelaySeconds: snap.QuietPeriodRemaining,
		}
	}

	// 2. 走到这里仍处于 wait 的只有快速反应模式：直接续接挂起的 wait。
	if snap.State == StateWait {
		return GateResult{Decision: DecisionTrigger, Detail: "快速反应模式收到新消息，提前结束 wait 并进入 Planner"}
	}

	// 3. 静默消费：回复频率为 0 时直接放行（由上层决定是否真的发言）。
	if snap.FrequencySilent {
		return GateResult{Decision: DecisionTrigger, Detail: formatFloat1("调度=静默消费 频率=%.3f", snap.ReplyFrequency)}
	}

	// 4. @ 强制触发。
	if snap.ForcedTurn {
		s.RecordForcedTurn(snap.PendingMessages)
		return GateResult{Decision: DecisionTrigger, Detail: formatFloat1("调度=强制触发 频率=%.3f", snap.ReplyFrequency)}
	}

	// 5. 空闲退避。
	pendingCount := len(filterExternal(snap.PendingMessages))
	backoff := s.idle.GetDelaySeconds(pendingCount, snap.IsGroupSession, snap.FocusActive)
	if backoff > 0 {
		return GateResult{
			Decision:     DecisionDelay,
			Detail:       formatFloat("空闲退避中 剩余=%.2fs", backoff),
			DelaySeconds: backoff,
		}
	}

	// 6. 动态门控。
	dynamic := s.evaluateDynamic(snap)
	return GateResult{
		Decision: dynamic.Decision,
		Detail:   formatFloat2f("频率=%.3f %s", snap.ReplyFrequency, dynamic.Detail),
	}
}

// evaluateDynamic 对应 DynamicReplyTurnGate.evaluate。
func (s *Scheduler) evaluateDynamic(snap RuntimeSnapshot) GateResult {
	external := filterExternal(snap.PendingMessages)
	if len(external) == 0 {
		return GateResult{Decision: DecisionWait, Detail: "没有新的外部消息 判定=等待更多消息"}
	}
	if !snap.IsGroupSession {
		// 私聊里每条消息都是对麦麦说的，不设门控。
		return GateResult{Decision: DecisionTrigger, Detail: "私聊不设动态门控 判定=进入Planner"}
	}

	now := s.now()
	ids := make([]string, 0, len(external))
	for _, m := range external {
		ids = append(ids, m.MessageID)
	}
	newIDs := s.gate.TakeUncountedMessageIDs(ids)
	if len(newIDs) > 0 {
		if !s.gate.IsRoundOpen(now) {
			s.roundMsgs = make(map[string]struct{})
		}
		newSet := make(map[string]struct{}, len(newIDs))
		for _, id := range newIDs {
			s.roundMsgs[id] = struct{}{}
			newSet[id] = struct{}{}
		}
		roundMsgs := filterByID(external, s.roundMsgs)
		s.gate.RecordProactiveDemand(estimateProbability(roundMsgs, snap), now)
	}

	probability := estimateProbability(external, snap)
	decision := s.gate.Evaluate(probability, snap.ReplyFrequency, now)
	if decision.ShouldTrigger {
		s.gate.CloseRound()
	}
	label := "进入Planner"
	if !decision.ShouldTrigger {
		label = "等待更多消息"
	}
	return GateResult{
		Decision: DecisionTriggerOrWait(decision.ShouldTrigger),
		Detail:   "动态门控: " + decision.Detail() + " 判定=" + label,
	}
}

// DecisionTriggerOrWait 把布尔转成 Decision。
func DecisionTriggerOrWait(trigger bool) Decision {
	if trigger {
		return DecisionTrigger
	}
	return DecisionWait
}

// estimateProbability 为一批消息构造 LikelihoodInput 并估计概率。
func estimateProbability(msgs []PendingMessage, snap RuntimeSnapshot) float64 {
	texts := make([]string, 0, len(msgs))
	hasAtBot := false
	for _, m := range msgs {
		texts = append(texts, m.PlainText)
		if m.IsAt {
			hasAtBot = true
		}
	}
	atOther, hasQuestion, placeholder := SummarizePendingTexts(texts, hasAtBot)

	recentPendingCount := 0
	now := defaultNowSeconds()
	for _, m := range snap.PendingMessages {
		if m.ReceivedAt != nil && now-*m.ReceivedAt <= RecentPresenceWindowSeconds {
			recentPendingCount++
		}
	}
	recentMessageCount := snap.HistoryStats.RecentHistoryCount + recentPendingCount

	return EstimateReplyProbability(LikelihoodInput{
		MentionBot:             anyMentioned(msgs),
		AtOther:                atOther,
		HasQuestionMark:        hasQuestion,
		PlaceholderOnly:        placeholder,
		RecentSelfRatio:        ratioFloat(snap.HistoryStats.RecentSelfCount, recentMessageCount),
		RecentMessageCount:     recentMessageCount,
		SecondsSinceBotMessage: snap.HistoryStats.SecondsSinceBot,
		PendingCount:           len(msgs),
	})
}

// RecentPresenceWindowSeconds 统计近期消息量的时间窗口，对应 gates.py。
const RecentPresenceWindowSeconds = 300.0

// filterExternal 过滤掉 bot 自身消息（按平台 + userID）。Go 版本简化为：
// 调用方在构造 PendingMessage 时已把自身消息排除；这里只过滤空 ID 与 notify。
// 完整的"在线 bot 账号"过滤由 runtime 在入站时完成。
func filterExternal(msgs []PendingMessage) []PendingMessage {
	out := make([]PendingMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.IsNotify {
			continue
		}
		if m.UserID == "" {
			// 无用户 ID 的消息无法判断归属，保留以兼容。
		}
		out = append(out, m)
	}
	return out
}

func filterByID(msgs []PendingMessage, ids map[string]struct{}) []PendingMessage {
	out := make([]PendingMessage, 0, len(ids))
	for _, m := range msgs {
		if _, ok := ids[m.MessageID]; ok {
			out = append(out, m)
		}
	}
	return out
}

func anyMentioned(msgs []PendingMessage) bool {
	for _, m := range msgs {
		if m.IsMentioned {
			return true
		}
	}
	return false
}

func ratioFloat(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return float64(num) / float64(den)
}

// formatFloat 是一个轻包装，避免在多处 import fmt。
func formatFloat(format string, v float64) string {
	return sprintfFloat(format, v)
}

// formatFloat2f 格式化 float + string 参数。
func formatFloat2f(format string, v float64, s string) string {
	return formatFloat2(format, v, s)
}

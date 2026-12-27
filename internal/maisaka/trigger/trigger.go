// Package trigger 移植 src/maisaka/turn_trigger，决定外部消息何时进入 Maisaka 推理循环。
//
// 对应 Python 文件：
//   - reply_likelihood.py：估计一批新消息进入 Planner 后会调用 reply 的概率
//   - dynamic_gate.py：按回复频率动态调整 Planner 放行阈值
//   - gates.py：单个触发门控的判定结果
//   - idle_backoff.py：连续空闲结束后的消息触发退避
//   - scheduler.py：消息触发调度流水线
package trigger

// Decision 是单个触发门控的判定结果，对应 Python 的 TurnGateDecision。
type Decision string

const (
	// DecisionTrigger 放行进入 Planner。
	DecisionTrigger Decision = "trigger"
	// DecisionWait 等待更多消息。
	DecisionWait Decision = "wait"
	// DecisionDelay 延迟后重新检查。
	DecisionDelay Decision = "delay"
)

// GateResult 是单个触发门控的判定结果，对应 Python 的 TurnGateResult。
type GateResult struct {
	Decision     Decision
	Detail       string
	DelaySeconds float64
}

// ShouldTrigger 返回是否放行。
func (r GateResult) ShouldTrigger() bool { return r.Decision == DecisionTrigger }

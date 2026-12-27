package maisaka

// 本文件移植 src/maisaka/mode_policy.py。
//
// Maisaka Planner-only 模式策略：判断整轮结束原因是否属于空闲退避，
// 以及连续等待三次后追加提醒。

// IdleCycleReasons 是空闲退避的整轮结束原因集合。
var IdleCycleReasons = map[string]struct{}{
	"planner_no_tool_end":       {},
	"tool_pause:wait":           {},
	"tool_stop_after_execution": {},
}

// IsIdleCycleReason 判断整轮结束原因是否属于空闲退避。
func IsIdleCycleReason(cycleEndReason string) bool {
	_, ok := IdleCycleReasons[trimSpace(cycleEndReason)]
	return ok
}

// BuildConsecutiveWaitReminders 连续等待三次后，在每轮请求尾部提醒，直到其他操作重置计数。
//
// 对应 Python 的 build_consecutive_wait_reminders。
// reminderPrompt 是 load_prompt("maisaka_wait_reminder") 的内容，由调用方注入。
func BuildConsecutiveWaitReminders(consecutiveWaitCount int, reminderPrompt string) []string {
	if consecutiveWaitCount < 3 {
		return nil
	}
	reminder := trimSpace(reminderPrompt)
	if reminder == "" {
		return nil
	}
	return []string{reminder}
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isSpaceByte(s[start]) {
		start++
	}
	for end > start && isSpaceByte(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

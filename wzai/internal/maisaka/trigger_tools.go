package maisaka

// 本文件给 Runtime 注入主动触发器能力（reminder_set / reminder_list / reminder_remove）。
//
// 触发器由 app 层的 TriggerService 管理（落库 + 调度），
// 这里只桥接工具调用。模型说"明早九点提醒我拉仓库"→ 调 reminder_set
// → 到点 app 把触发事件注入会话，模型自主执行。

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// TriggerAccess 是触发器管理的最小接口（由 app.TriggerService 实现）。
type TriggerAccess interface {
	// Add 创建触发器，返回 ID。
	// kind: once/interval/daily；runAt/everySeconds/dailyTime 按类型提供。
	Add(ctx context.Context, kind, name, sessionID, instruction string,
		runAt *time.Time, everySeconds int, dailyTime string) (uint, error)
	// Remove 停用触发器。
	Remove(ctx context.Context, id uint) (bool, error)
	// List 列出某会话（或全部）启用的触发器。
	List(ctx context.Context, sessionID string) ([]TriggerEntry, error)
}

// TriggerEntry 是工具层看到的触发器条目。
type TriggerEntry struct {
	ID          uint
	Kind        string
	Name        string
	Instruction string
	NextRunAt   string
}

// SetTriggerTools 注入触发器访问接口与会话归属。
func (rt *Runtime) SetTriggerTools(access TriggerAccess, sessionID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.triggers = access
	rt.triggerSession = sessionID
}

// triggerToolsFor 返回触发器工具处理器表（没有注入能力时为空）。
func (rt *Runtime) triggerToolsFor() map[string]HandlerFunc {
	rt.mu.RLock()
	access := rt.triggers
	sessionID := rt.triggerSession
	rt.mu.RUnlock()
	if access == nil {
		return nil
	}
	return map[string]HandlerFunc{
		"reminder_set":    handleReminderSet(access, sessionID),
		"reminder_list":   handleReminderList(access, sessionID),
		"reminder_remove": handleReminderRemove(access),
	}
}

// HandlerFunc 是触发器工具的执行签名（与 tools.Handler 对齐但独立定义，
// 避免本文件依赖 tools 包造成初始化顺序问题）。
type HandlerFunc func(args map[string]any) string

// handleReminderSet 创建触发器。
func handleReminderSet(access TriggerAccess, sessionID string) HandlerFunc {
	return func(args map[string]any) string {
		instruction := argString(args, "instruction")
		if instruction == "" {
			return "reminder_set 失败：instruction（要做什么）不能为空。"
		}
		name := argString(args, "name")
		if name == "" {
			name = "任务-" + time.Now().Format("0102-1504")
		}
		kind := strings.ToLower(argString(args, "kind"))
		if kind == "" {
			kind = "once"
		}

		var runAt *time.Time
		var everySeconds int
		var dailyTime string
		switch kind {
		case "once":
			raw := argString(args, "run_at")
			if raw == "" {
				return "reminder_set 失败：once 类型需要 run_at（如 2026-11-05 09:00）。"
			}
			for _, layout := range []string{time.RFC3339, "2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02 15:04:05"} {
				if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
					runAt = &t
					break
				}
			}
			if runAt == nil {
				return fmt.Sprintf("reminder_set 失败：无法解析时间 %q，请用 2006-01-02 15:04 格式。", raw)
			}
			if runAt.Before(time.Now()) {
				return "reminder_set 失败：时间已过去，请给一个未来时间。"
			}
		case "interval":
			every := int(argFloat(args, "every_seconds"))
			if every < 60 {
				return "reminder_set 失败：interval 间隔至少 60 秒。"
			}
			everySeconds = every
		case "daily":
			dailyTime = argString(args, "daily_time")
			if len(dailyTime) != 5 || dailyTime[2] != ':' {
				return "reminder_set 失败：daily 类型需要 daily_time（HH:MM）。"
			}
		default:
			return fmt.Sprintf("reminder_set 失败：未知类型 %q（可选 once/interval/daily）。", kind)
		}

		id, err := access.Add(context.Background(), kind, name, sessionID, instruction, runAt, everySeconds, dailyTime)
		if err != nil {
			return "reminder_set 失败：" + err.Error()
		}
		return fmt.Sprintf("已记下。触发器 #%d [%s] 已设置，到点我会自动执行：%s", id, name, instruction)
	}
}

// handleReminderList 列出触发器。
func handleReminderList(access TriggerAccess, sessionID string) HandlerFunc {
	return func(args map[string]any) string {
		entries, err := access.List(context.Background(), sessionID)
		if err != nil {
			return "reminder_list 失败：" + err.Error()
		}
		if len(entries) == 0 {
			return "当前没有启用的触发器。"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "共 %d 个触发器：\n", len(entries))
		for _, e := range entries {
			fmt.Fprintf(&b, "- [#%d][%s] %s：下次 %s\n  指令：%s\n", e.ID, e.Kind, e.Name, e.NextRunAt, e.Instruction)
		}
		return b.String()
	}
}

// handleReminderRemove 停用触发器。
func handleReminderRemove(access TriggerAccess) HandlerFunc {
	return func(args map[string]any) string {
		id := int(argFloat(args, "id"))
		if id <= 0 {
			return "reminder_remove 失败：需要有效的 id。"
		}
		ok, err := access.Remove(context.Background(), uint(id))
		if err != nil {
			return "reminder_remove 失败：" + err.Error()
		}
		if !ok {
			return fmt.Sprintf("没有 id 为 %d 的触发器。", id)
		}
		return fmt.Sprintf("已停用触发器 #%d。", id)
	}
}

func argString(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, isStr := v.(string); isStr {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func argFloat(args map[string]any, key string) float64 {
	switch v := args[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	default:
		return 0
	}
}

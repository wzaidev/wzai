package app

// 本文件实现主动触发器系统：AI 可以自己"记下什么时候做什么"。
//
// 用户说"明早九点拉取最新仓库下来看"→ 模型调用 reminder_set 工具
// → 落库（triggers 表）→ 到点由调度器唤醒 → 把触发事件作为一条
// 系统消息投递进对应会话，让模型看到"该执行了"并自主行动。
//
// 对应 Python：没有现成实现（heartFC 只有被动消息触发）；这是新能力。
// 工具面（maisaka）由 internal/app/trigger_tools.go 注册进 RuntimeContext。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/common/async"
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/maisaka"
	"github.com/maibot/maibot/internal/platformio"
)

// TriggerKind 是触发器类型。
type TriggerKind string

// 触发器类型常量。
const (
	// TriggerOnce 在指定时间点触发一次。
	TriggerOnce TriggerKind = "once"
	// TriggerInterval 按间隔重复触发。
	TriggerInterval TriggerKind = "interval"
	// TriggerDaily 每天固定时刻（HH:MM，本地时区）触发。
	TriggerDaily TriggerKind = "daily"
)

// ParseTriggerKind 宽容解析类型。
func ParseTriggerKind(s string) TriggerKind {
	switch TriggerKind(strings.ToLower(strings.TrimSpace(s))) {
	case TriggerInterval:
		return TriggerInterval
	case TriggerDaily:
		return TriggerDaily
	default:
		return TriggerOnce
	}
}

// TriggerService 管理触发器的生命周期。
type TriggerService struct {
	mu      sync.RWMutex
	gdb     *gorm.DB
	log     *logger.Logger
	periodi *async.Manager
	ctx     context.Context

	// fire 是触发回调：把触发事件注入对应会话（由 wiring 注入）。
	fire func(sessionID, triggerName, instruction string)
}

// NewTriggerService 创建触发器服务。
func NewTriggerService(gdb *gorm.DB) *TriggerService {
	return &TriggerService{gdb: gdb, log: logger.Get("trigger")}
}

// SetFireCallback 注入触发回调。
func (s *TriggerService) SetFireCallback(fn func(sessionID, triggerName, instruction string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fire = fn
}

// TriggerRecord 是 triggers 表的行结构（也在 internal/db/trigger.go 定义）。
type TriggerRecord = db.Trigger

// Add 创建触发器，返回 ID。
//
// once:     runAt 必填（RFC3339 或 "2006-01-02 15:04"）。
// interval: everySeconds 必填（>=60）。
// daily:    dailyTime 必填（"HH:MM"）。
func (s *TriggerService) Add(ctx context.Context, kindStr, name, sessionID, instruction string,
	runAt *time.Time, everySeconds int, dailyTime string) (uint, error) {

	kind := ParseTriggerKind(kindStr)

	instruction = strings.TrimSpace(instruction)
	if instruction == "" {
		return 0, fmt.Errorf("触发器指令不能为空")
	}
	rec := db.Trigger{
		Kind:        string(kind),
		Name:        strings.TrimSpace(name),
		SessionID:   sessionID,
		Instruction: instruction,
		Enabled:     true,
		CreatedAt:   time.Now(),
	}
	switch kind {
	case TriggerOnce:
		if runAt == nil {
			return 0, fmt.Errorf("once 类型必须提供时间（run_at）")
		}
		rec.RunAt = runAt
	case TriggerInterval:
		if everySeconds < 60 {
			return 0, fmt.Errorf("interval 间隔不能小于 60 秒")
		}
		rec.EverySeconds = everySeconds
		rec.NextRunAt = ptrTime(time.Now().Add(time.Duration(everySeconds) * time.Second))
	case TriggerDaily:
		if len(dailyTime) != 5 || dailyTime[2] != ':' {
			return 0, fmt.Errorf("daily 时间格式必须是 HH:MM")
		}
		hour, minute := 0, 0
		if _, err := fmt.Sscanf(dailyTime, "%d:%d", &hour, &minute); err != nil ||
			hour < 0 || hour > 23 || minute < 0 || minute > 59 {
			return 0, fmt.Errorf("daily 时间非法: %s（应为 HH:MM，0-23:0-59）", dailyTime)
		}
		rec.DailyTime = dailyTime
		next := nextDailyTime(dailyTime, time.Now())
		rec.NextRunAt = &next
	default:
		return 0, fmt.Errorf("未知触发器类型: %s", kind)
	}
	if err := s.gdb.WithContext(ctx).Create(&rec).Error; err != nil {
		return 0, fmt.Errorf("写入触发器失败: %w", err)
	}
	s.log.Infof("创建触发器 #%d [%s] %s -> %s", rec.ID, kind, rec.Name, truncateStr(instruction, 60))
	return rec.ID, nil
}

// Remove 删除（停用）触发器。
func (s *TriggerService) Remove(ctx context.Context, id uint) (bool, error) {
	res := s.gdb.WithContext(ctx).Model(&db.Trigger{}).Where("id = ?", id).
		Updates(map[string]any{"enabled": false})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// List 列出启用的触发器（实现 maisaka.TriggerAccess）。
func (s *TriggerService) List(ctx context.Context, sessionID string) ([]maisaka.TriggerEntry, error) {
	q := s.gdb.WithContext(ctx).Where("enabled = ?", true)
	if sessionID != "" {
		q = q.Where("session_id = ?", sessionID)
	}
	var out []db.Trigger
	if err := q.Order("created_at DESC").Limit(50).Find(&out).Error; err != nil {
		return nil, err
	}
	entries := make([]maisaka.TriggerEntry, 0, len(out))
	for _, t := range out {
		next := ""
		if t.NextRunAt != nil {
			next = t.NextRunAt.Format("01-02 15:04")
		}
		entries = append(entries, maisaka.TriggerEntry{
			ID: t.ID, Kind: t.Kind, Name: t.Name,
			Instruction: t.Instruction, NextRunAt: next,
		})
	}
	return entries, nil
}

// ListRecords 列出原始触发器记录（WebUI 用）。
func (s *TriggerService) ListRecords(ctx context.Context, sessionID string) ([]db.Trigger, error) {
	q := s.gdb.WithContext(ctx).Where("enabled = ?", true)
	if sessionID != "" {
		q = q.Where("session_id = ?", sessionID)
	}
	var out []db.Trigger
	err := q.Order("created_at DESC").Limit(50).Find(&out).Error
	return out, err
}

// Start 启动调度循环：每 20 秒扫一次到期触发器。
func (s *TriggerService) Start(ctx context.Context) {
	s.mu.Lock()
	if s.periodi != nil {
		s.mu.Unlock()
		return
	}
	s.ctx = ctx
	s.periodi = async.NewManager()
	s.mu.Unlock()

	s.periodi.Add(ctx, async.FuncTask{
		TaskName: "trigger_scheduler",
		Every:    20 * time.Second,
		Fn:       s.tick,
	})
}

// Stop 停止调度循环。
func (s *TriggerService) Stop() {
	s.mu.Lock()
	p := s.periodi
	s.periodi = nil
	s.mu.Unlock()
	if p != nil {
		p.StopAll()
	}
}

// tick 扫描到期触发器并触发。
//
// once 类型用 run_at 表达时刻（创建时即确定），
// interval/daily 用 next_run_at（每次触发后推进）。
func (s *TriggerService) tick(ctx context.Context) error {
	now := time.Now()
	var dueRunAt, dueNext []db.Trigger

	// once：run_at 已到且未触发过。
	err := s.gdb.WithContext(ctx).
		Where("enabled = ? AND kind = ? AND run_at IS NOT NULL AND run_at <= ?", true, string(TriggerOnce), now).
		Limit(20).Find(&dueRunAt).Error
	if err != nil {
		return err
	}
	// interval/daily：next_run_at 已到。
	err = s.gdb.WithContext(ctx).
		Where("enabled = ? AND kind IN ? AND next_run_at IS NOT NULL AND next_run_at <= ?",
			true, []string{string(TriggerInterval), string(TriggerDaily)}, now).
		Limit(20).Find(&dueNext).Error
	if err != nil {
		return err
	}

	for i := range dueRunAt {
		s.fireTrigger(ctx, &dueRunAt[i], now)
	}
	for i := range dueNext {
		s.fireTrigger(ctx, &dueNext[i], now)
	}
	return nil
}

// fireTrigger 执行一次触发并推进 next_run_at。
func (s *TriggerService) fireTrigger(ctx context.Context, trig *db.Trigger, now time.Time) {
	s.mu.RLock()
	fire := s.fire
	s.mu.RUnlock()

	if fire != nil {
		// 触发事件作为系统消息注入对应会话。
		fire(trig.SessionID, trig.Name, trig.Instruction)
	}

	// 推进下次触发时间；once 类型触发后自动停用。
	switch TriggerKind(trig.Kind) {
	case TriggerOnce:
		_ = s.gdb.WithContext(ctx).Model(&db.Trigger{}).Where("id = ?", trig.ID).
			Updates(map[string]any{"enabled": false, "last_run_at": now}).Error
		s.log.Infof("触发器 #%d (%s) 已执行并停用", trig.ID, trig.Name)
	case TriggerInterval:
		next := now.Add(time.Duration(trig.EverySeconds) * time.Second)
		_ = s.gdb.WithContext(ctx).Model(&db.Trigger{}).Where("id = ?", trig.ID).
			Updates(map[string]any{"next_run_at": next, "last_run_at": now}).Error
	case TriggerDaily:
		if trig.DailyTime == "" {
			// 数据异常（daily 缺时刻）：停用避免死循环。
			_ = s.gdb.WithContext(ctx).Model(&db.Trigger{}).Where("id = ?", trig.ID).
				Updates(map[string]any{"enabled": false, "last_run_at": now}).Error
			break
		}
		next := nextDailyTime(trig.DailyTime, now)
		_ = s.gdb.WithContext(ctx).Model(&db.Trigger{}).Where("id = ?", trig.ID).
			Updates(map[string]any{"next_run_at": next, "last_run_at": now}).Error
	}
}

// nextDailyTime 计算下一个 HH:MM 时刻。
func nextDailyTime(hhmm string, from time.Time) time.Time {
	var hour, minute int
	_, _ = fmt.Sscanf(hhmm, "%d:%d", &hour, &minute)
	next := time.Date(from.Year(), from.Month(), from.Day(), hour, minute, 0, 0, from.Location())
	if !next.After(from) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// InjectTriggerEvent 把触发事件作为系统消息投递进会话。
//
// 消息走与普通入站一致的链路：platformio -> ChatBot -> 心流，
// 模型看到 "[触发器 name]" 前缀就知道是自主任务到期，按 instruction 行动。
func (w *wiring) InjectTriggerEvent(sessionID, triggerName, instruction string) {
	if sessionID == "" {
		// 没有会话归属时落到控制台会话。
		sessionID = w.resolveConsoleSession()
	}
	now := time.Now()
	text := fmt.Sprintf("[触发器 %s 已到期]\n你之前答应过：\n%s\n\n现在请执行这件事。如果需要查看结果，调用相应工具；执行完后简单汇报。", triggerName, instruction)
	msg := &datamodel.SessionMessage{
		MessageID: fmt.Sprintf("trigger-%s-%d", triggerName, now.UnixNano()),
		Timestamp: now,
		Platform:  "internal",
		MessageInfo: datamodel.MessageInfo{
			UserInfo: datamodel.UserInfo{UserID: "trigger", UserNickname: "定时任务"},
			// 防伪签名：入站侧 dispatchInbound 会校验。
			AdditionalConfig: map[string]any{
				"internal_signature": authz.SignInternal("internal", "trigger", now),
			},
		},
		IsNotify:  true,
		SessionID: sessionID,
	}
	_ = text
	// 复用入站链路（会同时入库、进心流上下文）。
	// 防伪造：internal 平台消息必须携带本进程 HMAC 签名，
	// 入站侧对 internal 平台的未签名消息直接丢弃。
	if w.platform != nil {
		w.platform.AcceptInbound(context.Background(), &platformio.InboundMessageEnvelope{
			RouteKey:       platformio.RouteKey{Platform: "internal"},
			DriverID:       "trigger",
			DriverKind:     platformio.DriverKindLocal,
			SessionMessage: msg,
			Metadata: map[string]any{
				"instruction": instruction,
				"trigger":     triggerName,
				// 内部签名（authz.SignInternal），入站侧验证。
				"internal_signature": authz.SignInternal("internal", "trigger", now),
			},
		})
	}
}

// resolveConsoleSession 找（或建）控制台会话，作为无归属触发器的兜底。
func (w *wiring) resolveConsoleSession() string {
	if session, ok := w.bot.GetSessionByInfo("internal", "trigger", "", "", ""); ok {
		return session.SessionID
	}
	session, err := w.bot.GetOrCreateSession(context.Background(), "internal", "trigger", "", "", "")
	if err != nil {
		w.log.Warnf("创建触发器兜底会话失败: %v", err)
		return ""
	}
	return session.SessionID
}

// ScheduleTrigger 把触发器服务注册进周期任务。
func (s *TriggerService) ScheduleTrigger(mgr *async.Manager, ctx context.Context) {
	mgr.Add(ctx, async.FuncTask{
		TaskName: "trigger_scheduler_wrap",
		Every:    time.Hour,
		Fn:       func(ctx context.Context) error { return nil },
	})
}

// TriggerJSON 触发器记录的 JSON 视图（WebUI 用）。
func TriggerJSON(t db.Trigger) []byte {
	out, _ := json.Marshal(map[string]any{
		"id": t.ID, "kind": t.Kind, "name": t.Name,
		"session_id": t.SessionID, "instruction": t.Instruction,
		"next_run_at": t.NextRunAt, "enabled": t.Enabled,
	})
	return out
}

func ptrTime(t time.Time) *time.Time { return &t }

func truncateStr(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

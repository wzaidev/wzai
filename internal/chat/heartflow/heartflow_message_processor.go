package heartflow

import (
	"context"
	"fmt"
	"strings"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
)

// HeartFCMessageReceiver 是心流处理器，负责处理接收到的消息并路由到运行时。
//
// 对应 Python：heartflow_message_processor.HeartFCMessageReceiver。
// Python 版还包含兴趣度计算、关系处理等；Go 版聚焦在把消息接入运行时，
// 具体决策逻辑由 Runtime 实现完成。
type HeartFCMessageReceiver struct {
	manager *HeartflowManager
	log     *logger.Logger
}

// NewHeartFCMessageReceiver 创建心流消息接收器。
func NewHeartFCMessageReceiver(manager *HeartflowManager) *HeartFCMessageReceiver {
	return &HeartFCMessageReceiver{manager: manager, log: logger.Get("chat")}
}

// ProcessMessage 处理接收到的原始消息数据。
//
// 对应 Python：HeartFCMessageReceiver.process_message。
//
// 过期消息（stale）会被直接跳过：既不创建运行时，也不注册消息，
// 更不会触发回复——否则断线重连补发的旧消息会让 bot 对着旧话突然回话。
func (r *HeartFCMessageReceiver) ProcessMessage(ctx context.Context, message *datamodel.SessionMessage) error {
	if message == nil {
		return fmt.Errorf("消息为空")
	}
	if IsStaleMessage(message, time.Now(), StaleMessageWindow) {
		r.log.Warnf("跳过过期消息: message_id=%s session_id=%s", message.MessageID, message.SessionID)
		return nil
	}
	userInfo := message.MessageInfo.UserInfo
	if userInfo.UserID == "" || userInfo.UserNickname == "" {
		return fmt.Errorf("message userinfo id or nickname is missing")
	}
	if message.Platform == "" {
		return fmt.Errorf("message platform is missing")
	}

	var runtime Runtime
	if r.manager != nil {
		chat, err := r.manager.GetOrCreateHeartflowChat(ctx, message.SessionID)
		if err != nil {
			r.log.Errorf("获取心流聊天失败: %v", err)
		} else {
			runtime = chat
		}
	}

	if runtime != nil {
		if err := runtime.RegisterMessage(ctx, message); err != nil {
			r.log.Errorf("运行时注册消息失败: %v", err)
		}
	}

	r.logIncomingMessage(message)
	return nil
}

func (r *HeartFCMessageReceiver) logIncomingMessage(message *datamodel.SessionMessage) {
	groupInfo := message.MessageInfo.GroupInfo
	chatName := "私聊"
	if groupInfo != nil {
		chatName = groupInfo.GroupName
	}
	text := ""
	if message.ProcessedPlainText != nil {
		text = *message.ProcessedPlainText
	}
	preview := strings.Join(strings.Fields(text), " ")
	if len([]rune(preview)) > 200 {
		runes := []rune(preview)
		preview = string(runes[:200]) + "…（共" + itoa(len([]rune(text))) + "字，已截断）"
	}
	r.log.Infof("[%s] %s: %s", chatName, message.MessageInfo.UserInfo.UserNickname, preview)
	if preview != text {
		r.log.Debugf("[%s] %s 完整消息: %s", chatName, message.MessageInfo.UserInfo.UserNickname, text)
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// CycleDetail 是循环信息记录类。
//
// 对应 Python：heartFC_utils.CycleDetail。
type CycleDetail struct {
	CycleID        int
	ThinkingID     string
	StartTime      float64
	EndTime        *float64
	TimeRecords    map[string]float64
	LoopPlanInfo   map[string]any
	LoopActionInfo map[string]any
}

// NewCycleDetail 创建循环信息记录。
func NewCycleDetail(cycleID int) *CycleDetail {
	return &CycleDetail{
		CycleID:     cycleID,
		ThinkingID:  "",
		StartTime:   float64(time.Now().UnixNano()) / 1e9,
		TimeRecords: make(map[string]float64),
	}
}

// MarkEnd 标记循环结束。
func (c *CycleDetail) MarkEnd() {
	end := float64(time.Now().UnixNano()) / 1e9
	c.EndTime = &end
}

// RecordTime 记录某个计时器的用时。
func (c *CycleDetail) RecordTime(name string, duration float64) {
	if c.TimeRecords == nil {
		c.TimeRecords = make(map[string]float64)
	}
	c.TimeRecords[name] = duration
}

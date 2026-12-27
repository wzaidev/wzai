package agent

// 本文件对应 MaiBot v1.5.0 src/agent/messaging.py 与 images.py 的传话/通知/附图增量：
//   - resolve_chat / chats / recent：真实聊天流目录查询；
//   - tell：Agent ↔ IM 双向传话（普通聊天进入 AcpAgent 队列，Agent 回信经内部任务通道入队）；
//   - report_failure / report_approval_pending：失败与待审批 IM 通知；
//   - resolve_images：工作目录图片/relay_images hash 引用与聊天源图片适配；
//   - 无状态失败提示模板（对应 agent_acp_failure.prompt 中文文案）。
//
// 内部任务投递（heartflow_manager.enqueue_internal_task）通过 Service 注入的
// InternalTaskEnqueuer 回调接入，避免 agent 包反向依赖聊天运行时。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// InternalTaskEnqueuer 把内部任务投递到指定聊天流的 Planner/心跳运行时。
type InternalTaskEnqueuer func(
	target, sourceKind, text, reason string,
	images []*message.ImageComponent,
) (map[string]any, error)

// ChatImageResolver 可选接口：聊天目录实现它后，普通聊天附图可按消息 ID / 图片 hash 回溯。
type ChatImageResolver interface {
	ResolveSourceImages(caller, reference string) []*message.ImageComponent
}

func resolveChatInfo(sessions SessionDirectory, sessionID string) (ChatDirectoryInfo, bool) {
	if sessions == nil {
		return ChatDirectoryInfo{}, false
	}
	for _, info := range sessions.ListSessions() {
		if info.SessionID == sessionID {
			return info, true
		}
	}
	return ChatDirectoryInfo{}, false
}

func requireChatInfo(sessions SessionDirectory, sessionID string) (ChatDirectoryInfo, error) {
	info, ok := resolveChatInfo(sessions, sessionID)
	if !ok {
		return ChatDirectoryInfo{}, errors.New("找不到真实聊天流，请使用聊天列表工具查询。")
	}
	return info, nil
}

// MessagingChats 返回真实聊天流列表（按最近活跃倒序）。
func MessagingChats(sessions SessionDirectory) []map[string]any {
	if sessions == nil {
		return []map[string]any{}
	}
	infos := append([]ChatDirectoryInfo(nil), sessions.ListSessions()...)
	sort.SliceStable(infos, func(i, j int) bool {
		ai := infos[i].LastActive
		aj := infos[j].LastActive
		hasA := ai != ""
		hasB := aj != ""
		if hasA != hasB {
			return hasA
		}
		return ai > aj
	})
	out := make([]map[string]any, 0, len(infos))
	for _, info := range infos {
		out = append(out, map[string]any{
			"session_id":  info.SessionID,
			"name":        info.Name,
			"platform":    info.Platform,
			"last_active": info.LastActive,
		})
	}
	return out
}

// MessagingRecent 读取真实聊天流历史。
func MessagingRecent(sessions SessionDirectory, target string, limit int) (map[string]any, error) {
	info, err := requireChatInfo(sessions, target)
	if err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, errors.New("limit 不能为负数，0 表示全部。")
	}
	text, err := sessions.RecentMessages(target, limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{"name": info.Name, "messages": text}, nil
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func saveRelayImage(service *Service, data []byte) (*message.ImageComponent, map[string]string, error) {
	attachment, err := SaveImageAttachment(filepath.Join(service.Workspace(), "relay_images"), data)
	if err != nil {
		return nil, nil, err
	}
	component := attachment.Component()
	attachmentInfo := map[string]string{"hash": attachment.Hash, "path": attachment.Path}
	return component, attachmentInfo, nil
}

func serviceImageFile(service *Service, reference string) (string, error) {
	workspaceAbs, err := filepath.Abs(service.Workspace())
	if err != nil {
		return "", err
	}
	expanded, err := expandUserHome(reference, "")
	if err != nil {
		return "", err
	}
	target := expanded
	if !filepath.IsAbs(target) {
		target = filepath.Join(workspaceAbs, target)
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	wsEval, wsErr := filepath.EvalSymlinks(workspaceAbs)
	if wsErr != nil {
		wsEval = workspaceAbs
	}
	if !pathWithin(targetAbs, workspaceAbs) {
		return "", errors.New("附图必须位于当前 Agent 工作目录。")
	}
	if resolved, evalErr := filepath.EvalSymlinks(targetAbs); evalErr == nil {
		if !pathWithin(resolved, wsEval) {
			return "", errors.New("附图必须位于当前 Agent 工作目录。")
		}
		targetAbs = resolved
	} else if !errors.Is(evalErr, os.ErrNotExist) {
		return "", fmt.Errorf("读取图片失败: %w", evalErr)
	}
	return targetAbs, nil
}

// ResolveRelayImages 解析传话附图引用，返回消息组件与附件描述。
//
// caller == AgentID 时为 Agent 出站（引用工作目录图片路径或 relay_images hash）；
// 普通聊天为入站（引用当前聊天上下文中的图片 ID/hash，由 ChatImageResolver 提供）。
func ResolveRelayImages(
	service *Service,
	sessions SessionDirectory,
	caller string,
	references []string,
) ([]*message.ImageComponent, []map[string]string, error) {
	images := make([]*message.ImageComponent, 0)
	attachments := make([]map[string]string, 0)
	for _, ref := range references {
		if strings.TrimSpace(ref) == "" {
			return nil, nil, errors.New("images 必须是非空图片引用组成的列表")
		}
	}
	if len(references) == 0 {
		return images, attachments, nil
	}
	isOutbound := caller != AgentID
	if isOutbound {
		resolver, _ := sessions.(ChatImageResolver)
		for _, reference := range references {
			ref := strings.TrimSpace(reference)
			var matched []*message.ImageComponent
			if resolver != nil {
				matched = resolver.ResolveSourceImages(caller, reference)
				if len(matched) == 0 {
					matched = resolver.ResolveSourceImages(caller, ref)
				}
			}
			if len(matched) == 0 {
				return nil, nil, fmt.Errorf("当前聊天上下文中没有图片：%s；请使用带图消息 ID 或图片 hash", reference)
			}
			for _, original := range matched {
				if original == nil || len(original.BinaryData) == 0 {
					continue
				}
				raw := original.BinaryData
				if len(raw) > OutboundACPImageBytes {
					compressed, fitErr := FitOutboundImageBytes(raw, OutboundACPImageBytes)
					if fitErr != nil {
						return nil, nil, fitErr
					}
					raw = compressed
				}
				component, attachment, err := saveRelayImage(service, raw)
				if err != nil {
					return nil, nil, err
				}
				images = append(images, component)
				attachments = append(attachments, attachment)
			}
		}
		return images, attachments, nil
	}
	workspace := service.Workspace()
	for _, reference := range references {
		ref := strings.TrimSpace(reference)
		var data []byte
		if isLowerHex64(ref) {
			matches, _ := filepath.Glob(filepath.Join(workspace, "relay_images", ref+".*"))
			if len(matches) != 1 {
				return nil, nil, fmt.Errorf("没有唯一的工作区图片：%s", reference)
			}
			raw, err := os.ReadFile(matches[0])
			if err != nil {
				return nil, nil, fmt.Errorf("读取图片失败: %w", err)
			}
			data = raw
		} else {
			path, err := serviceImageFile(service, ref)
			if err != nil {
				return nil, nil, err
			}
			file, err := os.Open(path)
			if err != nil {
				return nil, nil, fmt.Errorf("读取图片失败: %w", err)
			}
			raw, readErr := io.ReadAll(file)
			_ = file.Close()
			if readErr != nil {
				return nil, nil, fmt.Errorf("读取图片失败: %w", readErr)
			}
			data = raw
		}
		component, attachment, err := saveRelayImage(service, data)
		if err != nil {
			return nil, nil, err
		}
		images = append(images, component)
		attachments = append(attachments, attachment)
	}
	return images, attachments, nil
}

func marshalAttachmentsJSON(attachments []map[string]string) string {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(attachments); err != nil {
		return "[]"
	}
	return strings.TrimRight(buf.String(), "\n")
}

// MessagingTell 处理 agent_talk 传话：普通聊天进入 AcpAgent 队列，Agent 回信经内部任务通道入队。
func MessagingTell(
	service *Service,
	sessions SessionDirectory,
	caller, text, target string,
	images []string,
) (map[string]any, error) {
	agent, err := service.RequireAgent()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" && len(images) == 0 {
		return nil, errors.New("传话内容不能为空。")
	}
	fromAgent := caller == AgentID
	var targetInfo, callerInfo ChatDirectoryInfo
	if fromAgent {
		targetInfo, err = requireChatInfo(sessions, target)
		if err != nil {
			return nil, err
		}
	} else {
		callerInfo, err = requireChatInfo(sessions, caller)
		if err != nil {
			return nil, err
		}
		if target != "" && target != AgentID {
			return nil, errors.New("普通聊天只能向指定 Agent 传话。")
		}
		target = AgentID
	}
	media, attachments, err := ResolveRelayImages(service, sessions, caller, images)
	if err != nil {
		return nil, err
	}
	relayID := newUUID()
	name := AgentName
	if !fromAgent {
		name = callerInfo.Name
	}
	relayText := fmt.Sprintf("[传话 %s，来自 %s，回复目标 %s]\n%s\n", relayID, name, caller, text)
	if len(attachments) > 0 {
		relayText += "附图：" + marshalAttachmentsJSON(attachments) + "\n"
	}
	relayText += "这是传话内容，可通过 agent_talk 回复；按需要回复，不必礼貌性来回传话。"

	result := map[string]any{
		"delivered": true,
		"relay_id":  relayID,
		"target":    target,
		"images":    attachments,
	}
	if fromAgent {
		receipt, err := service.enqueueInternalTask(target, "agent_relay", relayText,
			AgentName+"传话", media)
		if err != nil {
			return nil, err
		}
		result["name"] = targetInfo.Name
		for key, value := range receipt {
			result[key] = value
		}
		return result, nil
	}
	taskID, err := agent.Enqueue(relayText, media, "user", caller, "")
	if err != nil {
		return nil, err
	}
	scopeKey := agent.ScopeKeyFor(caller)
	ownQueuePosition := 0
	posCounter := 0
	for _, record := range agent.inboxSnapshot() {
		if stringValueOrEmpty(record["reply_to"]) == caller {
			posCounter++
			if stringValueOrEmpty(record["id"]) == taskID {
				ownQueuePosition = posCounter
				break
			}
		}
	}
	stillQueued := ownQueuePosition > 0
	var ownActive bool
	if agent.UsesPerChatSessions() {
		service.mu.RLock()
		_, ownActive = service.activeTurns[scopeKey]
		service.mu.RUnlock()
	} else {
		agent.mu.Lock()
		pendingEntry, hasPending := agent.pendingTurns[scopeKey]
		agent.mu.Unlock()
		ownActive = hasPending && strings.TrimSpace(stringValueOrEmpty(pendingEntry["chat_id"])) == caller
	}
	paused := service.Paused()
	result["name"] = AgentName
	result["task_id"] = taskID
	result["queued"] = stillQueued
	result["paused"] = paused
	result["scope_key"] = scopeKey
	result["queue_position"] = ownQueuePosition
	result["active_in_scope"] = ownActive
	if paused {
		result["notice"] = "Agent 已暂停，消息仅入队；请在 WebUI 恢复后执行。"
	}
	return result, nil
}

func failurePromptText(agentName, taskIDs, errorText string) string {
	return fmt.Sprintf("[Agent 任务失败通知]\n执行者：%s\n任务：%s\n错误：%s\n"+
		"本轮已结束，已有输出及操作保留，原任务未自动重发。请向用户说明失败；"+
		"修正模型或配置后，用户可以发送“继续”或新的请求。不要因收到此通知自动重试或来回传话。",
		agentName, taskIDs, errorText)
}

// MessagingReportFailure 将失败事实回报给原聊天的 Planner，不冒充外部 Agent 的回复。
func MessagingReportFailure(service *Service, target string, taskIDs []string, errorText string) error {
	sessions := service.sessionDirectory()
	if _, err := requireChatInfo(sessions, target); err != nil {
		return err
	}
	messageText := failurePromptText(AgentName, strings.Join(taskIDs, ", "), errorText)
	_, err := service.enqueueInternalTask(target, "agent_relay", messageText,
		AgentName+"执行失败", nil)
	return err
}

// MessagingReportApprovalPending 当 IM 任务进入 WebUI 人工审批时主动通知原聊天。
func MessagingReportApprovalPending(
	service *Service,
	target, toolTitle, requestID, scopeKey, turnToken string,
) error {
	sessions := service.sessionDirectory()
	if _, err := requireChatInfo(sessions, target); err != nil {
		return err
	}
	cleanTitle := strings.TrimSpace(toolTitle)
	if cleanTitle == "" {
		cleanTitle = "外部工具操作"
	}
	if requestID != "" {
		agent := service.Agent()
		if agent == nil {
			return nil
		}
		if scopeKey != "" && turnToken != "" && agent.CurrentTurnToken(scopeKey) != turnToken {
			return nil
		}
		controller := agent.permissions
		controller.mu.Lock()
		waiter, ok := controller.waiters[requestID]
		if ok && waiter != nil && waiter.done {
			ok = false
		}
		var fallbackReqID string
		if !ok && scopeKey != "" {
			for reqID, candidate := range controller.waiters {
				if candidate != nil && !candidate.done && candidate.scopeKey == scopeKey {
					fallbackReqID = reqID
					break
				}
			}
		}
		controller.mu.Unlock()
		if !ok {
			if fallbackReqID == "" {
				return nil
			}
			if title := strings.TrimSpace(agent.tracker.PendingPermissionTitle(fallbackReqID)); title != "" {
				cleanTitle = title
			}
		}
	}
	approvalTimeout := service.Config().ACPApprovalTimeout
	timeoutHint := "等待审批期间不计入单轮执行超时"
	if approvalTimeout > 0 {
		timeoutHint = fmt.Sprintf("等待审批期间不计入单轮执行超时，但超过 %gs 未处理将自动取消本轮并释放队列", approvalTimeout)
	}
	messageText := fmt.Sprintf(
		"[审批等待] %s 正在请求执行「%s」，当前策略需要人工审批，请在 WebUI 的 Agent 页面批准或拒绝后继续执行（%s）。",
		AgentName, cleanTitle, timeoutHint)
	_, err := service.enqueueInternalTask(target, "agent_relay", messageText,
		AgentName+"等待人工审批", nil)
	return err
}

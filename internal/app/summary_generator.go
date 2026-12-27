package app

// 本文件把 memoryflow 的“聊天摘要空转”接上真实正文生成。
//
// 设计与 Hermes / Python 版对齐的关键点：
//   - 只把触发窗口的消息交给模型，而不是把整个会话都塞进 prompt；
//   - 复用现有的 a_memorix_chat_summary 增量提示词与 [auxiliary] memory 档位；
//   - 模型没有新事实时返回空字符串，调用方不写空记忆；
//   - 调用失败、提示词缺失或 JSON 非法时返回错误，绝不静默落一条空摘要。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/prompt"
	"github.com/maibot/maibot/internal/services/messageservice"
)

// chatSummaryCompleter 只暴露摘要生成需要的 LLM 能力，便于行为测试注入。
type chatSummaryCompleter interface {
	CompleteWithQuality(ctx context.Context, taskName string, req *llm.ChatRequest) (*llm.ChatResponse, config.ModelInfo, error)
}

// chatSummaryGenerator 读取消息窗口、渲染增量提示词并解析模型 JSON 里的 summary。
type chatSummaryGenerator struct {
	llm      chatSummaryCompleter
	prompts  *prompt.Manager
	botName  string
	taskName string
}

// newChatSummaryGenerator 构造生产生成器；[auxiliary] memory 档位在构造时解析一次。
func newChatSummaryGenerator(llmMgr *llm.Manager, prompts *prompt.Manager, botName string) *chatSummaryGenerator {
	// 没有模型管理器时保持 nil 生成器：调用方 fail closed 并记录配置错误，
	// 而不是在后台 worker 里 panic。
	if llmMgr == nil {
		return nil
	}
	taskName := llmMgr.AuxiliaryTaskSlot(config.AuxiliaryMemory, "memory")
	return &chatSummaryGenerator{
		llm:      llmMgr,
		prompts:  prompts,
		botName:  strings.TrimSpace(botName),
		taskName: taskName,
	}
}

// GenerateSummary 实现 memoryflow.SummaryGenerator。
// messageLimit 是本轮待摘要的新消息数；endTime 把窗口严格截到触发时点。
func (g *chatSummaryGenerator) GenerateSummary(
	ctx context.Context,
	sessionID string,
	messageLimit int,
	endTime time.Time,
) (string, error) {
	if sessionID == "" {
		return "", fmt.Errorf("缺少聊天流 id")
	}
	if messageLimit <= 0 {
		return "", fmt.Errorf("摘要窗口大小必须大于 0")
	}
	messages, err := messageservice.FindMessages(ctx, messageservice.FindOptions{
		SessionID: sessionID,
		Limit:     messageLimit,
		// FindMessages 按倒序取最新 N 条；异步 worker 可能晚于触发点运行，
		// 这里显式截断到触发时点，防止把触发之后才落库的消息混进本轮窗口。
		EndTime: &endTime,
	})
	if err != nil {
		return "", fmt.Errorf("读取会话 %s 的消息窗口失败: %w", sessionID, err)
	}
	if len(messages) == 0 {
		return "", nil
	}
	conversation, err := g.buildSummaryConversation(messages)
	if err != nil {
		return "", err
	}
	if conversation.history == "" {
		return "", nil
	}

	content, err := g.renderPrompt(conversation)
	if err != nil {
		return "", err
	}
	resp, _, err := g.llm.CompleteWithQuality(ctx, g.taskName, &llm.ChatRequest{
		Messages: []llm.ContentMessage{llm.UserText(content)},
	})
	if err != nil {
		return "", fmt.Errorf("调用摘要模型失败: %w", err)
	}
	if resp == nil {
		return "", fmt.Errorf("摘要模型返回空结果")
	}
	payload, err := resp.JSON()
	if err != nil {
		return "", fmt.Errorf("解析会话 %s 的摘要输出失败: %w", sessionID, err)
	}
	summary, ok := payload["summary"].(string)
	if !ok {
		return "", fmt.Errorf("摘要输出缺少 summary 字段")
	}
	return strings.TrimSpace(summary), nil
}

// promptContext 是渲染提示词所需的标识映射与聊天文本。
type promptContext struct {
	identityCatalog string
	history         string
}

// buildSummaryConversation 把倒序查询结果整理成时间正序，并给确定发送者分配 [Un] 标记。
func (g *chatSummaryGenerator) buildSummaryConversation(messages []db.Message) (promptContext, error) {
	ordered := make([]db.Message, len(messages))
	for i, msg := range messages {
		ordered[len(messages)-1-i] = msg
	}

	type chatIdentity struct {
		userID   string
		names    []string
		seenName map[string]bool
		isBot    bool
	}
	identities := make(map[string]*chatIdentity)
	var identityOrder []string
	identityFor := func(msg db.Message) string {
		key := msg.UserID
		if key == "" {
			key = "nickname:" + msg.UserNickname
		}
		identity, ok := identities[key]
		if !ok {
			identity = &chatIdentity{userID: msg.UserID, seenName: map[string]bool{}}
			identities[key] = identity
			identityOrder = append(identityOrder, key)
		}
		for _, name := range []string{msg.UserNickname, deref(msg.UserCardname)} {
			name = strings.TrimSpace(name)
			if name == "" || identity.seenName[name] {
				continue
			}
			identity.names = append(identity.names, name)
			identity.seenName[name] = true
		}
		if msg.AccountID != nil && *msg.AccountID == msg.UserID {
			identity.isBot = true
		}
		return fmt.Sprintf("[U%d]", len(identityOrder))
	}

	var catalog []string
	var history []string
	for _, msg := range ordered {
		marker := identityFor(msg)
		text := ""
		if msg.ProcessedPlainText != nil {
			text = strings.TrimSpace(*msg.ProcessedPlainText)
		}
		if text == "" {
			continue
		}
		history = append(history, fmt.Sprintf(
			"%s [%s] [消息ID:%s] %s",
			marker,
			msg.Timestamp.Format("2006-01-02 15:04:05"),
			msg.MessageID,
			text,
		))
	}
	for _, key := range identityOrder {
		identity := identities[key]
		names := strings.Join(identity.names, "；")
		if names == "" {
			names = "未知"
		}
		userID := strings.TrimSpace(identity.userID)
		if userID == "" {
			userID = "未提供"
		}
		catalog = append(catalog, fmt.Sprintf(
			"%s names=%s user_id=%s is_bot=%t",
			keyForIdentity(identityOrder, key), names, userID, identity.isBot,
		))
	}
	return promptContext{
		identityCatalog: strings.Join(catalog, "\n"),
		history:         strings.Join(history, "\n"),
	}, nil
}

// keyForIdentity 只是让下面循环里的标记分配与 catalog 展示保持同一顺序。
func keyForIdentity(keys []string, target string) string {
	for index, key := range keys {
		if key == target {
			return fmt.Sprintf("[U%d]", index+1)
		}
	}
	return "[U0]"
}

// renderPrompt 复用 a_memorix_chat_summary.prompt；只提供本轮窗口，不伪造历史。
func (g *chatSummaryGenerator) renderPrompt(conversation promptContext) (string, error) {
	if g.prompts == nil {
		return "", fmt.Errorf("摘要提示词管理器未配置")
	}
	p, err := g.prompts.GetPrompt("a_memorix_chat_summary")
	if err != nil || p == nil {
		return "", fmt.Errorf("缺少 a_memorix_chat_summary 提示词模板: %w", err)
	}
	p.AddContext("bot_name", firstNonEmpty(g.botName, "wzai"))
	p.AddContext("personality_context", "无")
	p.AddContext("identity_catalog", conversation.identityCatalog)
	p.AddContext("previous_summary_context", "未提供（仅依据本轮聊天窗口提取）")
	p.AddContext("chat_history", conversation.history)
	p.AddContext("image_evidence_catalog", "无")
	return g.prompts.Render(p)
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

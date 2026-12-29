package app

// 本文件实现智能学习循环（表达方式 + 黑话自动学习）。
//
// 对应 Python：src/learners/expression_learner.py + jargon_learner.py
// 的"从聊天上下文批量学习"能力。Go 侧此前只有解析器（internal/learn），
// 没有真正的学习循环；这里补上：
//
//	定时（或消息阈值触发）→ 从 mai_messages 拉最近消息
//	→ 按 learn_style / learn_jargon prompt 让 LLM 抽取
//	→ 解析 JSON → 写入 expressions / jargons 表（去重、计数累加）
//
// 学习结果不会立刻影响回复风格，而是进入答案池由 replyer 加权抽样，
// 与 Python 版 behavior_learner 一致。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/accounts"
	"github.com/maibot/maibot/internal/common/async"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/learn"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/prompt"
)

// learnerBatchSize 是单次学习读取的消息条数上限。
const learnerBatchSize = 60

// learningLoop 是学习循环的依赖集合。
type learningLoop struct {
	gdb     *gorm.DB
	llm     *llm.Manager
	prompts *prompt.Manager
	cfg     *config.Manager
	log     *logger.Logger
	// accounts / agentID 用于按 target 解析群级模型覆盖（可为 nil/0 = 关闭）。
	accounts *accounts.Service
	agentID  uint
}

// newLearningLoop 创建学习循环。
func newLearningLoop(gdb *gorm.DB, llmMgr *llm.Manager, prompts *prompt.Manager, cfg *config.Manager) *learningLoop {
	return &learningLoop{gdb: gdb, llm: llmMgr, prompts: prompts, cfg: cfg, log: logger.Get("learner")}
}

// RunOnce 执行一轮学习（表达方式 + 黑话）。
func (l *learningLoop) RunOnce(ctx context.Context) error {
	cfg := l.cfg.Config()
	if !l.hasLearnerModel() {
		l.log.Debug("未配置 learner 模型，跳过学习")
		return nil
	}

	// 逐个启用的学习目标（群/私聊）执行。
	targets := l.learningTargets(cfg)
	if len(targets) == 0 {
		l.log.Debug("没有启用学习的目标会话，跳过学习")
		return nil
	}

	var firstErr error
	for _, target := range targets {
		if err := l.learnForTarget(ctx, cfg, target); err != nil {
			l.log.Warnf("学习目标 %s 处理失败: %v", target.ItemID, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// hasLearnerModel 判断是否配置了学习模型。
func (l *learningLoop) hasLearnerModel() bool {
	if l.llm == nil {
		return false
	}
	cfg := l.llm.Config()
	if cfg == nil {
		return false
	}
	return len(cfg.Resolve("learner")) > 0 || len(cfg.Resolve("utils")) > 0
}

// learningTargets 返回启用了学习的目标。
func (l *learningLoop) learningTargets(cfg *config.Config) []config.LearningItem {
	out := make([]config.LearningItem, 0, len(cfg.Expression.LearningList)+len(cfg.Jargon.LearningList))
	for _, item := range cfg.Expression.LearningList {
		if item.Learn {
			out = append(out, item)
		}
	}
	for _, item := range cfg.Jargon.LearningList {
		if item.Learn {
			out = append(out, item)
		}
	}
	return out
}

// learnForTarget 对单个目标执行表达方式与黑话学习。
func (l *learningLoop) learnForTarget(ctx context.Context, cfg *config.Config, target config.LearningItem) error {
	ctx = l.groupModelContext(ctx, target)
	messages, err := l.recentMessages(ctx, target, learnerBatchSize)
	if err != nil {
		return err
	}
	if len(messages) < 6 {
		return nil // 样本太少，学了也不准
	}

	chatStr := l.formatMessages(messages, cfg.Bot.Nickname)
	if strings.TrimSpace(chatStr) == "" {
		return nil
	}

	// 1. 表达方式学习。
	if err := l.learnExpressions(ctx, cfg, target, chatStr); err != nil {
		l.log.Warnf("表达方式学习失败: %v", err)
	}
	// 2. 黑话学习。
	if err := l.learnJargon(ctx, cfg, target, chatStr); err != nil {
		l.log.Warnf("黑话学习失败: %v", err)
	}
	return nil
}

// groupModelContext 为群学习目标附加群级模型覆盖 context；无覆盖/非群/无
// 控制面时原样返回 ctx，行为与旧版一致。只作用于当前 target 的本地 ctx。
func (l *learningLoop) groupModelContext(ctx context.Context, target config.LearningItem) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if l == nil || l.accounts == nil || l.agentID == 0 {
		return ctx
	}
	if !strings.EqualFold(strings.TrimSpace(target.Type), "group") {
		return ctx
	}
	platform := strings.TrimSpace(target.Platform)
	groupID := strings.TrimSpace(target.ItemID)
	if platform == "" || groupID == "" {
		return ctx
	}
	eff, err := l.accounts.EffectiveGroupSetting(l.agentID, platform, groupID)
	if err != nil || eff == nil || eff.Model == nil {
		return ctx
	}
	ov := llm.ModelOverride{
		Provider: eff.Model.Provider, BaseURL: eff.Model.BaseURL,
		Model: eff.Model.Model, APIKey: eff.Model.APIKey,
	}
	if ov.IsZero() {
		return ctx
	}
	return llm.WithModelOverride(ctx, ov)
}

// recentMessages 拉取目标会话最近消息（含会话内机器人自身消息，用于排除）。
func (l *learningLoop) recentMessages(ctx context.Context, target config.LearningItem, limit int) ([]db.Message, error) {
	q := l.gdb.WithContext(ctx).Model(&db.Message{})
	switch target.Type {
	case "group":
		q = q.Where("platform = ? AND group_id = ?", target.Platform, target.ItemID)
	case "private":
		q = q.Where("platform = ? AND user_id = ? AND group_id IS NULL", target.Platform, target.ItemID)
	default:
		return nil, fmt.Errorf("未知学习目标类型: %s", target.Type)
	}
	var messages []db.Message
	err := q.Order("timestamp DESC").Limit(limit).Find(&messages).Error
	if err != nil {
		return nil, err
	}
	// 反转为时间正序，便于拼 prompt。
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}
	return messages, nil
}

// formatMessages 把消息拼成学习 prompt 需要的对话文本。
//
// 用 [id:N] 标记每条消息，供 LLM 在结果里回填来源（对应 Python 的
// message_id 引用机制）。机器人自身发言标记为 SELF。
func (l *learningLoop) formatMessages(messages []db.Message, botNickname string) string {
	var b strings.Builder
	for _, m := range messages {
		if m.ProcessedPlainText == nil || strings.TrimSpace(*m.ProcessedPlainText) == "" {
			continue
		}
		speaker := m.UserNickname
		if m.UserCardname != nil && *m.UserCardname != "" {
			speaker = *m.UserCardname
		}
		if speaker == botNickname {
			speaker = "SELF"
		}
		fmt.Fprintf(&b, "[id:%s] %s: %s\n", m.MessageID, speaker, *m.ProcessedPlainText)
	}
	return b.String()
}

// learnExpressions 调用 LLM 抽取表达方式并入库。
func (l *learningLoop) learnExpressions(ctx context.Context, cfg *config.Config, target config.LearningItem, chatStr string) error {
	p, err := l.prompts.GetPrompt("learn_style")
	if err != nil || p == nil {
		l.log.Debug("缺少 learn_style 提示词模板，跳过表达方式学习")
		return nil
	}
	rendered, err := l.renderPrompt(p, chatStr)
	if err != nil {
		return err
	}
	resp, _, err := l.llm.CompleteWithQuality(ctx, "learner", &llm.ChatRequest{
		Messages: []llm.ContentMessage{llm.UserText(rendered)},
	})
	if err != nil {
		return err
	}
	items, _ := learn.ParseExpressionResponse(resp.Content)
	if len(items) == 0 {
		return nil
	}

	stored := 0
	for _, item := range items {
		situation := strings.TrimSpace(item.Situation)
		style := strings.TrimSpace(item.Style)
		if situation == "" || style == "" {
			continue
		}
		if learn.IsPromptExampleExpressionStyle(style) || learn.NormalizeExpressionStyle(style) == "" {
			continue // 过滤 prompt 示例与噪音
		}
		if err := l.upsertExpression(ctx, cfg, target, situation, style); err != nil {
			l.log.Warnf("写入表达方式失败: %v", err)
			continue
		}
		stored++
	}
	if stored > 0 {
		l.log.Infof("表达方式学习完成：目标=%s 新增/更新 %d 条", target.ItemID, stored)
	}
	return nil
}

// upsertExpression 去重写入表达方式（相同 situation+style 累加计数）。
func (l *learningLoop) upsertExpression(ctx context.Context, cfg *config.Config, target config.LearningItem, situation, style string) error {
	now := time.Now()
	var existing db.Expression
	err := l.gdb.WithContext(ctx).
		Where("situation = ? AND style = ?", situation, style).
		First(&existing).Error
	if err == nil {
		return l.gdb.WithContext(ctx).Model(&db.Expression{}).Where("id = ?", existing.ID).
			Updates(map[string]any{"count": existing.Count + 1, "last_active_time": now}).Error
	}
	if !isNotFound(err) {
		return err
	}

	sessionID := target.ItemID
	expr := db.Expression{
		Situation:      situation,
		Style:          style,
		ContentList:    "[]",
		Count:          1,
		LastActiveTime: now,
		CreateTime:     now,
		SessionID:      &sessionID,
		// 与 Python 一致：默认需要人工确认才进入正式池（checked）。
		Checked: !cfg.Expression.ExpressionCheckedOnly,
	}
	return l.gdb.WithContext(ctx).Create(&expr).Error
}

// learnJargon 调用 LLM 抽取黑话并入库。
func (l *learningLoop) learnJargon(ctx context.Context, cfg *config.Config, target config.LearningItem, chatStr string) error {
	enabled := false
	for _, item := range cfg.Jargon.LearningList {
		if item.Learn && item.ItemID == target.ItemID {
			enabled = true
			break
		}
	}
	if !enabled {
		return nil
	}

	p, err := l.prompts.GetPrompt("learn_jargon")
	if err != nil || p == nil {
		l.log.Debug("缺少 learn_jargon 提示词模板，跳过黑话学习")
		return nil
	}
	rendered, err := l.renderPrompt(p, chatStr)
	if err != nil {
		return err
	}
	resp, _, err := l.llm.CompleteWithQuality(ctx, "learner", &llm.ChatRequest{
		Messages: []llm.ContentMessage{llm.UserText(rendered)},
	})
	if err != nil {
		return err
	}
	items := learn.ParseJargonResponse(resp.Content)
	if len(items) == 0 {
		return nil
	}

	stored := 0
	for _, item := range items {
		content := strings.TrimSpace(item.Content)
		if content == "" || learn.IsSingleCharJargon(content) {
			continue
		}
		if err := l.upsertJargon(ctx, target, content); err != nil {
			l.log.Warnf("写入黑话失败: %v", err)
			continue
		}
		stored++
	}
	if stored > 0 {
		l.log.Infof("黑话学习完成：目标=%s 新增/更新 %d 条", target.ItemID, stored)
	}
	return nil
}

// upsertJargon 去重写入黑话，并按会话累加出现次数。
func (l *learningLoop) upsertJargon(ctx context.Context, target config.LearningItem, content string) error {
	now := time.Now()
	var existing db.Jargon
	err := l.gdb.WithContext(ctx).Where("content = ?", content).First(&existing).Error
	if err == nil {
		dict := existing.SessionIDDict
		if dict == "" || dict == "{}" {
			dict = fmt.Sprintf(`{"%s": 1}`, target.ItemID)
		}
		return l.gdb.WithContext(ctx).Model(&db.Jargon{}).Where("id = ?", existing.ID).
			Updates(map[string]any{
				"count":             existing.Count + 1,
				"session_id_dict":   dict,
				"updated_timestamp": now,
			}).Error
	}
	if !isNotFound(err) {
		return err
	}

	jargon := db.Jargon{
		Content:          content,
		Meaning:          "",
		SessionIDDict:    fmt.Sprintf(`{"%s": 1}`, target.ItemID),
		Count:            1,
		IsJargon:         boolPtr(true),
		IsComplete:       false,
		IsGlobal:         false,
		CreatedBy:        db.JargonCreatedByAI,
		CreatedTimestamp: now,
		UpdatedTimestamp: now,
	}
	return l.gdb.WithContext(ctx).Create(&jargon).Error
}

// renderPrompt 渲染提示词模板（把 {chat_str} 替换为对话文本）。
//
// 模板里写的是单花括号 {chat_str}（prompts/*/learn_style.prompt 等），
// 而 Manager.Render 遇到**缺失的内容块**会直接报错 ——
// 所以必须在渲染**之前**把对话文本注册成上下文。
//
// 以前这里是「先渲染、再 ReplaceAll」，而渲染在缺少 {chat_str} 时就已经失败了，
// ReplaceAll 永远执行不到 → learnExpressions / learnJargon 每次都失败，
// 整条学习链路是坏的。
func (l *learningLoop) renderPrompt(p *prompt.Prompt, chatStr string) (string, error) {
	if p == nil {
		return "", fmt.Errorf("提示词为空")
	}
	// 克隆一份再注入上下文：不污染调用方持有的提示词实例。
	clone := p.Clone()
	clone.AddContext("chat_str", chatStr)
	return l.prompts.Render(clone)
}

// ScheduleLearning 把学习循环注册为周期任务。
//
// 默认每 30 分钟跑一轮；也可由消息阈值触发（见 OnMessage 计数）。
func (l *learningLoop) ScheduleLearning(ctx context.Context, mgr *async.Manager) {
	mgr.Add(ctx, async.FuncTask{
		TaskName: "expression_learning",
		Every:    30 * time.Minute,
		Fn:       l.RunOnce,
	})
}

func isNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "record not found")
}

func boolPtr(b bool) *bool { return &b }

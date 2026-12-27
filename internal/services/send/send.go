// Package sendservice 封装出站消息的发送逻辑。
//
// 对应 Python 版 src/services/send_service.py：
//   - 统一内部模块的出站发送入口
//   - 速率限制、打字延迟、回复拆分、引用处理、表情附件
//   - 通过 PlatformSender 接口投递到具体平台，不直接依赖 platformio/chat 包
//
// 设计原则：
//   - 不导入 internal/chat、internal/maisaka、internal/platformio、internal/webui、
//     internal/plugin、internal/memory
//   - 通过 PlatformSender 接口解耦具体发送实现
package sendservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/services/ratelimit"
	"github.com/maibot/maibot/internal/services/retry"
	"gorm.io/gorm"
)

// 日志器。
var log = logger.Get("send_service")

// SendOptions 控制一次发送行为，对应 Python 版 send_session_message 的关键字参数。
type SendOptions struct {
	StreamID            string
	ReplyTo             string // 被引用消息 ID；空表示不引用
	Typing              bool   // 是否模拟打字
	StorageMessage      bool   // 发送成功后是否写库
	ShowLog             bool   // 是否输出日志
	SelectedExpressions []int  // 表情候选索引（透传给平台）
}

// SendResult 是一次发送的结果。
type SendResult struct {
	Sent              bool
	PlatformMessageID string
	Components        []datamodel.Component
	// Outcome 是这次投递的**结构化结果**（成功/失败/未投递，以及分段进度）。
	//
	// 为什么要有它：一次投递失败之后，「能不能再发一次」取决于**消息到底送没送到**，
	// 而不是「错误看起来严不严重」。只有 error 的话，上层分不出
	// "确定没发"（可以重发）与"可能已发"（重发会重复送达）——
	// 前者会让限流抖动永久丢消息，后者会让用户收到两条一样的消息。
	//
	// ⚠️ 失败时**也会返回非 nil 的 SendResult**（Sent=false），
	// 这样 outcome 在任何出口都拿得到（不必先去猜 error 里有没有东西）。
	Outcome contracts.DeliveryOutcome
	// DeliveryID 是这次投递的标识（一次投递调用一个）。
	//
	// 用途：投递结果不确定（failed_ambiguous）时，人可以拿它去**账本**里
	// 查"我们到底试了几次、平台回了什么" —— 而不是只看到一句"发送失败"。
	DeliveryID string
}

// PlatformSender 是平台发送接口，由 platformio 层实现。
// 对应 Python 版通过 Platform IO manager 投递消息。
type PlatformSender interface {
	// Send 把消息组件投递到目标会话。
	Send(ctx context.Context, sessionID string, components []datamodel.Component, opts contracts.OutboundOptions) (string, error)
}

// EmojiAttacher 可选接口：发送前附加表情包。
type EmojiAttacher interface {
	// AttachEmoji 返回要附加的表情组件；返回 nil 表示不附加。
	AttachEmoji(ctx context.Context, components []datamodel.Component, emotion string) ([]datamodel.Component, error)
}

// Service 是发送服务。
type Service struct {
	sender      PlatformSender
	limiter     *ratelimit.Limiter
	emoji       EmojiAttacher
	charsPerSec float64
	// ledger 是投递账本：每一次投递尝试都记一笔，供事后核对
	// （尤其是 failed_ambiguous —— 可能已送达、我们禁止重发，
	//  至少要让人查得到"我们到底做了什么"）。
	ledger *DeliveryLedger
	// staging 是**分段正文的进程内暂存**（正文**只存在这里一份** ✓）。
	//
	// ⚠️ **为什么暂存在投递服务这一侧** ✓：
	// 只有投递服务知道「这条消息一共拆成几段、其中几段**已经确认送达**」——
	// 桥接驱动（pkg/agent/driver.go）在投递服务**下游**，一次只看得到**当前这一段**，
	// 它暂存出来的段引用与投递服务的分段进度对不上（⇒ 续传必然 fail closed ✗）。
	// ⇒ 暂存**只存一份**（在投递服务）✓：内存与口径都一致 ✓。
	staging *retry.SegmentStaging
}

// NewService 创建发送服务。
func NewService(sender PlatformSender, limiter *ratelimit.Limiter, charsPerSec float64) *Service {
	if charsPerSec <= 0 {
		charsPerSec = 10
	}
	return &Service{
		sender:      sender,
		limiter:     limiter,
		charsPerSec: charsPerSec,
		ledger:      NewDeliveryLedger(DefaultLedgerMaxEntries),
		staging:     retry.DefaultSegmentStaging(),
	}
}

// SetStaging 替换分段正文暂存（测试用；生产用进程级默认暂存 ✓）。
//
// ⚠️ 换暂存 = 换一份正文存放点 ⇒ **同一时刻只应有一份在用** ✓
// （两处都存 ⇒ 双份暂存 ⇒ 内存翻倍、口径不一致 ✗）。
func (s *Service) SetStaging(st *retry.SegmentStaging) {
	if s == nil || st == nil {
		return
	}
	s.staging = st
}

// SetEmojiAttacher 设置表情附件器。
func (s *Service) SetEmojiAttacher(a EmojiAttacher) { s.emoji = a }

// SetLedger 替换投递账本（用于调整条数上限或注入测试用的账本）。
func (s *Service) SetLedger(l *DeliveryLedger) {
	if l != nil {
		s.ledger = l
	}
}

// Ledger 返回投递账本。
//
// 查询入口：给 WebUI 面板 / 命令 / 人工核对用。
// ⚠️ 查账本是**纯读** —— 绝不会触发任何投递。
func (s *Service) Ledger() *DeliveryLedger { return s.ledger }

// deliveryRun 跟踪一次投递调用（标识 + 尝试计数 + 分段进度）。
type deliveryRun struct {
	// id 是这次投递的标识（跨分段、跨重试保持不变 ⇒ 账本按它成组）。
	id string
	// target 是投递目标（会话 ID）。
	target string
	// attempt 是已发起的尝试次数。
	attempt int
	// segment 是当前段（1 起）。
	segment int
	// total 是总段数。
	total int
}

// nextAttempt 记一次新的尝试并返回它的序号（1 起）。
func (r *deliveryRun) nextAttempt() int {
	r.attempt++
	return r.attempt
}

// SendText 向指定流发送文本消息，自动处理拆分、打字、限速、引用。
//
// 返回的 SendResult.Outcome 是这次投递的结构化结果：
//   - 成功：Kind=sent，Segments=Total=已发段数；
//   - 失败：Kind 是 failed_definite / failed_ambiguous，
//     Segments/Total 记录"已发出几段 / 共几段"；
//     **前段已发而后段失败 ⇒ Kind=failed_ambiguous、Retryable=false**
//     （整条重发会重复送达前段 —— 重复消息 / 半条消息事故的根因）。
//
// 失败时同一个结果也挂在错误上（contracts.DeliveryError），
// 跨包边界（contracts.Sender 只返回 error）不会丢。
func (s *Service) SendText(ctx context.Context, text string, opts SendOptions) (*SendResult, error) {
	if strings.TrimSpace(text) == "" {
		outcome := skippedDeliveryOutcome("消息内容为空")
		return &SendResult{Outcome: outcome}, newDeliveryError(outcome, fmt.Errorf("消息内容为空"))
	}
	parts := ratelimit.SplitResponse(text, 100, 5)
	if len(parts) == 0 {
		parts = []string{text}
	}
	total := len(parts)
	sent := 0
	// 投递标识：一次调用一个 ⇒ 账本按它把这次投递的所有尝试成组。
	run := &deliveryRun{id: s.ledger.NewDeliveryID(opts.StreamID), target: opts.StreamID, total: total}
	var lastResult *SendResult
	for i, part := range parts {
		select {
		case <-ctx.Done():
			// 投递前被取消：这一段根本没发出去。
			outcome := deliveryFailureOutcome(classifyDeliveryFailure(ctx.Err()), sent, total)
			return &SendResult{Sent: false, Outcome: outcome, DeliveryID: run.id},
				newDeliveryError(outcome, ctx.Err())
		default:
		}
		// 最后一条才附加引用。
		partOpts := opts
		if i < len(parts)-1 {
			partOpts.ReplyTo = ""
		}
		run.segment = i + 1
		result, err := s.sendSingle(ctx, part, partOpts, run)
		if err != nil {
			// 关键：**前几段可能已经送达** ⇒ 整条不能按"什么都没发"处理。
			outcome := deliveryFailureOutcome(result.Outcome, sent, total)
			// 部分投递 ⇒ 把**全部段正文**暂存起来（**只在投递服务这一侧存一份** ✓），
			// 并回填续传信息（SegmentRefs + 不透明 token；**正文绝不进 outcome** ✓）。
			//
			// ⚠️ 一条都没发出去（sent==0）时**不暂存** ✓：
			// 那属于「整条重发」的范畴（outcome.CanResend() ✓），不是续传 ✓。
			if sent > 0 && sent < total {
				s.stageResumeMaterial(&outcome, run, parts)
			}
			result.Outcome = outcome
			return result, newDeliveryError(outcome, err)
		}
		sent++
		lastResult = result
	}
	lastResult.Outcome = sentDeliveryOutcome(sent, total)
	lastResult.DeliveryID = run.id
	return lastResult, nil
}

// sendSingle 发送单条消息。
//
// 约定：**永远返回非 nil 的 SendResult**（失败时 Sent=false 且带上 Outcome），
// 这样调用方不必猜"result 为 nil 是不是意味着失败"。
//
// 失败时返回的是**原始错误**（未包装）：分类要读原始错误的类型
// （超时类型、net.Error 等），一旦被脱敏包装层裹住，类型信息就丢了。
// 脱敏与最终的错误包装由调用方（SendText / SendEmoji / SendImage）统一做。
//
// 每次尝试（成功或失败）都会在**投递账本**里留下一条记录 ✓ ——
// 投递结果不确定时，人要能查得到"我们到底做了什么"。
func (s *Service) sendSingle(ctx context.Context, text string, opts SendOptions, run *deliveryRun) (*SendResult, error) {
	components := []datamodel.Component{&datamodel.TextComponent{Text: text}}

	// 附加引用组件。
	if opts.ReplyTo != "" {
		components = append([]datamodel.Component{
			&datamodel.ReplyComponent{TargetMessageID: opts.ReplyTo},
		}, components...)
	}

	// 附加表情包（仅最后一条）。
	isLast := run.segment >= run.total
	if isLast && s.emoji != nil {
		if attached, err := s.emoji.AttachEmoji(ctx, components, ""); err == nil && len(attached) > 0 {
			components = attached
		}
	}

	// 速率限制。
	if s.limiter != nil {
		if err := s.limiter.Wait(ctx); err != nil {
			// 还没发出去就失败了 ⇒ 确定未送达。
			outcome := deliveryFailureOutcome(classifyDeliveryFailure(err), 0, 1)
			return &SendResult{Sent: false, Components: components, Outcome: outcome, DeliveryID: run.id},
				fmt.Errorf("速率限制等待失败: %w", err)
		}
	}

	// 模拟打字。
	if opts.Typing {
		isEmoji := false
		isImage := false
		if len(components) == 1 {
			if _, ok := components[0].(*datamodel.EmojiComponent); ok {
				isEmoji = true
			}
			if _, ok := components[0].(*datamodel.ImageComponent); ok {
				isImage = true
			}
		}
		delay := ratelimit.TypingDelay(text, isEmoji, isImage, s.charsPerSec)
		select {
		case <-ctx.Done():
			outcome := deliveryFailureOutcome(classifyDeliveryFailure(ctx.Err()), 0, 1)
			return &SendResult{Sent: false, Components: components, Outcome: outcome, DeliveryID: run.id}, ctx.Err()
		case <-time.After(delay):
		}
	}

	outbound := contracts.OutboundOptions{
		ReplyTo: opts.ReplyTo,
	}
	if opts.SelectedExpressions != nil {
		// 表情候选索引通过 additional_config 透传。
	}
	attempt := run.nextAttempt()
	platformMsgID, err := s.sender.Send(ctx, opts.StreamID, components, outbound)
	if err != nil {
		// 投递失败的错误里常带着凭据（URL 里的 api_key、Bearer token、
		// DSN 密码……），日志与上抛的文本都必须先脱敏，
		// 否则凭据会跟着错误流进日志/模型上下文。
		safeErr := RedactSensitive(err.Error())
		// 分类用**原始**错误：包装层会盖住错误类型（超时类型、net.Error）。
		outcome := classifyDeliveryFailure(err)
		// 日志里带上投递标识与结果类别 ⇒ 这行日志本身就是**可核对的证据**
		// （账本是内存索引，日志是持久的那一份）。
		log.Warnf("发送消息失败: delivery=%s stream=%s kind=%s attempt=%d/%d segment=%d/%d error=%s",
			run.id, opts.StreamID, outcome.Kind, attempt, run.attempt, run.segment, run.total, safeErr)
		s.recordAttempt(run, attempt, "", outcome, safeErr)
		return &SendResult{Sent: false, Components: components, Outcome: outcome, DeliveryID: run.id}, err
	}
	if opts.ShowLog {
		log.Infof("发送成功: stream=%s preview=%s", opts.StreamID, truncatePreview(text, 160))
	}
	s.recordAttempt(run, attempt, platformMsgID, contracts.DeliveryOutcome{Kind: contracts.DeliverySent}, "")
	return &SendResult{
		Sent:              true,
		PlatformMessageID: platformMsgID,
		Components:        components,
		DeliveryID:        run.id,
	}, nil
}

// recordAttempt 把一次投递尝试记进账本。
func (s *Service) recordAttempt(run *deliveryRun, attempt int, messageID string, outcome contracts.DeliveryOutcome, reason string) {
	s.ledger.Record(DeliveryLedgerEntry{
		DeliveryID: run.id,
		MessageID:  messageID,
		Target:     run.target,
		Kind:       outcome.Kind,
		Reason:     reason,
		Retryable:  outcome.Retryable,
		Attempt:    attempt,
		Segment:    run.segment,
		Total:      run.total,
	})
}

// stageResumeMaterial 把**全部段正文**暂存起来，并回填 outcome 的续传信息。
//
// ⚠️ **正文只在暂存里** ✓：outcome 只带 SegmentRef（序号/标识/长度）
// + 一个不透明 token ⇒ **正文绝不进 outcome / 日志 / JSON** ✓。
//
// 必须暂存**全部**段（不只是失败的那一段）：续传要发的是
// 「已送达之后的**所有**段」—— 失败段之后还没发过的段也要有正文，
// 否则计划会因为段数对不上而 fail closed（宁可不可续传，也不错发）✓。
//
// 暂存失败（超长/已满）⇒ **不写**续传信息 ⇒ outcome.CanResume() 为 false
// ⇒ 不可续传（fail closed ✓）✓。
func (s *Service) stageResumeMaterial(outcome *contracts.DeliveryOutcome, run *deliveryRun, bodies []string) {
	if outcome == nil || run == nil || len(bodies) == 0 || s.staging == nil {
		return
	}
	token, refs, err := s.staging.Put(bodies)
	if err != nil {
		// ⚠️ 日志里**只有计数**，没有正文 ✓。
		log.Warnf("分段正文暂存失败 ⇒ 本次投递不可续传: delivery=%s segments=%d error=%v",
			run.id, len(bodies), err)
		return
	}
	outcome.ResumeToken = token
	outcome.SegmentRefs = refs
	// 账本里也留一份**续传材料**（token + 段引用；**没有正文** ✓）——
	// 这样人在 WebUI 上能看到「这条可以续传」并**手动点一下** ✓。
	s.ledger.AttachResume(run.id, token, refs)
}

// ResumeResult 是一次**人工续传**的结果。
type ResumeResult struct {
	// DeliveryID 是这次续传的新投递标识（与原投递分开记账 ✓）。
	DeliveryID string `json:"delivery_id"`
	// SessionID 是投递目标（会话 ID）。
	SessionID string `json:"session_id"`
	// ResumedSegments 是本次续传实际发出的段数（= 剩余段数 ✓）。
	ResumedSegments int `json:"resumed_segments"`
	// MessageIDs 是平台返回的消息 ID（每段一个 ✓）。
	MessageIDs []string `json:"message_ids"`
}

// ResumableDeliveries 列出**待人工续传**的投递（**纯读** ✓：列 ≠ 发 ✓）。
//
// ⚠️ 查这些记录**绝不会**触发任何投递 ✓ —— 续传只由人显式点一下才发生 ✓。
func (s *Service) ResumableDeliveries(limit int) []PendingResume {
	if s == nil {
		return nil
	}
	return s.ledger.RecentResumable(limit)
}

// ResumeDelivery **人工触发**续传：只发**还没送达**的那几段。
//
// ⚠️⚠️ **这条路径只由人显式触发** ✓ —— 重试调度器**绝不**接进投递链路 ✓：
//
//   - 接进投递链路 ⇒ 要么阻塞回复链路 ✗；
//   - 要么变成后台异步 ⇒「用户先看到报错、随后又收到消息」✗ —— 那比不重试更糟 ✗。
//
// ⇒ 续传必须是「有人明确点一下才发」✓（入口：WebUI 的
// POST /api/delivery/:id/resume ✓ —— 人看到投递账本里的那条记录，点「续传」✓）。
//
// fail closed：暂存缺失 / 过期 / 被淘汰 ⇒ **一条都不发** ✓。
func (s *Service) ResumeDelivery(ctx context.Context, deliveryID string) (ResumeResult, error) {
	if s == nil {
		return ResumeResult{}, errors.New("发送服务不可用")
	}
	pending, ok := s.ledger.PendingResume(deliveryID)
	if !ok {
		return ResumeResult{}, errors.New("该投递没有可续传的材料（不是部分投递，或材料已被淘汰）")
	}
	// 用 outcome 的形状重建续传计划（**复用 retry.BuildResumePlan** ✓ —— 不另造 ✓）。
	outcome := contracts.DeliveryOutcome{
		Kind:        contracts.DeliveryFailedAmbiguous,
		Reason:      "部分投递：人工触发续传",
		Segments:    pending.Delivered,
		Total:       pending.Total,
		SegmentRefs: pending.refs,
		ResumeToken: pending.token,
	}
	plan := retry.BuildResumePlan(outcome, s.staging)
	if !plan.Resumable {
		// 暂存缺失 / 过期 / 被淘汰 ⇒ **不可续传** ⇒ 一条都不发 ✓（fail closed ✓）。
		return ResumeResult{}, fmt.Errorf("不可续传：%s", plan.Reason)
	}
	// 续传用**新的投递标识**（原投递已经结束 ⇒ 两段账不混在一起 ✓）。
	run := &deliveryRun{
		id:     s.ledger.NewDeliveryID(pending.SessionID),
		target: pending.SessionID,
		total:  len(plan.Bodies),
	}
	var msgIDs []string
	sender := func(ctx context.Context, sessionID string, bodies []string) error {
		for i, body := range bodies {
			run.segment = i + 1
			// ⚠️ **ShowLog 保持 false** ✓：续传的正文来自暂存 ⇒ 不再往日志里
			// 打一遍正文预览（投递尝试本身已经进账本 ✓ —— 证据链不受影响 ✓）。
			res, err := s.sendSingle(ctx, body, SendOptions{StreamID: sessionID}, run)
			if err != nil {
				return err
			}
			if res.PlatformMessageID != "" {
				msgIDs = append(msgIDs, res.PlatformMessageID)
			}
		}
		return nil
	}
	if err := retry.Resume(ctx, pending.SessionID, plan, s.staging, sender); err != nil {
		// 续传失败 ⇒ 暂存**保留**（还能再点一次；TTL 到期自然清理）✓。
		return ResumeResult{}, err
	}
	log.Infof("人工续传完成: delivery=%s original=%s segments=%d",
		run.id, deliveryID, len(plan.Bodies))
	return ResumeResult{
		DeliveryID:      run.id,
		SessionID:       pending.SessionID,
		ResumedSegments: len(plan.Bodies),
		MessageIDs:      msgIDs,
	}, nil
}

// SendEmoji 发送表情包。
func (s *Service) SendEmoji(ctx context.Context, emojiBase64 string, opts SendOptions) (*SendResult, error) {
	if strings.TrimSpace(emojiBase64) == "" {
		outcome := skippedDeliveryOutcome("表情内容为空")
		return &SendResult{Outcome: outcome}, newDeliveryError(outcome, fmt.Errorf("表情内容为空"))
	}
	// 同时保留原始 base64 文本与解码后的二进制，保证 ToSeg 能还原出数据。
	emojiBin, _ := datamodel.DecodeBase64Safe(emojiBase64)
	emoji := &datamodel.EmojiComponent{
		ByteComponent: datamodel.ByteComponent{Content: emojiBase64, BinaryData: emojiBin},
	}
	components := []datamodel.Component{emoji}

	if opts.ReplyTo != "" {
		components = append([]datamodel.Component{
			&datamodel.ReplyComponent{TargetMessageID: opts.ReplyTo},
		}, components...)
	}

	if s.limiter != nil {
		if err := s.limiter.Wait(ctx); err != nil {
			outcome := deliveryFailureOutcome(classifyDeliveryFailure(err), 0, 1)
			return &SendResult{Sent: false, Components: components, Outcome: outcome}, err
		}
	}

	outbound := contracts.OutboundOptions{ReplyTo: opts.ReplyTo}
	// 表情是一次性投递 ⇒ 单段、单次尝试，但同样进账本。
	run := &deliveryRun{id: s.ledger.NewDeliveryID(opts.StreamID), target: opts.StreamID, segment: 1, total: 1}
	attempt := run.nextAttempt()
	platformMsgID, err := s.sender.Send(ctx, opts.StreamID, components, outbound)
	if err != nil {
		// 与 sendSingle 同一出口：投递错误上抛前统一脱敏 + 结构化。
		outcome := deliveryFailureOutcome(classifyDeliveryFailure(err), 0, 1)
		safeErr := RedactSensitive(err.Error())
		log.Warnf("发送表情失败: delivery=%s stream=%s kind=%s attempt=%d error=%s",
			run.id, opts.StreamID, outcome.Kind, attempt, safeErr)
		s.recordAttempt(run, attempt, "", outcome, safeErr)
		return &SendResult{Sent: false, Components: components, Outcome: outcome, DeliveryID: run.id},
			newDeliveryError(outcome, err)
	}
	s.recordAttempt(run, attempt, platformMsgID, contracts.DeliveryOutcome{Kind: contracts.DeliverySent}, "")
	return &SendResult{
		Sent:              true,
		PlatformMessageID: platformMsgID,
		Components:        components,
		Outcome:           sentDeliveryOutcome(1, 1),
		DeliveryID:        run.id,
	}, nil
}

// SendImage 发送图片。
func (s *Service) SendImage(ctx context.Context, imageBase64 string, opts SendOptions) (*SendResult, error) {
	if strings.TrimSpace(imageBase64) == "" {
		outcome := skippedDeliveryOutcome("图片内容为空")
		return &SendResult{Outcome: outcome}, newDeliveryError(outcome, fmt.Errorf("图片内容为空"))
	}
	// 同时保留原始 base64 文本与解码后的二进制，保证 ToSeg 能还原出数据。
	imgBin, _ := datamodel.DecodeBase64Safe(imageBase64)
	img := &datamodel.ImageComponent{
		ByteComponent: datamodel.ByteComponent{Content: imageBase64, BinaryData: imgBin},
	}
	components := []datamodel.Component{img}

	if opts.ReplyTo != "" {
		components = append([]datamodel.Component{
			&datamodel.ReplyComponent{TargetMessageID: opts.ReplyTo},
		}, components...)
	}

	if s.limiter != nil {
		if err := s.limiter.Wait(ctx); err != nil {
			outcome := deliveryFailureOutcome(classifyDeliveryFailure(err), 0, 1)
			return &SendResult{Sent: false, Components: components, Outcome: outcome}, err
		}
	}

	outbound := contracts.OutboundOptions{ReplyTo: opts.ReplyTo}
	// 图片是一次性投递 ⇒ 单段、单次尝试，但同样进账本。
	run := &deliveryRun{id: s.ledger.NewDeliveryID(opts.StreamID), target: opts.StreamID, segment: 1, total: 1}
	attempt := run.nextAttempt()
	platformMsgID, err := s.sender.Send(ctx, opts.StreamID, components, outbound)
	if err != nil {
		// 与 sendSingle 同一出口：投递错误上抛前统一脱敏 + 结构化。
		outcome := deliveryFailureOutcome(classifyDeliveryFailure(err), 0, 1)
		safeErr := RedactSensitive(err.Error())
		log.Warnf("发送图片失败: delivery=%s stream=%s kind=%s attempt=%d error=%s",
			run.id, opts.StreamID, outcome.Kind, attempt, safeErr)
		s.recordAttempt(run, attempt, "", outcome, safeErr)
		return &SendResult{Sent: false, Components: components, Outcome: outcome, DeliveryID: run.id},
			newDeliveryError(outcome, err)
	}
	s.recordAttempt(run, attempt, platformMsgID, contracts.DeliveryOutcome{Kind: contracts.DeliverySent}, "")
	return &SendResult{
		Sent:              true,
		PlatformMessageID: platformMsgID,
		Components:        components,
		Outcome:           sentDeliveryOutcome(1, 1),
		DeliveryID:        run.id,
	}, nil
}

// truncatePreview 截断日志预览。
func truncatePreview(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

// SuppressUnused 抑制 gorm 未使用警告。
var _ = gorm.ErrRecordNotFound

// DetectMessageFlags 根据消息组件推断出站标记，对应 Python 版 _detect_outbound_message_flags。
func DetectMessageFlags(components []datamodel.Component) (isEmoji, isPicture, isCommand bool) {
	if len(components) != 1 {
		return false, false, false
	}
	c := components[0]
	if _, ok := c.(*datamodel.EmojiComponent); ok {
		isEmoji = true
	}
	if _, ok := c.(*datamodel.ImageComponent); ok {
		isPicture = true
	}
	return
}

// BuildProcessedPlainText 为出站消息构造纯文本摘要，对应 Python 版 _build_processed_plain_text。
func BuildProcessedPlainText(components []datamodel.Component) string {
	var parts []string
	for _, comp := range components {
		switch v := comp.(type) {
		case *datamodel.TextComponent:
			parts = append(parts, v.Text)
		case *datamodel.ImageComponent:
			if v.Content != "" {
				parts = append(parts, v.Content)
			} else {
				parts = append(parts, "[图片]")
			}
		case *datamodel.EmojiComponent:
			if v.Content != "" {
				parts = append(parts, v.Content)
			} else {
				parts = append(parts, "[表情]")
			}
		case *datamodel.VoiceComponent:
			if v.Content != "" {
				parts = append(parts, "[语音] "+v.Content)
			} else {
				parts = append(parts, "[语音]")
			}
		case *datamodel.FileComponent:
			parts = append(parts, comp.ToPlainText())
		case *datamodel.AtComponent:
			name := v.TargetUserID
			if v.TargetUserCardname != nil && *v.TargetUserCardname != "" {
				name = *v.TargetUserCardname
			} else if v.TargetUserNickname != nil && *v.TargetUserNickname != "" {
				name = *v.TargetUserNickname
			}
			parts = append(parts, "@"+name)
		case *datamodel.ReplyComponent:
			if v.TargetMessageContent != nil && *v.TargetMessageContent != "" {
				parts = append(parts, *v.TargetMessageContent)
			} else {
				parts = append(parts, "[回复消息]")
			}
		}
	}
	return strings.Join(parts, " ")
}

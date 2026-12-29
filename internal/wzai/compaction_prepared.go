package wzai

// 本文件实现后台预压缩（prepared compaction），对应 Hermes 的
// agent/prepared_compaction.py。
//
// 为什么需要：当对话接近压缩阈值时，直接在主链路上发起 LLM 模型调用做摘要
// 会让用户端感受到明显的卡顿（几十秒的 aux LLM 延迟）。
// Hermes 的解法是“后台预压缩”：
//   - 当 prompt 大小进入阈值前的一段带宽（例如距离触发还有 12%）时，
//     后台自动启动一个 goroutine，在历史快照上提前运行摘要模型；
//   - 当真正达到阈值需要压缩时，直接采用后台已经算好的摘要（零延迟！），
//     省去了现场等 LLM 的时间。
//
// 零值不可用，请用 NewPreparedCompactor；设计上 fail open：
// 预压缩失败、错过边界或未就绪时，直接回退到内联的即时压缩。

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/llm"
	wzaiCtx "github.com/maibot/maibot/internal/wzai/context"
)

const (
	// PrepareBandRatio 是触发预压缩的带宽比例（距离触发点还有 12% 时启动后台）。
	PrepareBandRatio = 0.12
	// PrecompactionTimeout 是后台预压缩的硬超时。
	PrecompactionTimeout = 60 * time.Second
)

// PreparedSummary 是后台预先算好的摘要成果。
type PreparedSummary struct {
	// Summary 是生成的结构化摘要文本。
	Summary string
	// Window 是当时规划的压缩窗口。
	Window CompactionWindow
	// State 是对应的对话状态。
	State wzaiCtx.ConversationState
	// HistoryHash 是输入历史的指纹（用于校验后续有没有被偷偷改动）。
	HistoryHash string
	// CompletedAt 是完成时间。
	CompletedAt time.Time
}

// PreparedCompactor 管理后台预压缩任务。
type PreparedCompactor struct {
	mu      sync.Mutex
	running bool
	ready   bool
	summary *PreparedSummary
	cancel  context.CancelFunc
	// lastFailureAt 是**上次失败**的时间（失败冷却闸门）。
	//
	// 只有失败才需要冷却：成功算出的摘要可能被指纹校验判为过期而丢弃，
	// 这时应当能立刻重新预备，而不是干等一分钟。
	lastFailureAt time.Time
	// log 是后台 goroutine 用的日志器（panic 必须可诊断，不能静默吞掉）。
	log *logger.Logger
}

// NewPreparedCompactor 创建预压缩管理器。
func NewPreparedCompactor() *PreparedCompactor {
	return &PreparedCompactor{log: logger.Get("wzai.compaction")}
}

// ShouldPrepare 判断当前 token 占用是否进入了预压缩带宽。
//
// 比如 threshold = 50000，band = 0.12（6000），
// 那么当 currentTokens >= 44000 且尚未在后台运行/就绪时，启动预压缩。
func ShouldPrepare(currentTokens, thresholdTokens int) bool {
	if thresholdTokens <= 0 || currentTokens <= 0 {
		return false
	}
	band := int(float64(thresholdTokens) * PrepareBandRatio)
	if band < 2000 {
		band = 2000
	}
	start := thresholdTokens - band
	return currentTokens >= start && currentTokens < thresholdTokens
}

// MaybeStartTryPrepare 在后台启动预压缩（幂等、非阻塞）。
//
// 如果后台已经在跑或者已经有就绪摘要，直接返回。
func (c *PreparedCompactor) MaybeStartTryPrepare(
	ctx context.Context,
	manager *llm.Manager,
	history []wzaiCtx.Message,
	currentTokens, thresholdTokens int,
	summaryMaxChars int,
) {
	if manager == nil || !ShouldPrepare(currentTokens, thresholdTokens) {
		return
	}

	c.mu.Lock()
	if c.running || c.ready {
		c.mu.Unlock()
		return
	}
	// 失败冷却：1 分钟内不重复尝试。
	//
	// 只对**失败**生效：成功算出的摘要可能被指纹校验判为过期而丢弃，
	// 这时应当能立刻重新预备，而不是干等一分钟。
	if !c.lastFailureAt.IsZero() && time.Since(c.lastFailureAt) < 1*time.Minute {
		c.mu.Unlock()
		return
	}
	c.running = true
	runCtx, cancel := context.WithTimeout(context.Background(), PrecompactionTimeout)
	// Preserve caller context values (notably the group-scoped model override)
	// across the detached background timeout context.
	if ctx != nil {
		if ov, ok := llm.ModelOverrideFrom(ctx); ok {
			runCtx = llm.WithModelOverride(runCtx, *ov)
		}
	}
	c.cancel = cancel
	c.mu.Unlock()

	// 快照历史（避免并发修改）。
	snapshot := make([]wzaiCtx.Message, len(history))
	copy(snapshot, history)

	go func() {
		// markFailure 记录一次失败（用于失败冷却闸门）。
		markFailure := func() {
			c.mu.Lock()
			c.lastFailureAt = time.Now()
			c.mu.Unlock()
		}
		defer func() {
			c.mu.Lock()
			c.running = false
			c.cancel = nil
			c.mu.Unlock()
			if r := recover(); r != nil {
				// 保护后台 goroutine：panic 不能逃逸，但必须留下日志，
				// 否则排障时完全看不到线索（静默吞掉等于埋雷）。
				c.logger().Warnf("后台预压缩异常（已忽略，不影响主链路）: %v", r)
				markFailure()
			}
		}()

		window := PlanCompactionWindow(snapshot, DefaultProtectFirstN, DefaultProtectLastN)
		if window.CompressEnd <= window.CompressStart {
			return
		}
		middle := snapshot[window.CompressStart:window.CompressEnd]
		input := BuildCompactionInput(middle)
		if strings.TrimSpace(input) == "" {
			return
		}

		callCtx, callCancel := context.WithTimeout(runCtx, PrecompactionTimeout)
		defer callCancel()

		req := &llm.ChatRequest{
			Messages: []llm.ContentMessage{
				llm.SystemText(BuildCompactionPrompt()),
				llm.UserText(input),
			},
			Temperature: floatPtr(0),
		}
		resp, _, err := manager.CompleteWithQuality(callCtx, compactionTaskSlot(manager), req)
		if err != nil {
			c.logger().Debugf("后台预压缩失败（回退到现场压缩）: %v", err)
			markFailure()
			return
		}

		summary, state, err := ValidateAndCleanSummary(resp.Content, summaryMaxChars)
		if err != nil || strings.TrimSpace(summary) == "" {
			c.logger().Debugf("后台预压缩摘要校验失败（回退到现场压缩）: %v", err)
			markFailure()
			return
		}

		c.mu.Lock()
		c.ready = true
		c.summary = &PreparedSummary{
			Summary:     summary,
			Window:      window,
			State:       state,
			HistoryHash: hashHistory(snapshot, window),
			CompletedAt: time.Now(),
		}
		c.mu.Unlock()
	}()
}

// TakeReady 如果后台已经准备好并且历史窗口未变，消费并返回预备摘要；
// 否则返回 nil（回退到内联即时压缩）。
func (c *PreparedCompactor) TakeReady(history []wzaiCtx.Message) *PreparedSummary {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.ready || c.summary == nil {
		return nil
	}
	sum := c.summary
	// 消费后立即清空（一次性使用）。
	c.ready = false
	c.summary = nil
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}

	// 校验窗口及边界内的消息结构是否发生过变化。
	if sum.HistoryHash != hashHistory(history, sum.Window) {
		return nil
	}
	return sum
}

// Reset 清理预编译状态（会话重置或切换时调用）。
func (c *PreparedCompactor) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
	c.running = false
	c.ready = false
	c.summary = nil
	c.cancel = nil
	c.lastFailureAt = time.Time{}
}

// logger 返回后台 goroutine 用的日志器（零值结构体也能安全使用）。
func (c *PreparedCompactor) logger() *logger.Logger {
	if c == nil || c.log == nil {
		return logger.Get("wzai.compaction")
	}
	return c.log
}

// hashHistory 计算窗口内消息的轻量特征指纹（用于校验是否被改动过）。
func hashHistory(history []wzaiCtx.Message, window CompactionWindow) string {
	if window.CompressStart < 0 || window.CompressEnd > len(history) || window.CompressEnd <= window.CompressStart {
		return ""
	}
	var b strings.Builder
	for i := window.CompressStart; i < window.CompressEnd; i++ {
		b.WriteString(string(history[i].Role()))
		b.WriteString(":")
		b.WriteString(history[i].ProcessedPlainText())
		b.WriteString(";")
	}
	return b.String()
}

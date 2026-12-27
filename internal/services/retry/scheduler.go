// Package retry 实现投递失败的**自动重试调度**。
//
// 为什么需要它：投递失败之后，「能不能再发一次」取决于**消息到底送没送到**
// （见 internal/contracts 的 DeliveryOutcome.CanResend）。光有"能不能重发"
// 这个信息还不够 —— 还得有人**真的去重试**，而且要有退避、配额与关停语义，
// 否则一次限流就会让消息永久丢失。
//
// 口径对齐 Hermes：
//   - reference/hermes-agent-main/gateway/stream_consumer_fallback.py:232-244
//     （`_send_with_flood_retry`：有界重试 + 退避）；
//   - reference/hermes-agent-main/tools/bot_mode_dm.py:609-613
//     （"Live admission outcome unknown: … Do not resend." —— 不确定就不重发）。
//
// 三条硬规则：
//
//  1. **只重试"确定没发出去"的失败** —— 判定直接复用
//     contracts.DeliveryOutcome.CanResend()
//     （failed_definite && Retryable && Segments == 0）。
//     failed_ambiguous 一律不重试（可能已送达 ⇒ 重发 = 用户收到两条）。
//  2. **退避必须带抖动** —— 否则一批消息会同时重试 ⇒ 打爆平台。
//  3. **关停有界** —— 排队中的任务要么跑完、要么**明确放弃**
//     （各得到一条观测与一个确定的结果），不挂住、也不静默丢弃。
package retry

import (
	"context"
	"errors"
	"hash/fnv"
	"strconv"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/contracts"
)

// 调度器的错误。
var (
	// ErrClosed 表示调度器已关停，不再接受新任务。
	ErrClosed = errors.New("重试调度器已关停")
	// ErrTooManyPending 表示同时进行的重试任务已达上限（不静默丢弃：直接报错）。
	ErrTooManyPending = errors.New("待重试任务已达上限")
)

// Action 是一次观测的动作类别。
type Action string

const (
	// ActionSucceeded 表示重试后投递成功。
	ActionSucceeded Action = "succeeded"
	// ActionFailed 表示投递失败且不会再重试（原因不是配额/关停）。
	ActionFailed Action = "failed"
	// ActionAbandoned 表示**放弃**：达到重试上限，或调度器被关停。
	ActionAbandoned Action = "abandoned"
	// ActionRetry 表示将要重试（带下一次的计划等待）。
	ActionRetry Action = "retry"
	// ActionSkipped 表示**没有尝试重试**（这次失败不具备重试条件）。
	//
	// 它回答的是「为什么这条没重试」—— 没有这条观测，这个问题永远查不出来。
	ActionSkipped Action = "skipped"
)

// Observation 是一条重试观测记录。
//
// 每条任务至少有一条**终局**观测（succeeded / failed / abandoned / skipped），
// 外加每次「将要重试」的决策观测。
type Observation struct {
	// Action 是这一条观测的动作类别。
	Action Action
	// Attempt 是这次尝试的序号（1 = 首次投递，2 = 第一次重试……）。
	Attempt int
	// Kind 是**本次**结果的类别。
	Kind contracts.DeliveryKind
	// Reason 是**本次**结果的原因（不含凭据）。
	Reason string
	// Original 是**首次**投递的结果 —— 回答"为什么这条没重试"要看它。
	Original contracts.DeliveryOutcome
	// Retryable / Segments / Total 是本次结果的判定要素。
	Retryable bool
	Segments  int
	Total     int
	// Delay 是下一次重试前的**计划等待**（ActionRetry 时有效）。
	Delay time.Duration
	// Err 是本次的错误（可能已脱敏，由调用方保证）。
	Err error
}

// Task 是一次可重试的投递。
type Task struct {
	// Key 标识这条任务（观测记录与抖动种子的来源）。
	Key string
	// Initial 是**首次投递**的结果（已经发生）。
	//
	// 它决定要不要重试：只有 CanResend() 为 true 才会重试。
	Initial contracts.DeliveryOutcome
	// Attempt 执行一次**重试**投递。
	//
	// 返回这次投递的结构化结果与错误（错误文本应已脱敏）。
	Attempt func(ctx context.Context) (contracts.DeliveryOutcome, error)
}

// Result 是这条任务的最终结果。
type Result struct {
	// Key 是任务标识。
	Key string
	// Initial 是首次投递的结果。
	Initial contracts.DeliveryOutcome
	// Outcome 是最后一次尝试的结果（没尝试过重试时等于 Initial）。
	Outcome contracts.DeliveryOutcome
	// Retries 是实际重试了几次。
	Retries int
	// Abandoned 表示被放弃（达到重试上限，或调度器被关停）。
	Abandoned bool
	// Err 是最后一次的错误。
	Err error
	// Delays 是每次重试前的计划等待。
	Delays []time.Duration
	// Observations 是这条任务的全部观测记录。
	Observations []Observation
}

// Config 配置重试调度器。
type Config struct {
	// MaxRetries 是单条任务最多重试几次（**不含**首次投递）。<=0 表示不重试。
	MaxRetries int
	// BaseDelay 是第一次重试前的基础等待。
	BaseDelay time.Duration
	// MaxDelay 是单次等待的上限（指数退避封顶）。<=0 表示不封顶。
	MaxDelay time.Duration
	// MaxQPS 是全局每秒最多启动多少次重试（<=0 表示不限）。
	MaxQPS int
	// MaxConcurrent 是同时进行的重试任务数上限（<=0 用默认值）。
	MaxConcurrent int
	// Observe 是观测回调（成功/失败/放弃/跳过各一条）。可为 nil。
	Observe func(Observation)
	// Now 是时钟（测试可注入）。
	Now func() time.Time
	// Wait 是等待函数（测试可注入）。可为 nil（用默认实现）。
	Wait func(ctx context.Context, d time.Duration) error
}

// Scheduler 是重试调度器。
//
// 零值不可用，请用 New 创建。
type Scheduler struct {
	cfg    Config
	now    func() time.Time
	wait   func(ctx context.Context, d time.Duration) error
	ctx    context.Context
	cancel context.CancelFunc

	// sem 限制同时进行的重试任务数（有界 ⇒ 不会无限堆积 goroutine）。
	sem chan struct{}

	mu sync.Mutex
	// closed 表示调度器已关停，不再接受新任务。
	closed bool
	// nextStart 是下一次重试最早可以开始的时刻（全局 QPS 闸门）。
	nextStart time.Time

	wg sync.WaitGroup
}

// New 创建重试调度器。
func New(cfg Config) *Scheduler {
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.BaseDelay <= 0 {
		cfg.BaseDelay = 100 * time.Millisecond
	}
	if cfg.MaxDelay <= 0 {
		cfg.MaxDelay = 30 * time.Second
	}
	concurrency := cfg.MaxConcurrent
	if concurrency <= 0 {
		concurrency = 16
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Scheduler{
		cfg:    cfg,
		ctx:    ctx,
		cancel: cancel,
		sem:    make(chan struct{}, concurrency),
	}
	if cfg.Now != nil {
		s.now = cfg.Now
	} else {
		s.now = time.Now
	}
	if cfg.Wait != nil {
		s.wait = cfg.Wait
	} else {
		s.wait = s.defaultWait
	}
	return s
}

// Submit 提交一次重试任务。
//
// 返回的 channel 会**恰好**收到一个 Result（任务有终局时）：成功、失败、
// 放弃都会给 —— 不会静默丢弃。调度器已关停或并发已满时直接返回错误。
func (s *Scheduler) Submit(task Task) (<-chan *Result, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}

	// 并发上限：不静默丢弃 —— 满了就报错，让调用方自己决定怎么办。
	select {
	case s.sem <- struct{}{}:
	default:
		return nil, ErrTooManyPending
	}

	ch := make(chan *Result, 1)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { <-s.sem }()
		res := s.run(task)
		ch <- res
		close(ch)
	}()
	return ch, nil
}

// Shutdown 关停调度器。
//
// 关停后：不再接受新任务；正在退避等待中的任务**明确放弃**
// （各得到一条 abandoned 观测与一个确定的结果），既不挂住、也不静默丢弃。
//
// 返回时会等所有任务收尾（有界：尊重 ctx 的截止时间）。
func (s *Scheduler) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	// 取消 ⇒ 所有等待（退避、QPS 闸门）立刻醒来并转入"放弃"。
	s.cancel()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// run 执行一条任务的完整重试生命周期。
func (s *Scheduler) run(task Task) *Result {
	res := &Result{Key: task.Key, Initial: task.Initial, Outcome: task.Initial}

	// ① 首次结果不具备重试条件 ⇒ 不重试（明确记一条观测，
	//    回答"为什么这条没重试"）。
	if !task.Initial.CanResend() {
		s.record(res, Observation{
			Action:    ActionSkipped,
			Attempt:   1,
			Kind:      task.Initial.Kind,
			Reason:    task.Initial.Reason,
			Original:  task.Initial,
			Retryable: task.Initial.Retryable,
			Segments:  task.Initial.Segments,
			Total:     task.Initial.Total,
		})
		return res
	}

	attempt := 1
	for res.Retries < s.cfg.MaxRetries {
		// ② 关停 ⇒ 明确放弃（不挂住）。
		if s.ctx.Err() != nil {
			s.abandon(res, attempt, task.Initial, nil)
			return res
		}

		// ③ 退避 + 抖动。
		delay := s.backoff(task.Key, res.Retries+1)
		res.Delays = append(res.Delays, delay)
		s.record(res, Observation{
			Action:    ActionRetry,
			Attempt:   attempt,
			Kind:      task.Initial.Kind,
			Reason:    task.Initial.Reason,
			Original:  task.Initial,
			Retryable: task.Initial.Retryable,
			Segments:  task.Initial.Segments,
			Total:     task.Initial.Total,
			Delay:     delay,
		})

		// ④ 等待退避（关停/取消 ⇒ 立刻醒来）。
		if err := s.wait(s.ctx, delay); err != nil {
			s.abandon(res, attempt, task.Initial, err)
			return res
		}
		// ⑤ 全局 QPS 闸门。
		if err := s.acquireQPS(s.ctx); err != nil {
			s.abandon(res, attempt, task.Initial, err)
			return res
		}

		// ⑥ 执行一次重试。
		attempt++
		outcome, err := task.Attempt(s.ctx)
		res.Retries++
		res.Outcome = outcome
		res.Err = err

		switch {
		case outcome.Kind == contracts.DeliverySent:
			s.record(res, Observation{
				Action:    ActionSucceeded,
				Attempt:   attempt,
				Kind:      outcome.Kind,
				Reason:    outcome.Reason,
				Original:  task.Initial,
				Retryable: outcome.Retryable,
				Segments:  outcome.Segments,
				Total:     outcome.Total,
			})
			return res
		case !outcome.CanResend():
			// 这次失败不再重试（ambiguous / 永久错误 / 部分投递）⇒ 终局失败。
			s.record(res, Observation{
				Action:    ActionFailed,
				Attempt:   attempt,
				Kind:      outcome.Kind,
				Reason:    outcome.Reason,
				Original:  task.Initial,
				Retryable: outcome.Retryable,
				Segments:  outcome.Segments,
				Total:     outcome.Total,
				Err:       err,
			})
			return res
		}
	}

	// ⑦ 达到重试上限 ⇒ 放弃。
	s.abandon(res, attempt, res.Outcome, res.Err)
	return res
}

// abandon 记一条"放弃"观测并标记结果。
func (s *Scheduler) abandon(res *Result, attempt int, outcome contracts.DeliveryOutcome, err error) {
	s.record(res, Observation{
		Action:    ActionAbandoned,
		Attempt:   attempt,
		Kind:      outcome.Kind,
		Reason:    outcome.Reason,
		Original:  res.Initial,
		Retryable: outcome.Retryable,
		Segments:  outcome.Segments,
		Total:     outcome.Total,
		Err:       err,
	})
	res.Abandoned = true
}

// record 记一条观测：既留在任务结果里，也交给全局回调（观测出口）。
func (s *Scheduler) record(res *Result, obs Observation) {
	res.Observations = append(res.Observations, obs)
	if s.cfg.Observe != nil {
		s.cfg.Observe(obs)
	}
}

// backoff 返回第 n 次重试前的计划等待（指数退避 + 等抖动）。
//
//	基础等待 = min(BaseDelay × 2^(n-1), MaxDelay)
//	实际等待 = 基础/2 + 抖动比例 × 基础/2      （等抖动：落在 [基础/2, 基础]）
//
// 抖动比例由 (任务 Key, 重试序号) 的散列决定 —— **确定性的错开**：
// 同一批任务不会同时重试（否则会打爆平台），
// 而同一失败模式的重试时刻可复现（便于排查）。
//
// ⚠️ 等抖动保证等待**单调不减**：第 n 次的区间 [B/2, B] 与第 n+1 次的
// [B, 2B] 首尾相接 ⇒ 后一次不会比前一次更早。
func (s *Scheduler) backoff(key string, n int) time.Duration {
	base := s.cfg.BaseDelay
	for i := 1; i < n; i++ {
		base *= 2
		if s.cfg.MaxDelay > 0 && base >= s.cfg.MaxDelay {
			base = s.cfg.MaxDelay
			break
		}
	}
	if s.cfg.MaxDelay > 0 && base > s.cfg.MaxDelay {
		base = s.cfg.MaxDelay
	}
	half := base / 2
	return half + time.Duration(jitterFraction(key, n)*float64(half))
}

// acquireQPS 保证全局重试启动速率不超过 MaxQPS。
//
// 做法是**预约式**：每个重试先占住一个时间片（1/MaxQPS），
// 于是并发重试也会被拉开，不会同时打到平台。
func (s *Scheduler) acquireQPS(ctx context.Context) error {
	if s.cfg.MaxQPS <= 0 {
		return nil
	}
	interval := time.Second / time.Duration(s.cfg.MaxQPS)
	s.mu.Lock()
	now := s.now()
	start := now
	if s.nextStart.After(start) {
		start = s.nextStart
	}
	s.nextStart = start.Add(interval)
	s.mu.Unlock()
	if wait := start.Sub(now); wait > 0 {
		return s.wait(ctx, wait)
	}
	return nil
}

// defaultWait 是默认的等待实现：到点返回，关停/取消立刻返回。
func (s *Scheduler) defaultWait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// jitterFraction 返回 (key, n) 对应的确定性抖动比例 ∈ [0,1)。
func jitterFraction(key string, n int) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.Itoa(n)))
	const scale = 1e9
	return float64(h.Sum64()%uint64(scale)) / scale
}

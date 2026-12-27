package memoryflow

// 记忆流程自动化（去抖写回管线）的单元测试（memoryflow.go）。
//
// 覆盖：人物事实写回、聊天摘要触发的阈值与**唯一 externalID**、
// 以及并发入队的安全性。

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeKernel 是记录调用参数的 MemoryKernel 桩。
type fakeKernel struct {
	mu          sync.Mutex
	texts       []string
	summaries   []string
	summaryMeta []map[string]any
	extIDs      []string
}

func (f *fakeKernel) IngestSummary(ctx context.Context, externalID, chatID string, metadata map[string]any) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summaries = append(f.summaries, chatID)
	f.summaryMeta = append(f.summaryMeta, metadata)
	f.extIDs = append(f.extIDs, externalID)
	return true, nil
}

func (f *fakeKernel) IngestText(ctx context.Context, externalID, sourceType, text, chatID string, metadata map[string]any) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, text)
	f.extIDs = append(f.extIDs, externalID)
	return true, nil
}

func (f *fakeKernel) snapshot() ([]string, []string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.texts...), append([]string(nil), f.summaries...), append([]string(nil), f.extIDs...)
}

// waitFor 等待条件成立（最多 timeout）。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}

// fakeSummaryGenerator 是确定性的摘要生成器；failedCount 控制前几次调用报错。
type fakeSummaryGenerator struct {
	mu          sync.Mutex
	body        string
	err         error
	calls       []fakeSummaryCall
	failedCount int
}

type fakeSummaryCall struct {
	sessionID    string
	messageLimit int
	endTime      time.Time
}

func (f *fakeSummaryGenerator) GenerateSummary(_ context.Context, sessionID string, messageLimit int, endTime time.Time) (string, error) {
	f.mu.Lock()
	call := fakeSummaryCall{sessionID: sessionID, messageLimit: messageLimit, endTime: endTime}
	f.calls = append(f.calls, call)
	shouldFail := f.failedCount > 0
	if shouldFail {
		f.failedCount--
	}
	body := f.body
	err := f.err
	f.mu.Unlock()
	if shouldFail {
		return "", fmt.Errorf("模拟摘要模型失败")
	}
	return body, err
}

func (f *fakeSummaryGenerator) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeSummaryGenerator) lastCall() fakeSummaryCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return fakeSummaryCall{}
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeKernel) summaryMetadata() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.summaryMeta...)
}

// newChatSummaryWritebackForTest 建立带成功生成器的服务。
func newChatSummaryWritebackForTest(kernel MemoryKernel, queueSize, threshold int) *ChatSummaryWritebackService {
	svc := NewChatSummaryWriteback(kernel, queueSize, threshold)
	svc.SetSummaryGenerator(&fakeSummaryGenerator{body: "生成的摘要正文"})
	return svc
}

// summaryStateCount 读取某个会话的待摘要计数（测试断言失败窗口是否保留）。
func (s *ChatSummaryWritebackService) summaryStateCount(sessionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.states[sessionID]
	if !ok {
		return 0
	}
	return state.lastTriggerMessageCount
}

// TestPersonFactWritebackIngests 验证人物事实会被写回。
func TestPersonFactWritebackIngests(t *testing.T) {
	kernel := &fakeKernel{}
	svc := NewPersonFactWriteback(kernel, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	svc.Enqueue("小明", "小明喜欢猫", "sess-1", "u-1")
	require.True(t, waitFor(t, time.Second, func() bool {
		texts, _, _ := kernel.snapshot()
		return len(texts) == 1
	}), "事实应被写回")
	texts, _, _ := kernel.snapshot()
	assert.Equal(t, "小明喜欢猫", texts[0])
}

// TestPersonFactWritebackSkipsIncomplete 验证缺少 fact 或 sessionID 时不写回。
func TestPersonFactWritebackSkipsIncomplete(t *testing.T) {
	kernel := &fakeKernel{}
	svc := NewPersonFactWriteback(kernel, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	svc.Enqueue("小明", "", "sess-1", "u-1")
	svc.Enqueue("小明", "有内容但没有会话", "", "u-1")
	time.Sleep(50 * time.Millisecond)
	texts, _, _ := kernel.snapshot()
	assert.Empty(t, texts, "不完整的任务不应写回")
}

// TestChatSummaryTriggersAtThreshold 验证达到阈值才触发，且计数会归零。
func TestChatSummaryTriggersAtThreshold(t *testing.T) {
	kernel := &fakeKernel{}
	svc := newChatSummaryWritebackForTest(kernel, 16, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	for i := 0; i < 2; i++ {
		svc.Enqueue("sess-1", "u-1", "g-1", time.Now())
	}
	time.Sleep(50 * time.Millisecond)
	_, summaries, _ := kernel.snapshot()
	assert.Empty(t, summaries, "未达阈值不应触发")

	svc.Enqueue("sess-1", "u-1", "g-1", time.Now())
	require.True(t, waitFor(t, time.Second, func() bool {
		_, summaries, _ := kernel.snapshot()
		return len(summaries) == 1
	}), "达到阈值应触发一次")
}

// TestChatSummaryExternalIDUniquePerTrigger 验证每次触发的 externalID 唯一。
//
// 计数器会周期性回到同一个值，如果 externalID 只用消息数构造，
// 每轮的 externalID 会完全相同 —— 一旦真的按 externalID 去重，
// 第二轮起的摘要就会被当成重复而丢弃。
func TestChatSummaryExternalIDUniquePerTrigger(t *testing.T) {
	kernel := &fakeKernel{}
	svc := newChatSummaryWritebackForTest(kernel, 16, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	for round := 0; round < 3; round++ {
		for i := 0; i < 2; i++ {
			svc.Enqueue("sess-1", "u-1", "g-1", time.Now())
		}
		require.True(t, waitFor(t, time.Second, func() bool {
			_, summaries, _ := kernel.snapshot()
			return len(summaries) == round+1
		}), "第 %d 轮应触发一次", round+1)
	}

	_, _, extIDs := kernel.snapshot()
	require.Len(t, extIDs, 3)
	seen := map[string]bool{}
	for _, id := range extIDs {
		assert.False(t, seen[id], "externalID 必须唯一，实际重复: %s", id)
		seen[id] = true
	}
}

// TestChatSummaryCountersArePerSession 验证不同会话的计数互不影响。
func TestChatSummaryCountersArePerSession(t *testing.T) {
	kernel := &fakeKernel{}
	svc := newChatSummaryWritebackForTest(kernel, 16, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	svc.Enqueue("sess-a", "u-1", "g-1", time.Now())
	svc.Enqueue("sess-b", "u-1", "g-1", time.Now())
	time.Sleep(50 * time.Millisecond)
	_, summaries, _ := kernel.snapshot()
	assert.Empty(t, summaries, "两个会话各一条消息都没到阈值")

	svc.Enqueue("sess-a", "u-1", "g-1", time.Now())
	require.True(t, waitFor(t, time.Second, func() bool {
		_, summaries, _ := kernel.snapshot()
		return len(summaries) == 1
	}), "sess-a 应触发")
	_, summaries, _ = kernel.snapshot()
	assert.Equal(t, "sess-a", summaries[0])
}

// TestEnqueueConcurrent 验证并发入队不会丢任务、也不会 panic。
func TestEnqueueConcurrent(t *testing.T) {
	kernel := &fakeKernel{}
	svc := NewPersonFactWriteback(kernel, 256)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			svc.Enqueue("小明", "事实", "sess-1", "u-1")
		}(i)
	}
	wg.Wait()

	require.True(t, waitFor(t, 2*time.Second, func() bool {
		texts, _, _ := kernel.snapshot()
		return len(texts) == n
	}), "并发入队的任务都应被处理")
}

// TestEnqueueDoesNotBlockWhenQueueFull 验证队列满时不阻塞调用方。
func TestEnqueueDoesNotBlockWhenQueueFull(t *testing.T) {
	svc := NewPersonFactWriteback(&fakeKernel{}, 1)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			svc.Enqueue("小明", "事实", "sess-1", "u-1")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("队列满时入队不应阻塞调用方")
	}
}

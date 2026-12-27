package replyer

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
)

// fakeDedupStore 模拟持久化层：记住占位、记录 Release，并可注入错误。
type fakeDedupStore struct {
	mu            sync.Mutex
	reserved      map[string]bool
	reserveErr    error
	releaseErr    error
	released      []string
	forgetSession []string
	resetCount    int
}

func newFakeDedupStore() *fakeDedupStore {
	return &fakeDedupStore{reserved: make(map[string]bool)}
}

func (s *fakeDedupStore) Reserve(_ context.Context, sessionID, key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reserveErr != nil {
		return false, s.reserveErr
	}
	if s.reserved[key] {
		return false, nil
	}
	s.reserved[key] = true
	return true, nil
}

func (s *fakeDedupStore) Release(_ context.Context, sessionID, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releaseErr != nil {
		return s.releaseErr
	}
	delete(s.reserved, key)
	s.released = append(s.released, key)
	return nil
}

func (s *fakeDedupStore) ForgetSession(_ context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetSession = append(s.forgetSession, sessionID)
	for key := range s.reserved {
		if len(key) > len(sessionID)+1 && key[:len(sessionID)] == sessionID && key[len(sessionID)] == 0 {
			delete(s.reserved, key)
		}
	}
	return nil
}

func (s *fakeDedupStore) Reset(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved = make(map[string]bool)
	s.resetCount++
	return nil
}

func (s *fakeDedupStore) hasKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reserved[key]
}

func (s *fakeDedupStore) releaseCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.released)
}

// TestPersistentDedupBlocksRestartedDispatcher 验证跨进程/跨重启：第二个
// dispatcher 看不到第一个的内存 map，仍被同一持久层挡住。
func TestPersistentDedupBlocksRestartedDispatcher(t *testing.T) {
	ctx := context.Background()
	store := newFakeDedupStore()
	first := NewReplyDispatcherWithStore(&countingSender{}, store)
	secondSender := &countingSender{}
	second := NewReplyDispatcherWithStore(secondSender, store)

	outcome, err := first.Dispatch(ctx, "s1", "m1", "第一次", "")
	require.NoError(t, err)
	require.Equal(t, contracts.DeliverySent, outcome.Kind)
	require.Equal(t, 1, first.sender.(*countingSender).count())

	outcome, err = second.Dispatch(ctx, "s1", "m1", "重启后的重放", "")
	require.NoError(t, err)
	assert.Equal(t, contracts.DeliverySkipped, outcome.Kind)
	assert.Equal(t, 0, secondSender.count(), "重启后同一键不得重复发送")
}

// TestDefiniteFailureReleasesPersistentKey 验证确定未送达可以恢复可重发。
func TestDefiniteFailureReleasesPersistentKey(t *testing.T) {
	ctx := context.Background()
	store := newFakeDedupStore()
	sender := &countingSender{failFrom: 1, err: &contracts.DeliveryError{
		Outcome: contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonRateLimited,
			Retryable: true,
		},
		Err: errors.New("429 too many requests"),
	}}
	dispatcher := NewReplyDispatcherWithStore(sender, store)

	outcome, err := dispatcher.Dispatch(ctx, "s1", "m1", "回复", "")
	require.Error(t, err)
	require.Equal(t, contracts.DeliveryFailedDefinite, outcome.Kind)
	assert.Equal(t, 1, store.releaseCount(), "definite 失败必须释放持久占位")

	sender.mu.Lock()
	sender.failFrom = 0
	sender.err = nil
	sender.mu.Unlock()

	outcome, err = dispatcher.Dispatch(ctx, "s1", "m1", "重试", "")
	require.NoError(t, err)
	require.Equal(t, contracts.DeliverySent, outcome.Kind)
	assert.Equal(t, 2, sender.count(), "definite 失败释放后应允许重发")
	assert.True(t, store.hasKey(dispatchKey("s1", "m1", "")), "成功重发后占位应保留")
}

// TestAmbiguousFailureKeepsPersistentKey 验证可能已送达时不得重放。
func TestAmbiguousFailureKeepsPersistentKey(t *testing.T) {
	ctx := context.Background()
	store := newFakeDedupStore()
	sender := &countingSender{failFrom: 1, err: &contracts.DeliveryError{
		Outcome: contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedAmbiguous,
			Reason:    contracts.DeliveryReasonTimeout,
			Retryable: true,
		},
		Err: errors.New("i/o timeout"),
	}}
	dispatcher := NewReplyDispatcherWithStore(sender, store)

	outcome, err := dispatcher.Dispatch(ctx, "s1", "m1", "回复", "")
	require.Error(t, err)
	require.Equal(t, contracts.DeliveryFailedAmbiguous, outcome.Kind)
	assert.Equal(t, 0, store.releaseCount(), "ambiguous 失败不得删除持久占位")

	outcome, err = dispatcher.Dispatch(ctx, "s1", "m1", "重放", "")
	require.NoError(t, err)
	assert.Equal(t, contracts.DeliverySkipped, outcome.Kind)
	assert.Equal(t, 1, sender.count(), "重放不得再次尝试发送")
}

// TestStoreFailureFailsClosed 验证去重存储错误不静默发送。
func TestStoreFailureFailsClosed(t *testing.T) {
	ctx := context.Background()
	store := newFakeDedupStore()
	store.reserveErr = errors.New("forced store failure")
	sender := &countingSender{}
	dispatcher := NewReplyDispatcherWithStore(sender, store)

	outcome, err := dispatcher.Dispatch(ctx, "s1", "m1", "回复", "")
	require.ErrorContains(t, err, "回复去重占位失败")
	require.ErrorContains(t, err, "forced store failure")
	assert.Equal(t, contracts.DeliveryFailedAmbiguous, outcome.Kind)
	assert.Equal(t, 0, sender.count(), "存储错误时必须 fail closed，不得发送")
}

// TestDefiniteReleaseFailureIsReported 验证撤销占位失败不会被吞掉。
func TestDefiniteReleaseFailureIsReported(t *testing.T) {
	ctx := context.Background()
	store := newFakeDedupStore()
	store.releaseErr = errors.New("forced release failure")
	sender := &countingSender{failFrom: 1, err: &contracts.DeliveryError{
		Outcome: contracts.DeliveryOutcome{
			Kind:      contracts.DeliveryFailedDefinite,
			Reason:    contracts.DeliveryReasonRateLimited,
			Retryable: true,
		},
		Err: errors.New("429 too many requests"),
	}}
	dispatcher := NewReplyDispatcherWithStore(sender, store)

	outcome, err := dispatcher.Dispatch(ctx, "s1", "m1", "回复", "")
	require.ErrorContains(t, err, "forced release failure")
	require.Equal(t, contracts.DeliveryFailedDefinite, outcome.Kind)
	assert.True(t, store.hasKey(dispatchKey("s1", "m1", "")), "Release 失败时不得假装占位已删除")
}

// TestPersistentStoreCloseSessionAndReset 验证生命周期操作不静默丢失持久层错误。
func TestPersistentStoreCloseSessionAndReset(t *testing.T) {
	ctx := context.Background()
	store := newFakeDedupStore()
	dispatcher := NewReplyDispatcherWithStore(&countingSender{}, store)
	require.NoError(t, dispatcher.CloseSession("s1"))
	assert.Len(t, store.forgetSession, 1)
	require.NoError(t, dispatcher.Reset(ctx))
	assert.Equal(t, 1, store.resetCount)
}

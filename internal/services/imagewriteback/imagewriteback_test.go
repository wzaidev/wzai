package imagewriteback

// 图片写回任务库的单元测试（imagewriteback.go）。
//
// 覆盖任务状态机：入队 → 取任务 → 完成 / 失败重试 → 超过重试上限 → 批量重置。

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newJournal 建一个临时任务库。
func newJournal(t *testing.T) *Journal {
	t.Helper()
	j, err := NewJournal(filepath.Join(t.TempDir(), "writeback.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = j.Close() })
	return j
}

// TestEnqueueAndNext 验证入队后能取到任务。
func TestEnqueueAndNext(t *testing.T) {
	j := newJournal(t)
	require.NoError(t, j.Enqueue("s1", "m1"))

	job, err := j.NextJob()
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, "s1", job.SessionID)
	assert.Equal(t, "m1", job.MessageID)
	assert.Equal(t, "pending", job.Status)
	assert.Equal(t, 0, job.Attempts)
}

// TestEnqueueRejectsEmpty 验证缺少会话或消息 ID 时报错。
func TestEnqueueRejectsEmpty(t *testing.T) {
	j := newJournal(t)
	assert.Error(t, j.Enqueue("", "m1"))
	assert.Error(t, j.Enqueue("s1", ""))
}

// TestEnqueueIsIdempotent 验证重复入队不会产生第二条任务。
//
// 注意：NextJob 只是「取出下一条待处理任务」，并**不会**把任务标记成处理中，
// 所以连续两次 NextJob 会拿到同一条（这正是崩溃后重试所需要的语义）。
// 真正要保证的是：重复入队不会在表里堆出两条记录。
func TestEnqueueIsIdempotent(t *testing.T) {
	j := newJournal(t)
	require.NoError(t, j.Enqueue("s1", "m1"))
	require.NoError(t, j.Enqueue("s1", "m1"))

	first, err := j.NextJob()
	require.NoError(t, err)
	require.NotNil(t, first)
	second, err := j.NextJob()
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Equal(t, first.MessageID, second.MessageID, "重复入队应指向同一条任务")

	// 表里只有一条记录。
	var count int64
	require.NoError(t, j.db.QueryRow("SELECT count(*) FROM image_writeback_jobs").Scan(&count))
	assert.Equal(t, int64(1), count)
}

// TestCompleteRemovesFromPending 验证完成后不再被取出。
func TestCompleteRemovesFromPending(t *testing.T) {
	j := newJournal(t)
	require.NoError(t, j.Enqueue("s1", "m1"))
	require.NoError(t, j.Complete("s1", "m1"))

	job, err := j.NextJob()
	require.NoError(t, err)
	assert.Nil(t, job, "已完成的任务不应再被取出")
}

// TestFailRetriesUntilMaxAttempts 验证失败会退避重试，超过上限后标记为 failed。
func TestFailRetriesUntilMaxAttempts(t *testing.T) {
	j := newJournal(t)
	require.NoError(t, j.Enqueue("s1", "m1"))

	const maxAttempts = 3
	job, err := j.NextJob()
	require.NoError(t, err)
	require.NotNil(t, job)

	// 让退避时间过去的辅助函数。
	clearBackoff := func() {
		j.mu.Lock()
		_, execErr := j.db.Exec("UPDATE image_writeback_jobs SET retry_at=0 WHERE session_id=? AND message_id=?", "s1", "m1")
		j.mu.Unlock()
		require.NoError(t, execErr)
	}

	// 第一次失败：还没到上限 → 仍然是 pending，但带退避时间。
	require.NoError(t, j.Fail(job, "第一次失败", maxAttempts))
	next, err := j.NextJob()
	require.NoError(t, err)
	assert.Nil(t, next, "退避时间未到不应再被取出")

	clearBackoff()
	next, err = j.NextJob()
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, 1, next.Attempts)
	assert.Equal(t, "第一次失败", next.LastError)

	// 第二次失败：attempts=2，仍未到上限（2 < 3）→ 继续 pending。
	require.NoError(t, j.Fail(next, "第二次失败", maxAttempts))
	clearBackoff()
	next, err = j.NextJob()
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, 2, next.Attempts)

	// 第三次失败：attempts=3，达到上限 → failed。
	require.NoError(t, j.Fail(next, "第三次失败", maxAttempts))

	j.mu.Lock()
	var status string
	require.NoError(t, j.db.QueryRow("SELECT status FROM image_writeback_jobs WHERE session_id=? AND message_id=?", "s1", "m1").Scan(&status))
	j.mu.Unlock()
	assert.Equal(t, "failed", status)

	next, err = j.NextJob()
	require.NoError(t, err)
	assert.Nil(t, next, "failed 的任务不应再被取出")
}

// TestRetryFailedResets 验证批量重置把 failed 任务变回 pending。
func TestRetryFailedResets(t *testing.T) {
	j := newJournal(t)
	require.NoError(t, j.Enqueue("s1", "m1"))
	job, err := j.NextJob()
	require.NoError(t, err)
	require.NoError(t, j.Fail(job, "失败", 1))

	reset, err := j.RetryFailed()
	require.NoError(t, err)
	assert.Equal(t, int64(1), reset)

	next, err := j.NextJob()
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, "pending", next.Status)
	assert.Equal(t, 0, next.Attempts)
}

// TestFailNilJob 验证空任务不会 panic。
func TestFailNilJob(t *testing.T) {
	j := newJournal(t)
	assert.Error(t, j.Fail(nil, "x", 3))
}

// TestNextJobEmpty 验证空队列返回 nil 而不是报错。
func TestNextJobEmpty(t *testing.T) {
	j := newJournal(t)
	job, err := j.NextJob()
	require.NoError(t, err)
	assert.Nil(t, job)
}

// TestJournalPersistsAcrossReopen 验证任务能跨进程重启保留。
func TestJournalPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "writeback.db")

	j1, err := NewJournal(path)
	require.NoError(t, err)
	require.NoError(t, j1.Enqueue("s1", "m1"))
	require.NoError(t, j1.Close())

	j2, err := NewJournal(path)
	require.NoError(t, err)
	defer j2.Close()
	job, err := j2.NextJob()
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, "m1", job.MessageID)
}

// TestFailSetsRetryInFuture 验证重试时间在未来（退避生效）。
func TestFailSetsRetryInFuture(t *testing.T) {
	j := newJournal(t)
	require.NoError(t, j.Enqueue("s1", "m1"))
	job, err := j.NextJob()
	require.NoError(t, err)
	require.NoError(t, j.Fail(job, "boom", 5))

	j.mu.Lock()
	var retryAt float64
	require.NoError(t, j.db.QueryRow("SELECT retry_at FROM image_writeback_jobs WHERE session_id=? AND message_id=?", "s1", "m1").Scan(&retryAt))
	j.mu.Unlock()
	assert.Greater(t, retryAt, float64(time.Now().Unix()), "重试时间应落在未来")
}

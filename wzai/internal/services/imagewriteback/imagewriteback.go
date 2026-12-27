// Package imagewriteback 提供图片写回任务持久化。
//
// 对应 Python 版 src/services/image_writeback_journal.py：
//   - 持久化接收侧图片任务
//   - 消息内容仍从聊天记录读取，不重复保存图片
package imagewriteback

import (
	"database/sql"
	"fmt"
	"sync"
	"time"

	_ "github.com/glebarez/sqlite"
)

// Journal 是图片写回任务库，对应 Python 版 ImageWritebackJournal。
type Journal struct {
	mu   sync.Mutex
	path string
	db   *sql.DB
}

// NewJournal 创建图片写回任务库。
func NewJournal(path string) (*Journal, error) {
	j := &Journal{path: path}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开写回任务库失败: %w", err)
	}
	j.db = db
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return nil, err
	}
	schema := `CREATE TABLE IF NOT EXISTS image_writeback_jobs (
		session_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		attempts INTEGER NOT NULL DEFAULT 0,
		retry_at REAL NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		updated_at REAL NOT NULL,
		PRIMARY KEY (session_id, message_id)
	)`
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("创建写回任务表失败: %w", err)
	}
	return j, nil
}

// Enqueue 入队一条任务。
func (j *Journal) Enqueue(sessionID, messageID string) error {
	if sessionID == "" || messageID == "" {
		return fmt.Errorf("图片入库任务缺少真实聊天流或消息 ID")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.db.Exec(
		"INSERT OR IGNORE INTO image_writeback_jobs(session_id,message_id,updated_at) VALUES (?,?,?)",
		sessionID, messageID, time.Now().Unix(),
	)
	return err
}

// Job 是一条写回任务。
type Job struct {
	SessionID string
	MessageID string
	Status    string
	Attempts  int
	RetryAt   float64
	LastError string
	UpdatedAt float64
}

// NextJob 取下一条待处理任务。
func (j *Journal) NextJob() (*Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	row := j.db.QueryRow(
		"SELECT session_id, message_id, status, attempts, retry_at, last_error, updated_at "+
			"FROM image_writeback_jobs WHERE status='pending' AND retry_at<=? "+
			"ORDER BY retry_at,updated_at LIMIT 1",
		time.Now().Unix(),
	)
	var job Job
	err := row.Scan(&job.SessionID, &job.MessageID, &job.Status, &job.Attempts, &job.RetryAt, &job.LastError, &job.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &job, nil
}

// Complete 标记任务完成。
func (j *Journal) Complete(sessionID, messageID string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.db.Exec(
		"UPDATE image_writeback_jobs SET status='done',last_error='',updated_at=? WHERE session_id=? AND message_id=?",
		time.Now().Unix(), sessionID, messageID,
	)
	return err
}

// Fail 标记任务失败。
func (j *Journal) Fail(job *Job, errMsg string, maxAttempts int) error {
	if job == nil {
		return fmt.Errorf("图片入库任务为空")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	attempts := job.Attempts + 1
	now := time.Now().Unix()
	retryDelay := float64(minInt(300, 1<<minInt(attempts, 9)))
	retryAt := float64(now) + retryDelay
	status := "failed"
	if attempts < maxAttempts {
		status = "pending"
	}
	_, err := j.db.Exec(
		"UPDATE image_writeback_jobs SET status=?,attempts=?,retry_at=?,last_error=?,updated_at=? WHERE session_id=? AND message_id=?",
		status, attempts, retryAt, errMsg, now, job.SessionID, job.MessageID,
	)
	return err
}

// RetryFailed 重置所有失败任务为 pending。
func (j *Journal) RetryFailed() (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	result, err := j.db.Exec(
		"UPDATE image_writeback_jobs SET status='pending',attempts=0,retry_at=0,updated_at=? WHERE status='failed'",
		time.Now().Unix(),
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// Close 关闭连接。
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.db != nil {
		return j.db.Close()
	}
	return nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

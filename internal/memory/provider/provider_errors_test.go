package provider

// 内置 provider 的失败语义回归测试：
//   - 写入失败**不能**被报告为成功（调用方必须知道记忆没存进去）；
//   - 后端缺失（nil store / nil notes）不得 panic，只应返回错误或空结果。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/visibility"
)

// errStore 是「写入必定失败」的 memory store 假件。
//
// 复用 provider_test.go 里已有的 fakeStore 假件风格（不重复声明 fakeStore）。
type errStore struct {
	mu       sync.Mutex
	ingested [][]contracts.MemoryRecord
	// ingestCalls 累计 Ingest 被调用的次数（用于等待后台写入真的发生过）。
	ingestCalls int
}

func (s *errStore) Search(ctx context.Context, query string, limit int, opts map[string]any) ([]contracts.MemoryHit, error) {
	return nil, nil
}

func (s *errStore) Ingest(ctx context.Context, records []contracts.MemoryRecord) error {
	s.mu.Lock()
	s.ingested = append(s.ingested, records)
	s.ingestCalls++
	s.mu.Unlock()
	return errors.New("后端写入失败：磁盘只读")
}

func (s *errStore) Stats(ctx context.Context) (map[string]any, error) { return nil, nil }

func (s *errStore) ingestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ingested)
}

// errNotes 是「写入必定失败」的笔记存储假件。
type errNotes struct {
	addErr error
}

func (n *errNotes) SearchAsMemory(ctx context.Context, query string, limit int, aud ...visibility.Audience) []contracts.MemoryHit {
	return nil
}

func (n *errNotes) Add(ctx context.Context, kind, content, sessionID, tags string, importance int) (uint, error) {
	if n.addErr != nil {
		return 0, n.addErr
	}
	return 1, nil
}

// TestBuiltinWriteFailureIsNotReportedAsSuccess 验证**写入失败不会被报告为成功**。
//
// 覆盖三条写入路径：
//  1. SyncTurn：后台写入失败必须被记录下来，并在下一次 SyncTurn 时以错误返回；
//     （SyncTurn 本身是异步入队，失败发生在后台，所以不可能当场返回 ——
//     如果完全不记录，调用方永远不知道记忆在静默丢失。）
//  2. note_add 工具：notes.Add 返回错误时，工具结果必须是 success=false。
//  3. 无后端时：note_add / query_memory 必须返回 success=false，而不是 success=true。
func TestBuiltinWriteFailureIsNotReportedAsSuccess(t *testing.T) {
	ctx := context.Background()

	t.Run("SyncTurn 后台写入失败被记录并在下次 SyncTurn 上报", func(t *testing.T) {
		store := &errStore{}
		b := NewBuiltin(store, nil, BuiltinConfig{})
		require.NoError(t, b.Initialize(ctx, InitOptions{SessionID: "s1", AgentContext: "primary"}))
		defer func() { _ = b.Close(ctx) }()

		// 第一轮：入队成功（真正的写入在后台），此时还没有失败可报。
		require.NoError(t, b.SyncTurn(ctx, "你好", "你好呀", "s1", nil),
			"首次 SyncTurn 只负责入队，不应有错误")

		// 等后台写入真的发生过（Ingest 被调用过）。
		waitFor(t, 3*time.Second, func() bool { return store.ingestCount() > 0 })

		// 后台写入确实失败了：失败次数必须被记录。
		waitFor(t, 3*time.Second, func() bool { return b.WriteFailures() > 0 })
		assert.Greater(t, b.WriteFailures(), int64(0),
			"后台写入失败必须被计数，不能被静默丢弃")

		// 第二轮：必须把上一次的后台失败以错误形式返回给调用方。
		err := b.SyncTurn(ctx, "再聊", "好的", "s1", nil)
		require.Error(t, err, "后台写入失败后，下一次 SyncTurn 必须返回错误")
		assert.Contains(t, err.Error(), "写入失败", "错误信息应说明是写入失败")
	})

	t.Run("note_add 写入失败时返回 success=false", func(t *testing.T) {
		notes := &errNotes{addErr: errors.New("笔记库不可写")}
		b := NewBuiltin(&fakeStore{}, notes, BuiltinConfig{})

		out, err := b.HandleToolCall(ctx, "note_add", map[string]any{"content": "记住这件事"})
		require.NoError(t, err, "工具失败应作为结果返回，而不是 error")
		m, ok := out.(map[string]any)
		require.True(t, ok, "工具结果应为 map，实际 %T", out)
		assert.Equal(t, false, m["success"],
			"写入失败时不得报告成功，实际结果: %v", m)
		assert.NotEmpty(t, m["error"], "失败结果应带错误说明")
	})

	t.Run("无后端时工具不得报告成功", func(t *testing.T) {
		b := NewBuiltin(nil, nil, BuiltinConfig{})

		for _, name := range []string{"note_add", "query_memory", "note_search"} {
			out, err := b.HandleToolCall(ctx, name, map[string]any{"content": "x", "query": "x"})
			require.NoError(t, err, "%s 不应返回 error", name)
			m, ok := out.(map[string]any)
			require.True(t, ok, "%s 结果应为 map", name)
			assert.Equal(t, false, m["success"],
				"无后端时 %s 不得报告成功，实际结果: %v", name, m)
		}
	})
}

// TestBuiltinNilStoreDoesNotPanic 验证后端缺失时**不会 panic**，
// 而是返回错误或空结果。
//
// 覆盖两类「nil」：
//  1. 真正的 nil 接口（NewBuiltin(nil, nil, ...)）；
//  2. **typed nil**（接口里装着一个 nil 指针）——
//     这是生产里更隐蔽的一种：调用方写 NewBuiltin(w.memoryKernel(), ...)
//     而 memoryKernel() 在未启用记忆内核时返回 (*memory.Kernel)(nil)。
//     直接存进接口字段后 `store == nil` 为 false，于是各处
//     `if b.store != nil` 都会走进「有后端」的分支，
//     直到调用具体方法时才在 nil 指针上崩掉。
func TestBuiltinNilStoreDoesNotPanic(t *testing.T) {
	ctx := context.Background()

	t.Run("完全 nil 后端不 panic", func(t *testing.T) {
		b := NewBuiltin(nil, nil, BuiltinConfig{})
		require.False(t, b.IsAvailable(), "无后端时不可用")
		assert.Empty(t, b.ToolSchemas(), "无后端时不应暴露工具")

		// Prefetch：返回空且无错误。
		out, err := b.Prefetch(ctx, "查询", "s1")
		require.NoError(t, err)
		assert.Empty(t, out)

		// SyncTurn：必须返回错误（这一轮不会被保存），
		// 而不是静默返回 nil 让调用方以为已经存好了。
		err = b.SyncTurn(ctx, "你好", "你好呀", "s1", nil)
		require.Error(t, err, "无后端时 SyncTurn 必须报错（记忆不会被保存）")
	})

	t.Run("typed nil 后端不 panic", func(t *testing.T) {
		// 构造一个「装着 nil 指针」的接口。
		var typedNil *fakeStore
		var asInterface contracts.MemoryStore = typedNil
		// 语言层面的 `== nil` 对 typed nil 判定为 **false**（接口本身非 nil），
		// 这正是它危险的地方：各处的 `if b.store != nil` 都会走进「有后端」分支。
		// （testify 的 NotNil 走反射，会把它当成 nil，所以这里用原生比较。）
		require.True(t, asInterface != nil,
			"构造前提：typed nil 装进接口后，语言层面 != nil 仍为真")

		b := NewBuiltin(asInterface, nil, BuiltinConfig{})
		assert.False(t, b.IsAvailable(),
			"typed nil 后端应被识别为不可用（否则后面会 nil 指针崩溃）")

		// 各条路径都不应 panic。
		out, err := b.Prefetch(ctx, "查询", "s1")
		require.NoError(t, err)
		assert.Empty(t, out)

		err = b.SyncTurn(ctx, "你好", "你好呀", "s1", nil)
		require.Error(t, err, "typed nil 后端时 SyncTurn 必须报错")

		assert.Empty(t, b.ToolSchemas(), "typed nil 后端时不应暴露工具")
	})

	t.Run("nil 后端下的工具调用不 panic", func(t *testing.T) {
		b := NewBuiltin(nil, nil, BuiltinConfig{})
		for _, name := range []string{"query_memory", "note_search", "note_add", "unknown"} {
			require.NotPanics(t, func() {
				_, _ = b.HandleToolCall(ctx, name, map[string]any{"query": "x", "content": "x"})
			}, "工具 %s 不应 panic", name)
		}
	})
}

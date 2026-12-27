// 配置文件热重载监视器的测试（对应 Python file_watcher.py 的行为验证）。
package config

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// watchSignals 收集热重载回调收到的配置值（deadline 驱动，不用固定 sleep）。
type watchSignals struct {
	mu       sync.Mutex
	nick     []string
	talk     []float64
	models   []int
	reloaded chan struct{}
}

func newWatchSignals() *watchSignals {
	return &watchSignals{reloaded: make(chan struct{}, 32)}
}

func (w *watchSignals) bot(cfg *Config) {
	w.mu.Lock()
	w.nick = append(w.nick, cfg.Bot.Nickname)
	w.talk = append(w.talk, cfg.Chat.ReplyTiming.TalkValue)
	w.mu.Unlock()
	select {
	case w.reloaded <- struct{}{}:
	default:
	}
}

func (w *watchSignals) model(cfg *ModelConfig) {
	w.mu.Lock()
	w.models = append(w.models, len(cfg.Models))
	w.mu.Unlock()
	select {
	case w.reloaded <- struct{}{}:
	default:
	}
}

func (w *watchSignals) snapshot() (nick []string, talk []float64, models []int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string{}, w.nick...), append([]float64{}, w.talk...), append([]int{}, w.models...)
}

// waitFor 等待指定数量的重载信号（超时即失败，避免慢 sleep 造成抖动）。
func waitFor(t *testing.T, signals *watchSignals, count int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	seen := 0
	for seen < count {
		select {
		case <-signals.reloaded:
			seen++
		case <-deadline:
			t.Fatalf("等待热重载回调超时：已收到 %d 次，期望 %d 次", seen, count)
		}
	}
}

// settleCount 在 quiet 静默期内排空信号并返回总次数。
func settleCount(t *testing.T, signals *watchSignals, quiet time.Duration) int {
	t.Helper()
	total := 0
	for {
		select {
		case <-signals.reloaded:
			total++
		case <-time.After(quiet):
			return total
		}
	}
}

// newWatchManager 在临时目录准备一份可载入的配置与已注册回调的管理器。
func newWatchManager(t *testing.T) (*Manager, string, *watchSignals) {
	t.Helper()
	dir := t.TempDir()
	botPath := filepath.Join(dir, BotConfigFile)
	modelPath := filepath.Join(dir, ModelConfigFile)

	cfg := DefaultConfig()
	cfg.Bot.Nickname = "初号麦麦"
	cfg.Chat.ReplyTiming.TalkValue = 0.25
	require.NoError(t, writeTOML(botPath, cfg))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))

	signals := newWatchSignals()
	m := NewManagerWithPaths(botPath, modelPath)
	m.OnReload(signals.bot)
	m.OnModelReload(signals.model)
	_, err := m.Load()
	require.NoError(t, err)
	return m, dir, signals
}

// TestWatchReloadsBotConfig 验证修改 bot_config.toml 后回调拿到新值。
func TestWatchReloadsBotConfig(t *testing.T) {
	m, dir, signals := newWatchManager(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, m.Watch(ctx))

	cfg := DefaultConfig()
	cfg.Bot.Nickname = "变更后的麦麦"
	cfg.Chat.ReplyTiming.TalkValue = 0.75
	require.NoError(t, writeTOML(filepath.Join(dir, BotConfigFile), cfg))

	waitFor(t, signals, 1)
	nick, talk, _ := signals.snapshot()
	require.Equal(t, "变更后的麦麦", nick[len(nick)-1])
	require.Equal(t, 0.75, talk[len(talk)-1])
	require.Equal(t, "变更后的麦麦", m.Config().Bot.Nickname)
}

// TestWatchDebouncesBurst 验证防抖窗口把密集的连续写入合并成少量重载。
func TestWatchDebouncesBurst(t *testing.T) {
	m, dir, signals := newWatchManager(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, m.Watch(ctx))

	path := filepath.Join(dir, BotConfigFile)
	const burst = 6
	for i := 0; i < burst; i++ {
		cfg := m.Config()
		cfg.Bot.Nickname = "快速写入"
		cfg.Chat.ReplyTiming.TalkValue = float64(i)
		require.NoError(t, writeTOML(path, cfg))
	}

	// 密集写入必须被防抖窗口合并：6 次写入最多产生 2 次重载。
	waitFor(t, signals, 1)
	total := settleCount(t, signals, WatchDebounce*2)
	require.LessOrEqual(t, total, 2, "防抖窗口必须合并密集写入")
	nick, _, _ := signals.snapshot()
	require.Equal(t, "快速写入", nick[len(nick)-1])
}

// TestWatchModelConfig 验证 model_config.toml 变更走模型回调，不触发主配置回调。
func TestWatchModelConfig(t *testing.T) {
	m, dir, signals := newWatchManager(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, m.Watch(ctx))

	path := filepath.Join(dir, ModelConfigFile)
	modelCfg := m.ModelConfig()
	modelCfg.Models = modelCfg.Models[:max(1, len(modelCfg.Models)-1)]
	require.NoError(t, writeTOML(path, modelCfg))

	waitFor(t, signals, 1)
	_, _, models := signals.snapshot()
	require.NotEmpty(t, models)
	require.Equal(t, len(modelCfg.Models), models[len(models)-1])
	nick, _, _ := signals.snapshot()
	require.Empty(t, nick, "模型配置变更不应触发主配置回调")
}

// TestWatchAtomicReplace 验证编辑器风格的临时文件改名替换同样能触发热重载。
func TestWatchAtomicReplace(t *testing.T) {
	m, dir, signals := newWatchManager(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, m.Watch(ctx))

	cfg := m.Config()
	cfg.Bot.Nickname = "原子替换"
	require.NoError(t, writeTOML(filepath.Join(dir, BotConfigFile+".tmp"), cfg))

	final := filepath.Join(dir, BotConfigFile)
	require.NoError(t, os.Rename(filepath.Join(dir, BotConfigFile+".tmp"), final))

	waitFor(t, signals, 1)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && m.Config().Bot.Nickname != "原子替换" {
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, "原子替换", m.Config().Bot.Nickname)
}

// TestWatchInvalidConfigKeepsPrevious 验证配置写坏时保留旧配置且不回调。
func TestWatchInvalidConfigKeepsPrevious(t *testing.T) {
	m, dir, signals := newWatchManager(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, m.Watch(ctx))

	// 非法的去抖模式会让 validate() 报错。
	cfg := m.Config()
	cfg.Chat.ReplyTiming.MessageDebounceMode = "not-a-mode"
	require.NoError(t, writeTOML(filepath.Join(dir, BotConfigFile), cfg))

	// 给监视器一点时间处理（坏配置不应产生成功回调）。
	select {
	case <-signals.reloaded:
		t.Fatal("非法配置不应触发成功重载回调")
	case <-time.After(WatchDebounce * 4):
	}
	require.Equal(t, "初号麦麦", m.Config().Bot.Nickname)

	// 修复后应恢复正常热重载。
	cfg = m.Config()
	cfg.Chat.ReplyTiming.MessageDebounceMode = "fast"
	cfg.Bot.Nickname = "修复后的麦麦"
	require.NoError(t, writeTOML(filepath.Join(dir, BotConfigFile), cfg))
	waitFor(t, signals, 1)
	require.Equal(t, "修复后的麦麦", m.Config().Bot.Nickname)
}

// TestWatchStopsOnContextCancel 验证 ctx 取消后监视协程退出。
func TestWatchStopsOnContextCancel(t *testing.T) {
	m, _, _ := newWatchManager(t)

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, m.Watch(ctx))
	require.NoError(t, m.Watch(ctx)) // 幂等：不会创建第二个循环

	cancel()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.RLock()
		watching := m.watching
		m.mu.RUnlock()
		if !watching {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("ctx 取消后监视器未停止")
}

// TestWatchUnrelatedFileIgnored 验证同目录的无关文件变更不触发热重载。
func TestWatchUnrelatedFileIgnored(t *testing.T) {
	m, dir, signals := newWatchManager(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, m.Watch(ctx))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hello"), 0o644))
	select {
	case <-signals.reloaded:
		t.Fatal("无关文件不应触发配置热重载")
	case <-time.After(WatchDebounce * 3):
	}
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

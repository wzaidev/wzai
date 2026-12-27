package wzai

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LevelFromString parses a config log level ("debug", "info", "warn", "error").
func LevelFromString(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug", "trace":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error", "fatal":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// logSink receives rendered log lines (webui live view, tests, ...).
type logSink func(level, msg string)

// logFanout is a slog.Handler that writes to one inner handler while also
// mirroring every record to a set of sinks. Sinks can be added at any time
// (the webui attaches after the runtime is already running) and the shared
// state is a pointer, so loggers derived via With() see late sinks too.
type logFanout struct {
	inner slog.Handler
	state *fanoutState
}

type fanoutState struct {
	mu    sync.RWMutex
	sinks []logSink
}

func (f *logFanout) Enabled(ctx context.Context, l slog.Level) bool {
	return f.inner.Enabled(ctx, l)
}

func (f *logFanout) Handle(ctx context.Context, r slog.Record) error {
	f.state.mu.RLock()
	sinks := f.state.sinks
	f.state.mu.RUnlock()
	if len(sinks) > 0 {
		var b strings.Builder
		b.WriteString(r.Message)
		r.Attrs(func(a slog.Attr) bool {
			b.WriteString(" ")
			b.WriteString(a.Key)
			b.WriteString("=")
			b.WriteString(fmt.Sprint(a.Value))
			return true
		})
		level := strings.ToUpper(r.Level.String())
		msg := b.String()
		for _, sink := range sinks {
			func() {
				defer func() { _ = recover() }()
				sink(level, msg)
			}()
		}
	}
	return f.inner.Handle(ctx, r)
}

func (f *logFanout) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &logFanout{inner: f.inner.WithAttrs(attrs), state: f.state}
}

func (f *logFanout) WithGroup(name string) slog.Handler {
	return &logFanout{inner: f.inner.WithGroup(name), state: f.state}
}

// addSink registers a log sink and returns a function that removes it.
func (f *logFanout) addSink(s logSink) func() {
	f.state.mu.Lock()
	idx := len(f.state.sinks)
	f.state.sinks = append(f.state.sinks, s)
	f.state.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			f.state.mu.Lock()
			defer f.state.mu.Unlock()
			if idx < len(f.state.sinks) {
				f.state.sinks = append(f.state.sinks[:idx], f.state.sinks[idx+1:]...)
			}
		})
	}
}

// newLogTee wraps inner so records are mirrored to sinks added later.
func newLogTee(inner slog.Handler) (*slog.Logger, *logFanout) {
	f := &logFanout{inner: inner, state: &fanoutState{}}
	return slog.New(f), f
}

// dailyFileHandler appends log lines to logs/wzai-YYYY-MM-DD.log, rolling over
// at midnight (mioku/karin behaviour). Failures are swallowed: logging must
// never break the bot.
type dailyFileHandler struct {
	mu      sync.Mutex
	dir     string
	current string
	file    *os.File
	inner   slog.Handler
	// record lets the runtime close the handle on shutdown so temp dirs and
	// rolling upgrades can remove files.
	record *fileRegistry
}

// fileRegistry tracks open log files so they can be closed on shutdown.
type fileRegistry struct {
	mu     sync.Mutex
	files  map[*os.File]struct{}
	closed bool
}

func newFileRegistry() *fileRegistry {
	return &fileRegistry{files: map[*os.File]struct{}{}}
}

func (r *fileRegistry) add(f *os.File) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.files[f] = struct{}{}
	return true
}

func (r *fileRegistry) remove(f *os.File) {
	r.mu.Lock()
	delete(r.files, f)
	r.mu.Unlock()
}

// isClosed 报告登记器是否已经关闭。
//
// 用途：**在创建文件之前**先问一句 —— 否则 CloseAll 之后再来一条日志，
// 会先在磁盘上**建出一个空文件**、再因为登记失败把它关掉，
// 结果就是「目录非空」的残留（Windows 上临时目录删不掉就是这么来的）。
func (r *fileRegistry) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// CloseAll closes every registered file and stops further writes.
func (r *fileRegistry) CloseAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for f := range r.files {
		_ = f.Close()
		delete(r.files, f)
	}
}

func newDailyFileLogger(dir string, inner slog.Handler) *dailyFileHandler {
	return &dailyFileHandler{dir: dir, inner: inner, record: newFileRegistry()}
}

func (h *dailyFileHandler) Enabled(ctx context.Context, l slog.Level) bool { return true }

func (h *dailyFileHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	h.ensureLocked()
	if h.file != nil {
		var b strings.Builder
		b.WriteString(r.Time.Format("2006-01-02 15:04:05.000"))
		b.WriteString(" [")
		b.WriteString(strings.ToUpper(r.Level.String()))
		b.WriteString("] ")
		b.WriteString(r.Message)
		r.Attrs(func(a slog.Attr) bool {
			b.WriteString(" ")
			b.WriteString(a.Key)
			b.WriteString("=")
			b.WriteString(fmt.Sprint(a.Value))
			return true
		})
		b.WriteString("\n")
		_, _ = h.file.WriteString(b.String())
	}
	h.mu.Unlock()
	if h.inner != nil {
		return h.inner.Handle(ctx, r)
	}
	return nil
}

func (h *dailyFileHandler) ensureLocked() {
	// 已经关闭的登记器**不再创建任何文件** ——
	// 否则关停之后再来的日志会留下一个空文件（目录删不掉的直接原因）。
	if h.record != nil && h.record.isClosed() {
		return
	}
	day := time.Now().Format("2006-01-02")
	if h.file != nil && h.current == day {
		return
	}
	if h.file != nil {
		if h.record != nil {
			h.record.remove(h.file)
		}
		_ = h.file.Close()
		h.file = nil
	}
	if err := os.MkdirAll(h.dir, 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(h.dir, "wzai-"+day+".log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	if h.record != nil && !h.record.add(f) {
		_ = f.Close()
		return
	}
	h.file = f
	h.current = day
}

// Close releases every open log file (derived handlers share the registry).
func (h *dailyFileHandler) Close() {
	h.mu.Lock()
	h.file = nil
	h.mu.Unlock()
	if h.record != nil {
		h.record.CloseAll()
	}
}

func (h *dailyFileHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var inner slog.Handler
	if h.inner != nil {
		inner = h.inner.WithAttrs(attrs)
	}
	return &dailyFileHandler{dir: h.dir, inner: inner, record: h.record}
}

func (h *dailyFileHandler) WithGroup(name string) slog.Handler {
	var inner slog.Handler
	if h.inner != nil {
		inner = h.inner.WithGroup(name)
	}
	return &dailyFileHandler{dir: h.dir, inner: inner, record: h.record}
}

// pickFreeAddr chooses a listen address; if the port is taken it advances
// until it finds a free one (up to 50 attempts).
func pickFreeAddr(addr string) string {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil || port == 0 {
		return addr
	}
	for i := 0; i < 50; i++ {
		candidate := fmt.Sprintf("%s:%d", host, port+i)
		ln, err := net.Listen("tcp", candidate)
		if err == nil {
			ln.Close()
			return candidate
		}
	}
	return addr
}

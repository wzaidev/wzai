package wzai

import (
	"context"
	"log/slog"
)

// levelHandler gates an inner handler by a dynamic level (so log_level can be
// changed at runtime without rebuilding the logger).
type levelHandler struct {
	inner slog.Handler
	level *slog.LevelVar
}

func (h *levelHandler) Enabled(ctx context.Context, l slog.Level) bool {
	if h.level != nil && l < h.level.Level() {
		return false
	}
	return h.inner.Enabled(ctx, l)
}

func (h *levelHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.inner.Handle(ctx, r)
}

func (h *levelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &levelHandler{inner: h.inner.WithAttrs(attrs), level: h.level}
}

func (h *levelHandler) WithGroup(name string) slog.Handler {
	return &levelHandler{inner: h.inner.WithGroup(name), level: h.level}
}

// SetLogLevel changes the runtime log level (config hot update).
func (r *Runtime) SetLogLevel(name string) {
	if r.logLevel != nil {
		r.logLevel.Set(LevelFromString(name))
	}
}

package memoryflow

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/llm"
)

type overrideCaptureGenerator struct {
	mu   sync.Mutex
	seen map[string]string
}

func (g *overrideCaptureGenerator) GenerateSummary(ctx context.Context, sessionID string, messageLimit int, endTime time.Time) (string, error) {
	key := ""
	if ov, ok := llm.ModelOverrideFrom(ctx); ok {
		key = ov.APIKey
	}
	g.mu.Lock()
	if g.seen == nil {
		g.seen = map[string]string{}
	}
	g.seen[sessionID] = key
	g.mu.Unlock()
	return "摘要-" + sessionID, nil
}

func (g *overrideCaptureGenerator) get(sessionID string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.seen[sessionID]
	return v, ok
}

func TestChatSummaryWritebackCapturesPerTaskContextOverride(t *testing.T) {
	kernel := &fakeKernel{}
	gen := &overrideCaptureGenerator{}
	svc := NewChatSummaryWriteback(kernel, 16, 1)
	svc.SetSummaryGenerator(gen)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	ctxA := llm.WithModelOverride(context.Background(), llm.ModelOverride{
		Provider: "gp", BaseURL: "https://a.example", Model: "ma", APIKey: "key-a",
	})
	ctxB := llm.WithModelOverride(context.Background(), llm.ModelOverride{
		Provider: "gp", BaseURL: "https://b.example", Model: "mb", APIKey: "key-b",
	})
	svc.EnqueueWithContext(ctxA, "sess-a", "u1", "g1", time.Now())
	svc.EnqueueWithContext(ctxB, "sess-b", "u2", "g2", time.Now())
	svc.Enqueue("sess-default", "u3", "g3", time.Now())

	require.True(t, waitFor(t, time.Second, func() bool {
		_, a := gen.get("sess-a")
		_, b := gen.get("sess-b")
		_, d := gen.get("sess-default")
		return a && b && d
	}))
	a, _ := gen.get("sess-a")
	b, _ := gen.get("sess-b")
	d, _ := gen.get("sess-default")
	assert.Equal(t, "key-a", a, "session A must use its own group override")
	assert.Equal(t, "key-b", b, "session B must use its own group override")
	assert.Equal(t, "", d, "no override must leave context without group override")
}

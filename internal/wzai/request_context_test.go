package wzai

import (
	"context"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/computer"
	"github.com/maibot/maibot/internal/llm"
)

func TestRuntimeRequestContextCarriesGroupModelAndSandboxTarget(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "sess-ctx", Platform: "qq", IsGroupChat: true})
	rt.SetModelOverride(&llm.ModelOverride{
		Provider: "gp", BaseURL: "https://gp.example/v1", Model: "gm", APIKey: "gk",
	})
	rt.SetSandboxTarget("prod")

	ctx := rt.requestContext(context.Background())
	ov, ok := llm.ModelOverrideFrom(ctx)
	if !ok || ov.Provider != "gp" || ov.Model != "gm" || ov.APIKey != "gk" {
		t.Fatalf("model override missing from runtime context: %+v", ov)
	}
	target, marked := computer.GroupTargetFromContext(ctx)
	if !marked || target != "prod" {
		t.Fatalf("group sandbox target missing from runtime context: %q marked=%v", target, marked)
	}

	// Explicit tool target is carried on a different key and takes precedence
	// when the tool layer applies its argument.
	explicit := computer.WithTarget(ctx, "beta")
	if got := computer.TargetFromContext(explicit); got != "beta" {
		t.Fatalf("explicit target not attached: %q", got)
	}
	if got, _ := computer.GroupTargetFromContext(explicit); got != "prod" {
		t.Fatalf("group target should remain available alongside explicit arg: %q", got)
	}

	// Clearing the runtime override removes the group marker.
	rt.SetSandboxTarget("")
	ctx2 := rt.requestContext(context.Background())
	if _, marked := computer.GroupTargetFromContext(ctx2); marked {
		t.Fatal("cleared sandbox target must not attach group marker")
	}
	// Runtime context for another runtime does not see first runtime's override.
	rt2 := NewRuntime(RuntimeOptions{SessionID: "sess-other"})
	ctx3 := rt2.requestContext(context.Background())
	if _, ok := llm.ModelOverrideFrom(ctx3); ok {
		t.Fatal("model override leaked to another runtime")
	}
	if _, marked := computer.GroupTargetFromContext(ctx3); marked {
		t.Fatal("sandbox target leaked to another runtime")
	}
}

func TestRuntimeRequestContextCarriesAgentIDAndPrincipalScope(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "sess-agent-ctx", Platform: "qq", AgentID: 9})
	rt.UpdatePrincipalForAgent("qq", "u1", "sess-agent-ctx", false, 9)
	ctx := rt.requestContext(context.Background())
	if got := computer.AgentIDFromContext(ctx); got != 9 {
		t.Fatalf("agent id missing from runtime context: %d", got)
	}
	if got := rt.CurrentPrincipal().AgentID; got != 9 {
		t.Fatalf("principal agent id = %d, want 9", got)
	}
	rt2 := NewRuntime(RuntimeOptions{SessionID: "sess-other-ctx"})
	if got := computer.AgentIDFromContext(rt2.requestContext(context.Background())); got != 0 {
		t.Fatalf("legacy runtime must not carry agent id: %d", got)
	}
}

type ctxValueKey struct{}

func TestSubAgentTaskManagerStartWithContextPreservesValues(t *testing.T) {
	m := NewSubAgentTaskManager()
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), ctxValueKey{}, "group-a"))
	got := make(chan string, 1)
	task := m.StartWithContext(parent, "ctx-task", "ctx propagation", []string{"query_memory"},
		func(ctx context.Context, task *SubAgentTask) (SubAgentOutcome, error) {
			v, _ := ctx.Value(ctxValueKey{}).(string)
			got <- v
			return SubAgentOutcome{Conclusion: "ok"}, nil
		}, nil)
	cancel() // parent cancellation must not cancel the detached background task.
	select {
	case v := <-got:
		if v != "group-a" {
			t.Fatalf("context value not propagated to background task: %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("background task did not run")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := m.Get(task.TaskID); ok && snap.Status == SubAgentCompleted {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("background task did not complete")
}

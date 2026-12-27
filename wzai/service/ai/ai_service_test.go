package serviceai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProvider 是一个可编程的 OpenAI 兼容端点。
type fakeProvider struct {
	mu       sync.Mutex
	requests []map[string]any
	handler  func(w http.ResponseWriter, body map[string]any)
}

func (f *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.requests = append(f.requests, body)
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		h(w, body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
}

func (f *fakeProvider) lastRequest(t *testing.T) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.requests)
	return f.requests[len(f.requests)-1]
}

func newTestService(t *testing.T, baseURL string) (*Service, *Instance) {
	t.Helper()
	svc := New()
	inst, err := svc.CreateInstance("test:model", "test", "test-model", "secret", baseURL)
	require.NoError(t, err)
	return svc, inst
}

func TestCompleteRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		ctx  context.Context
		inst *Instance
	}{
		{name: "nil context", ctx: nil, inst: &Instance{}},
		{name: "nil instance", ctx: context.Background(), inst: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := New()
			_, err := svc.Complete(tc.ctx, tc.inst, CompleteOptions{})
			require.Error(t, err)
		})
	}
}

func TestCompletePropagatesHTTPError(t *testing.T) {
	prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	_, err := svc.Complete(context.Background(), inst, CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")
	assert.Contains(t, err.Error(), "boom")
}

func TestCompletePropagatesMalformedJSON(t *testing.T) {
	prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
		_, _ = w.Write([]byte("not-json"))
	}}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	_, err := svc.Complete(context.Background(), inst, CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	require.Error(t, err)
}

func TestCompletePropagatesNoChoices(t *testing.T) {
	prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	_, err := svc.Complete(context.Background(), inst, CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no choices")
}

func TestCompletePropagatesInvalidToolArguments(t *testing.T) {
	prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"t","arguments":"{oops"}}]}}]}`))
	}}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	_, err := svc.Complete(context.Background(), inst, CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid tool arguments")
}

func TestCompleteSendsSystemPromptAndModel(t *testing.T) {
	prov := &fakeProvider{}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	resp, err := svc.Complete(context.Background(), inst, CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "hello"}},
		System:   "be nice",
	})
	require.NoError(t, err)
	assert.Equal(t, "hi", resp.Text)

	body := prov.lastRequest(t)
	assert.Equal(t, "test-model", body["model"])
	msgs := body["messages"].([]any)
	require.Len(t, msgs, 2)
	first := msgs[0].(map[string]any)
	assert.Equal(t, "system", first["role"])
	assert.Equal(t, "be nice", first["content"])
}

func TestCompleteRunsToolLoop(t *testing.T) {
	var call int
	prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
		call++
		if call == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"pong\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"}}]}`))
	}}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	var gotArgs map[string]any
	require.NoError(t, svc.RegisterSkill(AISkill{
		Name: "demo",
		Tools: []AITool{{
			Name: "echo",
			Handler: func(ctx context.Context, args map[string]any, ev any) (string, error) {
				gotArgs = args
				return "pong", nil
			},
		}},
	}))

	resp, err := svc.Complete(context.Background(), inst, CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "go"}},
		MaxIter:  3,
	})
	require.NoError(t, err)
	assert.Equal(t, "done", resp.Text)
	assert.Equal(t, "pong", gotArgs["text"])

	// 第二次请求必须带上助手消息和 tool 结果。
	body := prov.lastRequest(t)
	msgs := body["messages"].([]any)
	require.Len(t, msgs, 3)
	assistant := msgs[1].(map[string]any)
	assert.Equal(t, "assistant", assistant["role"])
	calls := assistant["tool_calls"].([]any)
	require.Len(t, calls, 1)
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	assert.Equal(t, "echo", fn["name"])
	assert.JSONEq(t, `{"text":"pong"}`, fn["arguments"].(string))

	toolMsg := msgs[2].(map[string]any)
	assert.Equal(t, "tool", toolMsg["role"])
	assert.Equal(t, "call-1", toolMsg["tool_call_id"])
	assert.Equal(t, "pong", toolMsg["content"])
}

func TestCompleteReportsMissingTool(t *testing.T) {
	var call int
	prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
		call++
		if call == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"missing","arguments":"{}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	_, err := svc.Complete(context.Background(), inst, CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "go"}},
		MaxIter:  2,
	})
	require.NoError(t, err)

	body := prov.lastRequest(t)
	msgs := body["messages"].([]any)
	toolMsg := msgs[len(msgs)-1].(map[string]any)
	assert.Contains(t, toolMsg["content"], "not found")
}

func TestCompletePropagatesToolHandlerError(t *testing.T) {
	var call int
	prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
		call++
		if call == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"boom","arguments":"{}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	require.NoError(t, svc.RegisterSkill(AISkill{
		Name: "demo",
		Tools: []AITool{{
			Name: "boom",
			Handler: func(ctx context.Context, args map[string]any, ev any) (string, error) {
				return "", errors.New("kaboom")
			},
		}},
	}))

	_, err := svc.Complete(context.Background(), inst, CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "go"}},
		MaxIter:  2,
	})
	require.NoError(t, err)
	body := prov.lastRequest(t)
	msgs := body["messages"].([]any)
	toolMsg := msgs[len(msgs)-1].(map[string]any)
	assert.Contains(t, toolMsg["content"], "kaboom")
}

func TestCreateInstanceValidation(t *testing.T) {
	svc := New()
	_, err := svc.CreateInstance("", "", "", "", "")
	require.Error(t, err)

	_, err = svc.CreateInstance("", "prov", "model", "", "")
	require.NoError(t, err)
	inst, ok := svc.GetInstance("prov:model")
	require.True(t, ok)
	assert.Equal(t, "prov:model", inst.ID)
}

func TestInstanceCompleteDelegatesToService(t *testing.T) {
	prov := &fakeProvider{}
	srv := httptest.NewServer(prov)
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	require.NotNil(t, svc)
	resp, err := inst.Complete(context.Background(), CompleteOptions{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "hi", resp.Text)

	orphan := &Instance{ID: "orphan"}
	_, err = orphan.Complete(context.Background(), CompleteOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not attached")
}

func TestRoleBindingAndDefaults(t *testing.T) {
	svc := New()
	inst, err := svc.CreateInstance("a", "p", "m", "", "")
	require.NoError(t, err)

	def, ok := svc.GetDefault()
	require.True(t, ok)
	assert.Equal(t, inst.ID, def.ID)

	_, err = svc.CreateInstance("b", "p2", "m2", "", "")
	require.NoError(t, err)
	require.NoError(t, svc.SetDefault("b"))
	def, ok = svc.GetDefault()
	require.True(t, ok)
	assert.Equal(t, "b", def.ID)

	require.Error(t, svc.SetDefault("missing"))
	require.NoError(t, svc.BindRole("main", "a"))
	byRole, ok := svc.GetInstanceByRole("main")
	require.True(t, ok)
	assert.Equal(t, "a", byRole.ID)

	require.Error(t, svc.BindRole("main", "missing"))

	require.True(t, svc.RemoveInstance("a"))
	// 角色绑定随实例一起失效，查询回落到默认实例。
	byRole, ok = svc.GetInstanceByRole("main")
	require.True(t, ok)
	assert.Equal(t, "b", byRole.ID)
	assert.False(t, svc.RemoveInstance("a"))
}

func TestFallbackChainIsCopied(t *testing.T) {
	svc := New()
	svc.SetFallbackChain([]string{"a", "b"})
	got := svc.FallbackChain()
	got[0] = "mutated"
	again := svc.FallbackChain()
	assert.Equal(t, "a", again[0])
}

func TestRegisterSkillRejectsEmptyName(t *testing.T) {
	svc := New()
	require.Error(t, svc.RegisterSkill(AISkill{Name: ""}))
}

func TestRemoveSkillKeepsOtherSkillTool(t *testing.T) {
	svc := New()
	require.NoError(t, svc.RegisterSkill(AISkill{
		Name: "a",
		Tools: []AITool{{Name: "shared", Handler: func(context.Context, map[string]any, any) (string, error) {
			return "a", nil
		}}},
	}))
	require.NoError(t, svc.RegisterSkill(AISkill{
		Name: "b",
		Tools: []AITool{{Name: "shared", Handler: func(context.Context, map[string]any, any) (string, error) {
			return "b", nil
		}}},
	}))

	require.True(t, svc.RemoveSkill("a"))
	tool, ok := svc.GetTool("shared")
	require.True(t, ok, "删除技能 a 不能误删技能 b 的同名工具")
	assert.NotNil(t, tool.Handler)
}

func TestGetSkillReturnsCopy(t *testing.T) {
	svc := New()
	require.NoError(t, svc.RegisterSkill(AISkill{
		Name:  "a",
		Tools: []AITool{{Name: "t", Description: "orig"}},
	}))
	sk, ok := svc.GetSkill("a")
	require.True(t, ok)
	sk.Description = "mutated"
	sk.Tools[0].Description = "mutated"

	again, ok := svc.GetSkill("a")
	require.True(t, ok)
	assert.NotEqual(t, "mutated", again.Description)
	assert.Equal(t, "orig", again.Tools[0].Description)
}

func TestGetAllSkillsAndToolsReturnCopies(t *testing.T) {
	svc := New()
	require.NoError(t, svc.RegisterSkill(AISkill{
		Name:  "a",
		Tools: []AITool{{Name: "t", Parameters: map[string]any{"type": "object"}}},
	}))

	skills := svc.GetAllSkills()
	require.Len(t, skills, 1)
	skills[0].Tools[0].Name = "mutated"

	tools := svc.GetAllTools()
	require.Len(t, tools, 1)
	assert.Equal(t, "t", tools[0].Name)

	all := svc.GetAllSkills()
	assert.Equal(t, "t", all[0].Tools[0].Name)
}

func TestUsageSummaryRanges(t *testing.T) {
	svc := New()
	svc.RecordUsage("bot1", "inst1", 10, 5, 0.5)
	svc.RecordUsage("bot2", "inst2", 1, 1, 0.1)

	sum := svc.GetUsageSummary("today", "")
	assert.Equal(t, 2, sum.TotalCalls)
	assert.Equal(t, 11, sum.TotalPromptTokens)
	assert.Equal(t, 6, sum.TotalCompletionTokens)
	assert.Equal(t, 1, sum.ByBot["bot1"])
	assert.Equal(t, 1, sum.ByInstance["inst2"])

	filtered := svc.GetUsageSummary("today", "bot1")
	assert.Equal(t, 1, filtered.TotalCalls)
	assert.Equal(t, 10, filtered.TotalPromptTokens)

	// 空 rangeKey 归一化为 today。
	assert.Equal(t, "today", svc.GetUsageSummary("", "").Range)
}

func TestUsageStoreIsBounded(t *testing.T) {
	svc := New()
	for i := 0; i < maxUsageEntries+50; i++ {
		svc.RecordUsage("bot", "inst", 1, 1, 0)
	}
	svc.usage.mu.Lock()
	n := len(svc.usage.entries)
	svc.usage.mu.Unlock()
	assert.LessOrEqual(t, n, maxUsageEntries)
}

func TestTruncateKeepsUTF8(t *testing.T) {
	got := truncate("你好世界", 2)
	assert.Equal(t, "你好...", got)
	assert.False(t, strings.Contains(got, "\uFFFD"))
}

func TestListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2"}]}`))
	}))
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	ids, err := svc.ListModels(context.Background(), inst)
	require.NoError(t, err)
	assert.Equal(t, []string{"m1", "m2"}, ids)
}

func TestListModelsPropagatesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("nope"))
	}))
	defer srv.Close()

	svc, inst := newTestService(t, srv.URL)
	_, err := svc.ListModels(context.Background(), inst)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
}

func TestListModelsRejectsNilInputs(t *testing.T) {
	svc := New()
	_, err := svc.ListModels(context.Background(), nil)
	require.Error(t, err)
	inst, err := svc.CreateInstance("a", "p", "m", "", "")
	require.NoError(t, err)
	_, err = svc.ListModels(nil, inst)
	require.Error(t, err)
}

func TestPromptRegistry(t *testing.T) {
	inst := &Instance{ID: "x"}
	inst.RegisterPrompt("greet", "hello")
	got, ok := inst.GetPrompt("greet")
	require.True(t, ok)
	assert.Equal(t, "hello", got)

	all := inst.GetAllPrompts()
	all["greet"] = "mutated"
	again, _ := inst.GetPrompt("greet")
	assert.Equal(t, "hello", again)

	inst.RemovePrompt("greet")
	_, ok = inst.GetPrompt("greet")
	assert.False(t, ok)
}

func TestZeroValueServiceIsUsable(t *testing.T) {
	var svc Service
	_, err := svc.CreateInstance("a", "p", "m", "", "")
	require.NoError(t, err)
	svc.RecordUsage("bot", "a", 1, 1, 0)
	sum := svc.GetUsageSummary("today", "")
	assert.Equal(t, 1, sum.TotalCalls)
}

func TestConcurrentInstanceAccess(t *testing.T) {
	svc := New()
	_, err := svc.CreateInstance("a", "p", "m", "", "")
	require.NoError(t, err)
	inst, _ := svc.GetInstance("a")

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			svc.RegisterSkill(AISkill{Name: "s", Tools: []AITool{{Name: "t"}}})
			svc.GetAllTools()
			svc.GetAllSkills()
		}()
		go func() {
			defer wg.Done()
			inst.RegisterPrompt("p", "v")
			inst.GetAllPrompts()
		}()
	}
	wg.Wait()
}

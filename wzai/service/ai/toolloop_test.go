package serviceai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toolLoopToolCall 生成一条"模型请求调用工具"的响应体。
func toolLoopToolCall(id, name string) string {
	return fmt.Sprintf(
		`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":%q,"arguments":"{}"}}]}}]}`,
		id, name)
}

// TestToolLoopStopsAtMaxIterations 确认：模型一直要求调用工具时，工具循环
// 必须在配置的最大轮数处停下，并且明确告知调用方结果被截断。
func TestToolLoopStopsAtMaxIterations(t *testing.T) {
	cases := []struct {
		name    string
		maxIter int
	}{
		{name: "上限为 1", maxIter: 1},
		{name: "上限为 3", maxIter: 3},
		{name: "上限为 5", maxIter: 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 模型永远只回工具调用，绝不自己收尾。
			var rounds int32
			prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
				n := atomic.AddInt32(&rounds, 1)
				_, _ = w.Write([]byte(toolLoopToolCall(fmt.Sprintf("call-%d", n), "loop")))
			}}
			srv := httptest.NewServer(prov)
			defer srv.Close()

			svc, inst := newTestService(t, srv.URL)
			var calls int32
			require.NoError(t, svc.RegisterSkill(AISkill{
				Name: "loop",
				Tools: []AITool{{
					Name: "loop",
					Handler: func(ctx context.Context, args map[string]any, ev any) (string, error) {
						atomic.AddInt32(&calls, 1)
						return "again", nil
					},
				}},
			}))

			resp, err := svc.Complete(context.Background(), inst, CompleteOptions{
				Messages: []ChatMessage{{Role: "user", Content: "go"}},
				MaxIter:  tc.maxIter,
				Tools:    []AITool{{Name: "loop"}},
			})

			// 结果被截断必须以明确错误告知调用方，不能静默返回半截结果。
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrToolLoopLimit),
				"必须返回 ErrToolLoopLimit，实际得到 %v", err)
			assert.Contains(t, err.Error(), fmt.Sprintf("%d", tc.maxIter),
				"错误信息里应写明实际轮数上限")

			// 工具调用次数必须正好等于上限：既不能提前退出，也不能超出。
			assert.Equal(t, int32(tc.maxIter), atomic.LoadInt32(&calls),
				"工具调用次数必须正好等于轮数上限")
			// 对模型的请求次数同样受限，证明循环确实停下来了。
			assert.Equal(t, int32(tc.maxIter), atomic.LoadInt32(&rounds),
				"对模型的请求次数必须正好等于轮数上限")

			// 截断时仍返回已拿到的响应，方便调用方查看进展。
			if assert.NotNil(t, resp) {
				assert.NotEmpty(t, resp.ToolCalls, "截断时应保留尚未被模型消化的工具调用")
			}
		})
	}
}

// TestToolLoopHandlesToolErrorWithoutLooping 确认：工具返回错误时，错误会
// 回喂给模型，且循环是有界的（不会无限打转）。
func TestToolLoopHandlesToolErrorWithoutLooping(t *testing.T) {
	cases := []struct {
		name string
		// modelAlwaysCalls 为 true 表示模型收到错误后仍坚持要工具。
		modelAlwaysCalls bool
		// wantCalls 是期望的工具调用次数上限。
		wantCalls int32
		// wantLimitErr 表示是否应因轮数用尽而报错。
		wantLimitErr bool
	}{
		{name: "模型收到错误后收手", modelAlwaysCalls: false, wantCalls: 1, wantLimitErr: false},
		{name: "模型收到错误后仍要工具", modelAlwaysCalls: true, wantCalls: 3, wantLimitErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rounds int32
			prov := &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
				n := atomic.AddInt32(&rounds, 1)
				if n == 1 || tc.modelAlwaysCalls {
					_, _ = w.Write([]byte(toolLoopToolCall(fmt.Sprintf("call-%d", n), "boom")))
					return
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"}}]}`))
			}}
			srv := httptest.NewServer(prov)
			defer srv.Close()

			svc, inst := newTestService(t, srv.URL)
			var calls int32
			require.NoError(t, svc.RegisterSkill(AISkill{
				Name: "demo",
				Tools: []AITool{{
					Name: "boom",
					Handler: func(ctx context.Context, args map[string]any, ev any) (string, error) {
						atomic.AddInt32(&calls, 1)
						return "", errors.New("kaboom")
					},
				}},
			}))

			resp, err := svc.Complete(context.Background(), inst, CompleteOptions{
				Messages: []ChatMessage{{Role: "user", Content: "go"}},
				MaxIter:  3,
				Tools:    []AITool{{Name: "boom"}},
			})

			// 工具调用次数必须是有界的。
			assert.LessOrEqual(t, atomic.LoadInt32(&calls), tc.wantCalls,
				"工具调用次数必须有界，不能无限打转")
			assert.Equal(t, tc.wantCalls, atomic.LoadInt32(&calls),
				"工具调用次数应与预期一致")

			if tc.wantLimitErr {
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrToolLoopLimit),
					"模型一直要工具时必须返回 ErrToolLoopLimit，实际得到 %v", err)
			} else {
				require.NoError(t, err, "模型收手后不应报错")
			}
			require.NotNil(t, resp)

			// 失败必须体现在最终结果里，不能被静默吞掉。
			require.NotEmpty(t, resp.ToolErrors, "最终结果必须带上工具失败信息")
			assert.Contains(t, strings.Join(resp.ToolErrors, "; "), "kaboom",
				"工具失败原因必须出现在最终结果里")

			// 失败信息必须回喂给模型：第二次请求里应带 tool 消息。
			body := prov.lastRequest(t)
			msgs, ok := body["messages"].([]any)
			require.True(t, ok)
			var sawToolMsg bool
			for _, mm := range msgs {
				msg, ok := mm.(map[string]any)
				if !ok {
					continue
				}
				if msg["role"] == "tool" {
					sawToolMsg = true
					content, _ := msg["content"].(string)
					assert.Contains(t, content, "kaboom",
						"工具错误必须以 tool 消息回喂给模型")
				}
			}
			assert.True(t, sawToolMsg, "必须把工具结果作为 tool 消息回喂给模型")
		})
	}
}

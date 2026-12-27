package tools

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingInvoker 记录 tool_call 真正派发过什么。
type recordingInvoker struct {
	mu    sync.Mutex
	calls []deferredCall
}

type deferredCall struct {
	name string
	args map[string]any
}

func (r *recordingInvoker) InvokeDeferredTool(_ context.Context, name string, args map[string]any) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, deferredCall{name: name, args: args})
	return "deferred-ok"
}

func (r *recordingInvoker) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func deferredValidationSpec() Spec {
	return Spec{
		Name:        "weather",
		Description: "查询天气",
		Visibility:  VisibilityDeferred,
		Stage:       StageAction,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"city":   map[string]any{"type": "string"},
				"days":   map[string]any{"type": "integer", "minimum": 1, "maximum": 7},
				"mode":   map[string]any{"type": "string", "enum": []any{"brief", "detailed"}},
				"filter": map[string]any{"type": "string", "nullable": true},
			},
			"required": []string{"city"},
		},
	}
}

func newToolCallFixture(t *testing.T) (*RuntimeContext, *recordingInvoker) {
	t.Helper()
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(deferredValidationSpec()))
	invoker := &recordingInvoker{}
	return &RuntimeContext{
		SessionID:           "tool-call-validation",
		ToolRegistry:        registry,
		DeferredToolInvoker: invoker,
	}, invoker
}

// TestToolCallValidatesRequiredArgumentBeforeDispatch 验证缺参不派发且错误可修正。
func TestToolCallValidatesRequiredArgumentBeforeDispatch(t *testing.T) {
	ctx, invoker := newToolCallFixture(t)

	result := HandleToolCall(ctx, Invocation{Arguments: map[string]any{
		"name": "weather",
	}})

	require.False(t, result.Success)
	assert.Contains(t, result.ErrorMessage, "参数校验失败")
	assert.Contains(t, result.ErrorMessage, "缺少必填参数: city")
	assert.Contains(t, result.ErrorMessage, "工具没有被调用")
	assert.Equal(t, 0, invoker.callCount())
}

// TestToolCallValidatesTypesAndConstraints 验证错型/enum/边界都在派发前拦截。
func TestToolCallValidatesTypesAndConstraints(t *testing.T) {
	ctx, invoker := newToolCallFixture(t)
	cases := []struct {
		name       string
		arguments  map[string]any
		contains   []string
		notContain []string
	}{
		{
			name:      "city 不是 string",
			arguments: map[string]any{"city": 123},
			contains:  []string{"city 应为 string"},
		},
		{
			name:      "days 是浮点而非整数",
			arguments: map[string]any{"city": "北京", "days": 1.5},
			contains:  []string{"days 应为 integer"},
		},
		{
			name:      "days 超出 maximum",
			arguments: map[string]any{"city": "北京", "days": float64(8)},
			contains:  []string{"days 不能大于 7"},
		},
		{
			name:      "mode 不在 enum",
			arguments: map[string]any{"city": "北京", "mode": "verbose"},
			contains:  []string{"mode 必须是 enum 中的一个值"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := invoker.callCount()
			result := HandleToolCall(ctx, Invocation{Arguments: map[string]any{
				"name":      "weather",
				"arguments": tc.arguments,
			}})
			require.False(t, result.Success)
			assert.Equal(t, invoker.callCount(), before, "校验失败时不得派发真实工具")
			for _, text := range tc.contains {
				assert.Contains(t, result.ErrorMessage, text)
			}
		})
	}
}

// TestToolCallAcceptsValidAndNullableArguments 验证正常调用、整数 JSON number 和 nullable。
func TestToolCallAcceptsValidAndNullableArguments(t *testing.T) {
	ctx, invoker := newToolCallFixture(t)

	result := HandleToolCall(ctx, Invocation{Arguments: map[string]any{
		"name": "weather",
		"arguments": map[string]any{
			"city":   "北京",
			"days":   float64(3),
			"mode":   "detailed",
			"filter": nil,
		},
	}})

	require.True(t, result.Success)
	assert.Equal(t, "deferred-ok", result.Content)
	assert.Equal(t, 1, invoker.callCount())
	assert.Equal(t, "weather", invoker.calls[0].name)
	assert.Equal(t, "北京", invoker.calls[0].args["city"])
}

// TestToolCallRejectsUnknownPropertiesOnlyWhenSchemaSaysSo 验证 additionalProperties=false。
func TestToolCallRejectsUnknownPropertiesOnlyWhenSchemaSaysSo(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(Spec{
		Name:       "strict",
		Visibility: VisibilityDeferred,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"allowed": map[string]any{"type": "string"},
			},
			"additionalProperties": false,
		},
	}))
	invoker := &recordingInvoker{}
	ctx := &RuntimeContext{ToolRegistry: registry, DeferredToolInvoker: invoker}

	result := HandleToolCall(ctx, Invocation{Arguments: map[string]any{
		"name": "strict",
		"arguments": map[string]any{
			"allowed": "ok",
			"evil":    "injected",
		},
	}})
	require.False(t, result.Success)
	assert.Contains(t, result.ErrorMessage, `未知参数 "evil"`)
	assert.Equal(t, 0, invoker.callCount())

	// 宽松 schema 不应误伤扩展字段。
	require.NoError(t, registry.Register(Spec{
		Name:       "loose",
		Visibility: VisibilityDeferred,
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"allowed": map[string]any{"type": "string"}},
		},
	}))
	result = HandleToolCall(ctx, Invocation{Arguments: map[string]any{
		"name": "loose",
		"arguments": map[string]any{
			"allowed": "ok",
			"extra":   " tolerated",
		},
	}})
	require.True(t, result.Success)
	assert.Equal(t, 1, invoker.callCount())
}

// TestToolCallNestedSchemaValidation 验证数组 items 和嵌套 required。
func TestToolCallNestedSchemaValidation(t *testing.T) {
	registry := NewToolRegistry()
	require.NoError(t, registry.Register(Spec{
		Name:       "batch",
		Visibility: VisibilityDeferred,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id": map[string]any{"type": "string"},
						},
						"required": []string{"id"},
					},
				},
			},
		},
	}))
	invoker := &recordingInvoker{}
	ctx := &RuntimeContext{ToolRegistry: registry, DeferredToolInvoker: invoker}

	result := HandleToolCall(ctx, Invocation{Arguments: map[string]any{
		"name": "batch",
		"arguments": map[string]any{
			"items": []any{
				map[string]any{"id": "ok"},
				map[string]any{"note": "missing id"},
			},
		},
	}})
	require.False(t, result.Success)
	assert.Contains(t, result.ErrorMessage, "arguments.items[1] 缺少必填参数: id")
	assert.Equal(t, 0, invoker.callCount())
}

// TestToolCallValidationFailsOpenForExternalRef 验证外部 $ref 不拦截，不隐式取 schema。
func TestToolCallValidationFailsOpenForExternalRef(t *testing.T) {
	registry := NewToolRegistry()
	// 外链 schema 可能连属性 type 都缺失；直接放入目录，
	// 钉住“运行时校验器不得把它变成拒绝调用”。
	registry.specs["external"] = Spec{
		Name:       "external",
		Visibility: VisibilityDeferred,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"payload": map[string]any{"$ref": "https://example.com/schema.json"},
			},
			"required": []string{"payload"},
		},
	}
	registry.order = append(registry.order, "external")
	invoker := &recordingInvoker{}
	ctx := &RuntimeContext{ToolRegistry: registry, DeferredToolInvoker: invoker}

	result := HandleToolCall(ctx, Invocation{Arguments: map[string]any{
		"name":      "external",
		"arguments": map[string]any{"payload": 123},
	}})
	require.True(t, result.Success)
	assert.Equal(t, 1, invoker.callCount())
}

// TestValidateDeferredCallArgumentsMatrix 直接钉住校验函数的边界。
func TestValidateDeferredCallArgumentsMatrix(t *testing.T) {
	spec := deferredValidationSpec()
	cases := []struct {
		name      string
		arguments map[string]any
		wantErr   string
	}{
		{name: "nil 等价空对象", arguments: nil, wantErr: "缺少必填参数: city"},
		{name: "nullable 可为 nil", arguments: map[string]any{"city": "x", "filter": nil}, wantErr: ""},
		{name: "integer 接受 JSON number", arguments: map[string]any{"city": "x", "days": float64(2)}, wantErr: ""},
		{name: "integer 拒绝非整型", arguments: map[string]any{"city": "x", "days": 1.5}, wantErr: "days 应为 integer"},
		{name: "unknown 不额外拦", arguments: map[string]any{"city": "x", "extra": true}, wantErr: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDeferredCallArguments(spec, tc.arguments)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

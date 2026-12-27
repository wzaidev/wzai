package tools

// deferred tools 注册表的**并发安全**与**声明校验**测试。
//
// 两条保证：
//   - **并发安全**：并发 Register / Unregister 与 List / Search 并行时
//     无数据竞争（-race 实测），且并发注册的工具在目录里**恰好出现一次**
//     （不重复、不丢失）；
//   - **非法声明被拒绝**：空名字、参数缺 type、parameters 不是 object
//     之类的声明必须被拒绝并给出清晰错误，且**不得进入目录**。

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registryTestSpec 构造一个合法的 deferred 工具声明。
func registryTestSpec(name string) Spec {
	return Spec{
		Name:        name,
		Description: "测试用 deferred 工具 " + name,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "查询词"},
			},
			"required": []string{"query"},
		},
		Stage:      StageAction,
		Visibility: VisibilityDeferred,
	}
}

// registryCountByName 统计目录里每个名字出现的次数。
func registryCountByName(specs []Spec) map[string]int {
	out := make(map[string]int, len(specs))
	for _, spec := range specs {
		out[spec.Name]++
	}
	return out
}

// TestToolRegistrationIsThreadSafe 验证注册与列目录并发安全、且不重复不丢失。
func TestToolRegistrationIsThreadSafe(t *testing.T) {
	registry := NewToolRegistry()

	const (
		workers    = 8
		perWorker  = 25
		totalTools = workers * perWorker
	)

	var wg sync.WaitGroup

	// 并发注册：每个 worker 注册自己的一段工具名。
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				name := fmt.Sprintf("tool-w%d-%02d", worker, i)
				require.NoError(t, registry.Register(registryTestSpec(name)))
			}
		}(w)
	}

	// 并发列目录 / 搜索：模拟 tool_search 与目录刷新同时进行。
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				list := registry.List()
				for _, spec := range list {
					// 读到的每一条都必须是完整合法的声明。
					assert.NoError(t, ValidateSpec(spec), "列目录时读到非法声明: %+v", spec)
				}
				_ = registry.Search("tool-w0", 10)
				_ = registry.Len()
			}
		}()
	}

	wg.Wait()

	// 所有并发注册都必须**恰好出现一次**（不重复、不丢失）。
	list := registry.List()
	counts := registryCountByName(list)
	assert.Len(t, counts, totalTools, "目录里应恰好有 %d 个不同的工具", totalTools)
	for name, count := range counts {
		assert.Equal(t, 1, count, "工具 %s 在目录里出现了 %d 次（应恰好 1 次）", name, count)
	}
	assert.Equal(t, totalTools, registry.Len(), "Len 应等于实际注册数")

	// 抽查：每个 worker 的工具都能被 Get 找到，且声明完整。
	for w := 0; w < workers; w++ {
		name := fmt.Sprintf("tool-w%d-%02d", w, 0)
		spec, ok := registry.Get(name)
		require.True(t, ok, "工具 %s 应能查到", name)
		assert.Equal(t, name, spec.Name)
		assert.NoError(t, ValidateSpec(spec))
	}
}

// TestToolSchemaRejectsInvalidDefinition 验证非法工具声明被拒绝且不入目录。
func TestToolSchemaRejectsInvalidDefinition(t *testing.T) {
	valid := registryTestSpec("valid_tool")

	cases := []struct {
		name string
		spec Spec
		// wantErrContains 是错误信息里应出现的关键片段。
		wantErrContains string
	}{
		{
			name:            "空名称",
			spec:            Spec{Name: "", Description: "没有名字"},
			wantErrContains: "name",
		},
		{
			name:            "只有空白字符的名称",
			spec:            Spec{Name: "   ", Description: "空白名字"},
			wantErrContains: "name",
		},
		{
			name: "参数 schema 缺少 type",
			spec: Spec{
				Name:       "no_type",
				Parameters: map[string]any{"properties": map[string]any{}},
			},
			wantErrContains: "type",
		},
		{
			name: "参数 schema 的 type 不是 object",
			spec: Spec{
				Name:       "not_object",
				Parameters: map[string]any{"type": "array"},
			},
			wantErrContains: "object",
		},
		{
			name: "参数 schema 的 type 为空字符串",
			spec: Spec{
				Name:       "empty_type",
				Parameters: map[string]any{"type": "  "},
			},
			wantErrContains: "type",
		},
		{
			name: "某个参数缺少 type",
			spec: Spec{
				Name: "param_no_type",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"good": map[string]any{"type": "string"},
						"bad":  map[string]any{"description": "没有 type"},
					},
				},
			},
			wantErrContains: "bad",
		},
		{
			name: "properties 不是对象",
			spec: Spec{
				Name: "bad_props",
				Parameters: map[string]any{
					"type":       "object",
					"properties": []string{"不是对象"},
				},
			},
			wantErrContains: "properties",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewToolRegistry()

			err := registry.Register(tc.spec)
			require.Error(t, err, "非法声明必须被拒绝")
			assert.Contains(t, err.Error(), tc.wantErrContains,
				"错误信息应指明问题所在，实际: %v", err)

			// 关键：**不得**进入目录（fail closed）。
			assert.Equal(t, 0, registry.Len(), "非法声明不得被注册")
			assert.Empty(t, registry.List(), "非法声明不得出现在目录里")

			// 合法声明仍然可以正常注册（校验没有误伤）。
			require.NoError(t, registry.Register(valid))
			assert.Equal(t, 1, registry.Len(), "合法声明应能注册")
		})
	}

	t.Run("合法声明被接受", func(t *testing.T) {
		registry := NewToolRegistry()

		// 无参数的工具是合法的（parameters 整体缺省）。
		require.NoError(t, registry.Register(Spec{Name: "no_params", Description: "无参数工具"}))
		// object 但没有 properties 也是合法的。
		require.NoError(t, registry.Register(Spec{
			Name:       "empty_props",
			Parameters: map[string]any{"type": "object"},
		}))
		// 完整合法的声明。
		require.NoError(t, registry.Register(valid))
		assert.Equal(t, 3, registry.Len())
	})

	t.Run("同名注册是替换而不是重复", func(t *testing.T) {
		registry := NewToolRegistry()
		require.NoError(t, registry.Register(registryTestSpec("dup")))
		updated := registryTestSpec("dup")
		updated.Description = "改过的描述"
		require.NoError(t, registry.Register(updated))

		assert.Equal(t, 1, registry.Len(), "同名注册不应产生重复项")
		spec, ok := registry.Get("dup")
		require.True(t, ok)
		assert.Equal(t, "改过的描述", spec.Description, "同名注册应是替换")
	})
}

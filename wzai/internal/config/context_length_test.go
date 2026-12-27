package config

// 模型上下文窗口（context_length）配置的单元测试。
//
// 作用：填了 context_length，上下文压缩就按 **token 占用**触发（Hermes 的做法）；
// 没填则回退到按消息条数触发。所以这两个读取函数必须正确。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestContextLengthForTask 验证取候选模型里最大的窗口。
func TestContextLengthForTask(t *testing.T) {
	cfg := &ModelConfig{
		Models: []ModelInfo{
			{Name: "small", ContextLength: 32000},
			{Name: "big", ContextLength: 200000},
			{Name: "unknown"},
		},
		ModelTaskConfig: ModelTaskConfig{
			Planner: TaskConfig{ModelList: []string{"small", "big", "unknown"}},
		},
	}
	// 取最大：压缩阈值按最宽的模型算，否则会在能力更强的模型上过早触发。
	assert.Equal(t, 200000, cfg.ContextLengthForTask("planner"))
}

// TestContextLengthForTaskNoConfig 验证未配置时返回 0（触发回退路径）。
func TestContextLengthForTaskNoConfig(t *testing.T) {
	cfg := &ModelConfig{
		Models: []ModelInfo{{Name: "m"}},
	}
	assert.Equal(t, 0, cfg.ContextLengthForTask("planner"))
}

// TestMaxOutputTokensForTask 验证取候选模型里最小的 max_tokens（保守预留）。
func TestMaxOutputTokensForTask(t *testing.T) {
	big := 32768
	small := 4096
	cfg := &ModelConfig{
		Models: []ModelInfo{
			{Name: "a", MaxTokens: &big},
			{Name: "b", MaxTokens: &small},
			{Name: "c"},
		},
		ModelTaskConfig: ModelTaskConfig{
			Planner: TaskConfig{ModelList: []string{"a", "b", "c"}},
		},
	}
	assert.Equal(t, small, cfg.MaxOutputTokensForTask("planner"))
}

// TestDefaultModelConfigHasContextLength 验证默认配置带了 context_length。
//
// 这是让 token 触发压缩真正可达的关键——默认模型不填窗口的话，
// 压缩只能回退到按条数触发。
func TestDefaultModelConfigHasContextLength(t *testing.T) {
	cfg := DefaultModelConfig()
	require.NotEmpty(t, cfg.Models)
	found := false
	for _, m := range cfg.Models {
		if m.ContextLength > 0 {
			found = true
		}
	}
	assert.True(t, found, "默认模型配置应至少有一个模型声明 context_length")
}

// TestContextLengthRoundTrip 验证 context_length 能正确落盘/读回。
func TestContextLengthRoundTrip(t *testing.T) {
	dir := t.TempDir()
	modelPath := dir + "/model_config.toml"
	cfg := DefaultModelConfig()
	cfg.Models[0].ContextLength = 99999
	require.NoError(t, writeTOML(modelPath, cfg))

	got, err := loadModelConfig(modelPath)
	require.NoError(t, err)
	require.NotEmpty(t, got.Models)
	assert.Equal(t, 99999, got.Models[0].ContextLength)
}

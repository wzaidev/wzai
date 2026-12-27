package llmservice

// llm 服务层的单元测试（llmservice.go）。

import (
	"testing"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// TestCalculateCostCountsCacheOnce 验证缓存命中的 token 只被计费一次。
//
// llm.Usage.PromptTokens 已经包含缓存命中的部分（各 provider 适配层统一按
// CacheMissTokens = PromptTokens - CacheHitTokens 计算未命中量）。
// 旧实现按「全部 prompt 按原价 + 缓存再按缓存价加一次」，等于把缓存 token
// 收了两遍费。
func TestCalculateCostCountsCacheOnce(t *testing.T) {
	model := config.ModelInfo{
		Name: "cached", ModelIdentifier: "cached-v1",
		PriceIn: 10.0, PriceOut: 20.0, CachePriceIn: 1.0,
	}
	usage := llm.Usage{
		PromptTokens:     1_000_000,
		CompletionTokens: 0,
		CacheHitTokens:   500_000,
	}
	// 命中 50 万（缓存价 1 美元/M）+ 未命中 50 万（原价 10 美元/M）= 5.5 美元。
	got := calculateCost(model, usage)
	if got < 5.49 || got > 5.51 {
		t.Fatalf("缓存重复计费: %v（期望 5.5）", got)
	}
}

// TestCalculateCostNoCachePrice 验证没配缓存价时缓存 token 按原价算。
func TestCalculateCostNoCachePrice(t *testing.T) {
	model := config.ModelInfo{Name: "nocache", PriceIn: 10.0, PriceOut: 20.0}
	usage := llm.Usage{PromptTokens: 1_000_000, CacheHitTokens: 500_000}
	got := calculateCost(model, usage)
	if got < 9.99 || got > 10.01 {
		t.Fatalf("未配缓存价时应按原价计: %v（期望 10）", got)
	}
}

// TestCalculateCostCompletion 验证输出 token 按输出价计费。
func TestCalculateCostCompletion(t *testing.T) {
	model := config.ModelInfo{Name: "m", PriceIn: 10.0, PriceOut: 20.0}
	usage := llm.Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000}
	got := calculateCost(model, usage)
	if got < 29.99 || got > 30.01 {
		t.Fatalf("输出计费错误: %v（期望 30）", got)
	}
}

// TestCalculateCostClampsCacheTokens 验证脏数据（缓存数大于 prompt 数）不会算出负成本。
func TestCalculateCostClampsCacheTokens(t *testing.T) {
	model := config.ModelInfo{Name: "m", PriceIn: 10.0, PriceOut: 20.0, CachePriceIn: 1.0}
	usage := llm.Usage{PromptTokens: 100, CacheHitTokens: 999}
	got := calculateCost(model, usage)
	if got < 0 {
		t.Fatalf("成本不应为负: %v", got)
	}
	if got > 0.0011 {
		t.Fatalf("缓存数应被夹到 prompt，成本应为 0.001: %v", got)
	}
}

package config

// 辅助任务（auxiliary）配置的单元测试。
//
// 核心主张：辅助活（压缩摘要、审批分类、标题生成、自我复盘……）
// 默认落在**便宜**的模型档位上，而不是主对话的贵模型——这是省钱的入口。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDefaultAuxiliarySlotsAreCheap 验证默认档位都是便宜档位。
func TestDefaultAuxiliarySlotsAreCheap(t *testing.T) {
	slots := DefaultAuxiliarySlots()
	require.NotEmpty(t, slots)

	byTask := make(map[AuxiliaryTask]string, len(slots))
	for _, s := range slots {
		byTask[s.Task] = s.Slot
	}

	// 压缩摘要 / 记忆整理 / 自我复盘 → utils（便宜）。
	assert.Equal(t, "utils", byTask[AuxiliarySelfReview])
	assert.Equal(t, "memory", byTask[AuxiliaryCompression])
	assert.Equal(t, "memory", byTask[AuxiliaryMemory])
	// 审批分类 / 标题生成 → fast_model（最便宜）。
	assert.Equal(t, "fast_model", byTask[AuxiliaryApproval])
	assert.Equal(t, "fast_model", byTask[AuxiliaryTitle])
	// 用户主动复盘 → planner（值得用好模型）。
	assert.Equal(t, "planner", byTask[AuxiliaryReview])

	// 除用户主动复盘外，其余辅助任务都不该用 planner。
	for task, slot := range byTask {
		if task == AuxiliaryReview {
			continue
		}
		assert.NotEqual(t, "planner", slot, "辅助任务 %s 不该默认用 planner", task)
	}
}

// TestSlotForUsesExplicitConfig 验证显式配置优先。
func TestSlotForUsesExplicitConfig(t *testing.T) {
	aux := &AuxiliaryConfig{
		Enabled:    true,
		Memory:     "fast_model",
		Review:     "utils",
		SelfReview: "learner",
	}
	assert.Equal(t, "fast_model", aux.SlotFor(AuxiliaryMemory))
	assert.Equal(t, "utils", aux.SlotFor(AuxiliaryReview))
	assert.Equal(t, "learner", aux.SlotFor(AuxiliarySelfReview))
	// 未指定的走默认档位。
	assert.Equal(t, "fast_model", aux.SlotFor(AuxiliaryApproval))
	assert.Equal(t, "memory", aux.SlotFor(AuxiliaryCompression))
}

// TestSlotForNilSafe 验证 nil 安全。
func TestSlotForNilSafe(t *testing.T) {
	var aux *AuxiliaryConfig
	assert.Equal(t, "", aux.SlotFor(AuxiliaryMemory))
}

// TestDefaultAuxiliaryConfig 验证默认配置启用且有成本上限。
func TestDefaultAuxiliaryConfig(t *testing.T) {
	aux := DefaultAuxiliaryConfig()
	assert.True(t, aux.Enabled, "默认应启用辅助任务独立选档")
	assert.True(t, aux.FallbackToMain, "默认应允许退回主档位（保证可用性）")
	assert.Greater(t, aux.MaxCostRatio, float64(0), "默认应有成本上限")
	assert.LessOrEqual(t, aux.MaxCostRatio, float64(1), "成本上限不应超过 100%")
}

// TestAuxiliaryConfigInDefaultConfig 验证默认 Config 包含 auxiliary 段。
func TestAuxiliaryConfigInDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	assert.True(t, cfg.Auxiliary.Enabled, "默认 Config 应启用 auxiliary")
	assert.Equal(t, "utils", cfg.Auxiliary.SlotFor(AuxiliarySelfReview))
}

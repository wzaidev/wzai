package app

// 辅助任务档位应用的单元测试（auxiliary.go）。
//
// 核心主张：辅助活默认用便宜档位；配置可覆盖；找不到档位时的行为可预期。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// TestApplyAuxiliarySlotsDefaults 验证默认映射都落在便宜档位。
func TestApplyAuxiliarySlotsDefaults(t *testing.T) {
	mgr := llm.NewManager(&config.ModelConfig{})
	cfg := config.DefaultConfig()
	cfg.Auxiliary.Enabled = true

	slots := applyAuxiliarySlots(mgr, cfg)
	require.NotNil(t, slots)

	// 自我复盘 / 记忆 → utils 或 memory（便宜）。
	assert.Equal(t, "utils", slots[config.AuxiliarySelfReview])
	assert.Equal(t, "memory", slots[config.AuxiliaryMemory])
	// 审批分类 / 标题 → fast_model（最便宜）。
	assert.Equal(t, "fast_model", slots[config.AuxiliaryApproval])
	assert.Equal(t, "fast_model", slots[config.AuxiliaryTitle])
	// 用户主动复盘 → planner。
	assert.Equal(t, "planner", slots[config.AuxiliaryReview])
}

// TestApplyAuxiliarySlotsRespectsConfig 验证显式配置生效。
func TestApplyAuxiliarySlotsRespectsConfig(t *testing.T) {
	mgr := llm.NewManager(&config.ModelConfig{})
	cfg := config.DefaultConfig()
	cfg.Auxiliary.Enabled = true
	cfg.Auxiliary.Memory = "fast_model"
	cfg.Auxiliary.SelfReview = "learner"

	slots := applyAuxiliarySlots(mgr, cfg)
	assert.Equal(t, "fast_model", slots[config.AuxiliaryMemory])
	assert.Equal(t, "learner", slots[config.AuxiliarySelfReview])

	// LLM 管理器里也能查到。
	assert.Equal(t, "fast_model", mgr.AuxiliaryTaskSlot(config.AuxiliaryMemory, "memory"))
	assert.Equal(t, "learner", mgr.AuxiliaryTaskSlot(config.AuxiliarySelfReview, "utils"))
}

// TestApplyAuxiliarySlotsDisabled 验证未启用时不改映射。
func TestApplyAuxiliarySlotsDisabled(t *testing.T) {
	mgr := llm.NewManager(&config.ModelConfig{})
	cfg := config.DefaultConfig()
	cfg.Auxiliary.Enabled = false

	slots := applyAuxiliarySlots(mgr, cfg)
	assert.Nil(t, slots, "未启用时不应设置档位")
	// 管理器保持默认（调用方兜底）。
	assert.Equal(t, "memory", mgr.AuxiliaryTaskSlot(config.AuxiliaryMemory, "memory"))
}

// TestApplyAuxiliarySlotsNilSafe 验证 nil 安全。
func TestApplyAuxiliarySlotsNilSafe(t *testing.T) {
	assert.Nil(t, applyAuxiliarySlots(nil, config.DefaultConfig()))
	assert.Nil(t, applyAuxiliarySlots(llm.NewManager(&config.ModelConfig{}), nil))
}

// TestAuxiliarySlotFallsBackToMain 验证找不到档位时的兜底行为。
func TestAuxiliarySlotFallsBackToMain(t *testing.T) {
	mgr := llm.NewManager(&config.ModelConfig{})
	cfg := config.DefaultConfig()
	cfg.Auxiliary.Enabled = true
	cfg.Auxiliary.FallbackToMain = true
	// 把所有显式配置清空，只依赖默认。
	cfg.Auxiliary.Memory = ""

	slots := applyAuxiliarySlots(mgr, cfg)
	require.Contains(t, slots, config.AuxiliaryMemory)
	// 默认槽位存在，不会为空。
	assert.NotEmpty(t, slots[config.AuxiliaryMemory])
}

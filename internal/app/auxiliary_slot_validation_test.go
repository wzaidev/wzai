package app

// 辅助任务档位名校验的单元测试（auxiliary.go）。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// TestApplyAuxiliarySlotsFallsBackOnUnknownSlot 验证拼错的档位名会被发现并回退。
//
// 配置里把档位写成 "util"（少一个 s）时，如果不校验，这个无效档位会被原样
// 应用到管理器上，辅助任务只会在运行时以「找不到模型」的形式失败 ——
// 而配置文件看起来完全正常，很难排查。
func TestApplyAuxiliarySlotsFallsBackOnUnknownSlot(t *testing.T) {
	mgr := llm.NewManager(&config.ModelConfig{})
	cfg := config.DefaultConfig()
	cfg.Auxiliary.Enabled = true
	cfg.Auxiliary.Memory = "util" // 拼错

	slots := applyAuxiliarySlots(mgr, cfg)
	require.NotNil(t, slots)
	assert.NotEqual(t, "util", slots[config.AuxiliaryMemory], "无效档位不应被采用")
	assert.Equal(t, "memory", slots[config.AuxiliaryMemory], "应回退到默认档位")
}

// TestApplyAuxiliarySlotsKeepsValidSlot 验证合法档位名不受影响。
func TestApplyAuxiliarySlotsKeepsValidSlot(t *testing.T) {
	mgr := llm.NewManager(&config.ModelConfig{})
	cfg := config.DefaultConfig()
	cfg.Auxiliary.Enabled = true
	cfg.Auxiliary.Memory = "utils"

	slots := applyAuxiliarySlots(mgr, cfg)
	require.NotNil(t, slots)
	assert.Equal(t, "utils", slots[config.AuxiliaryMemory], "合法档位应原样保留")
}

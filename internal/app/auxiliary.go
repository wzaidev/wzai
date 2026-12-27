package app

// 本文件负责把 [auxiliary] 配置段应用到 LLM 管理器。
//
// 省钱的核心机制：主对话用最强最贵的模型（planner），但辅助活
// （上下文压缩摘要、记忆整理、审批风险分类、标题生成、自我复盘）
// 往往只需要便宜模型就够了。把它们分档是**最直接的费用杠杆**——
// 压缩摘要每次压缩都要调一次模型，如果它跟主对话用同一个贵模型，
// 长期成本会非常可观。
//
// 语义（对齐 Hermes 的 auxiliary.* 段）：
//   - provider/model 留空 = 继承主模型（本项目用“档位”表达同一件事）；
//   - 每个任务独立选档，互不影响；
//   - 找不到档位时按 fallback_to_main 决定是退回主档位还是不启用。

import (
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// auxLog 是辅助档位映射的日志器。
var auxLog = logger.Get("main.auxiliary")

// applyAuxiliarySlots 把辅助任务档位映射应用到 LLM 管理器。
//
// 返回实际生效的映射（便于日志与调试）。
func applyAuxiliarySlots(mgr *llm.Manager, cfg *config.Config) map[config.AuxiliaryTask]string {
	if mgr == nil || cfg == nil {
		return nil
	}
	aux := cfg.Auxiliary
	if !aux.Enabled {
		// 未启用：所有辅助任务都用调用方的默认档位（行为与旧版一致）。
		return nil
	}

	slots := make(map[config.AuxiliaryTask]string, 8)
	modelCfg := mgr.Config()
	for _, def := range config.DefaultAuxiliarySlots() {
		slot := aux.SlotFor(def.Task)
		if slot == "" {
			slot = def.Slot
		}
		// 档位名必须是 model_config 里真实存在的档位。
		// 否则拼错一个档位（比如把 "utils" 写成 "util"）时，
		// 辅助任务只会在运行时以「找不到模型」的形式失败，
		// 而配置看起来完全正常 —— 这里提前发现并回退。
		if slot != "" && modelCfg != nil {
			if _, ok := modelCfg.Task(slot); !ok {
				auxLog.Warnf("任务 %s 配置的档位 %q 不存在，回退到默认档位", def.Task, slot)
				slot = ""
				if def.Slot != "" {
					if _, ok := modelCfg.Task(def.Slot); ok {
						slot = def.Slot
					}
				}
			}
		}
		if slot == "" {
			// 没有档位且不允许退回主档位 → 该辅助能力不启用。
			if !aux.FallbackToMain {
				continue
			}
			slot = mainTaskSlot
		}
		slots[def.Task] = slot
	}
	mgr.SetAuxiliarySlots(slots)

	// 成本守卫：把 MaxCostRatio / BudgetUSD 变成**真正生效**的约束
	// （此前只是配置项，不起作用）。
	//
	// 守卫只作用于辅助任务——主对话的质量不能为了省钱而降级。
	guardCfg := llm.DefaultCostGuardConfig()
	guardCfg.MaxCostRatio = aux.MaxCostRatio
	guardCfg.BudgetUSD = aux.BudgetUSD
	guardCfg.CheapOnly = aux.CheapOnly
	if aux.BudgetWindowMinutes > 0 {
		guardCfg.Window = time.Duration(aux.BudgetWindowMinutes) * time.Minute
	}
	guard := llm.NewCostGuard(guardCfg)
	guard.SetMainTask(mainTaskSlot)
	mgr.SetCostGuard(guard)

	return slots
}

// mainTaskSlot 是主对话使用的模型档位（辅助任务找不到档位时的兜底）。
const mainTaskSlot = "planner"

package config

// 本文件定义“辅助任务（auxiliary task）”的配置面，对应 Hermes 的
// `auxiliary:` 配置段（hermes_cli/config_defaults.py 的 _aux 家族）。
//
// 为什么要单独配置：主 agent 的 planner 用的是最强模型（贵、慢）；
// 但很多活其实不需要强模型——
//   - 上下文压缩摘要：结构化提取，用便宜模型足够；
//   - 记忆查询改写：简单改写；
//   - 审批分类：判个危险等级；
//   - 标题生成：起个名字；
//   - 复盘/自我复盘：语义判断，需要中档模型。
//
// Hermes 的做法是每个辅助任务可以独立指定 provider/model，
// 并且可以在“主模型 → OpenRouter → 直连”之间自动降级。
// Go 版对齐的核心是：**每个辅助任务独立选模型 + 按任务分档的成本策略**。
//
// 配置示例（config/bot_config.toml）：
//
//	[auxiliary]
//	  enabled = true
//	  compression = "utils"      # 用哪个 model_task_config 档位
//	  memory = "utils"
//	  approval = "fast_model"
//	  review = "planner"
//	  self_review = "utils"
//	  title = "fast_model"

// AuxiliaryConfig 是辅助任务配置段。
type AuxiliaryConfig struct {
	// Enabled 为真时启用辅助任务的独立模型选择。
	//
	// 关闭时全部辅助任务都走各自的默认档位（行为与旧版一致）。
	Enabled bool `toml:"enabled"`
	// Compression 是上下文压缩摘要使用的模型档位。
	// 空表示用 "memory" 档位。
	Compression string `toml:"compression"`
	// Memory 是记忆召回/整理使用的模型档位。空表示 "memory"。
	Memory string `toml:"memory"`
	// Approval 是命令审批风险分类使用的模型档位。空表示 "fast_model"。
	Approval string `toml:"approval"`
	// Review 是用户主动复盘（.human review）使用的模型档位。空表示 "planner"。
	Review string `toml:"review"`
	// SelfReview 是回合后自我复盘使用的模型档位。空表示 "utils"。
	SelfReview string `toml:"self_review"`
	// Title 是标题生成使用的模型档位。空表示 "fast_model"。
	Title string `toml:"title"`
	// FallbackToMain 为真时，辅助任务找不到对应档位就退回主模型档位。
	// 关闭时找不到档位则该辅助能力直接不启用（更省钱的极端做法）。
	// 默认 true（保持可用性）。
	FallbackToMain bool `toml:"fallback_to_main"`
	// MaxCostRatio 是辅助任务单次成本相对主模型预算的上限比例。
	//
	// 0 表示不限制。这个上限是“省钱”的硬闸门：辅助任务不该比主对话还贵。
	MaxCostRatio float64 `toml:"max_cost_ratio"`
	// BudgetUSD 是每个辅助任务在窗口内的累计成本上限（美元）。0 表示不限制。
	//
	// 超过后该任务被熔断（直接报错，不再花钱），窗口结束后自动恢复。
	BudgetUSD float64 `toml:"budget_usd"`
	// BudgetWindowMinutes 是预算窗口（分钟）。默认 60。
	BudgetWindowMinutes int `toml:"budget_window_minutes"`
	// CheapOnly 为真时，辅助任务只能用不贵于基准模型的候选
	// （对齐 Hermes 的 auxiliary.free_only：后台流量绝不用更贵的通道）。
	CheapOnly bool `toml:"cheap_only"`
}

// DefaultAuxiliaryConfig 返回辅助任务配置的默认值。
//
// 默认**启用**独立选档，但每个任务都落在便宜的档位上——
// 这是省钱的默认姿态：辅助活不该用主对话的贵模型。
func DefaultAuxiliaryConfig() AuxiliaryConfig {
	return AuxiliaryConfig{
		Enabled:        true,
		FallbackToMain: true,
		// 辅助任务单次成本不超过主模型预算的 50%（0 表示不限制）。
		MaxCostRatio: 0.5,
		// 每个辅助任务每小时不超过 0.5 美元的累计成本（0 表示不限制）。
		BudgetUSD: 0.5,
		// 预算窗口 1 小时。
		BudgetWindowMinutes: 60,
	}
}

// AuxiliaryTask 是一个辅助任务的身份。
type AuxiliaryTask string

// 辅助任务常量。
const (
	// AuxiliaryCompression 是上下文压缩摘要。
	AuxiliaryCompression AuxiliaryTask = "compression"
	// AuxiliaryMemory 是记忆整理/召回改写。
	AuxiliaryMemory AuxiliaryTask = "memory"
	// AuxiliaryApproval 是命令审批风险分类。
	AuxiliaryApproval AuxiliaryTask = "approval"
	// AuxiliaryReview 是用户主动复盘。
	AuxiliaryReview AuxiliaryTask = "review"
	// AuxiliarySelfReview 是回合后自我复盘。
	AuxiliarySelfReview AuxiliaryTask = "self_review"
	// AuxiliaryTitle 是标题生成。
	AuxiliaryTitle AuxiliaryTask = "title"
)

// AuxiliaryTaskSlot 是辅助任务对应的 model_task_config 档位。
//
// 对齐 Hermes 的 auxiliary.* 段：每个任务独立选模型，
// 默认落在最便宜但够用的档位上。
type AuxiliaryTaskSlot struct {
	// Task 是任务标识。
	Task AuxiliaryTask
	// Slot 是 model_task_config 里的档位名。
	Slot string
	// Description 是用途说明（注释用）。
	Description string
}

// DefaultAuxiliarySlots 返回辅助任务的默认档位映射。
//
// 成本策略（省钱的核心）：
//   - 压缩/记忆/自我复盘 → utils（便宜、够用）；
//   - 审批分类 → fast_model（只是判危险等级）；
//   - 标题生成 → fast_model；
//   - 用户主动复盘 → planner（用户明确要求，值得用好模型）。
func DefaultAuxiliarySlots() []AuxiliaryTaskSlot {
	return []AuxiliaryTaskSlot{
		{AuxiliaryCompression, "memory", "上下文压缩摘要（结构化提取）"},
		{AuxiliaryMemory, "memory", "记忆整理与召回改写"},
		{AuxiliaryApproval, "fast_model", "命令审批风险分类"},
		{AuxiliaryReview, "planner", "用户主动复盘（值得用好模型）"},
		{AuxiliarySelfReview, "utils", "回合后自我复盘（语义判断）"},
		{AuxiliaryTitle, "fast_model", "标题生成"},
	}
}

// SlotFor 返回某个辅助任务配置的档位。
//
// 优先级：配置里显式指定 > 默认档位。
func (c *AuxiliaryConfig) SlotFor(task AuxiliaryTask) string {
	if c == nil {
		return ""
	}
	explicit := c.slotFromConfig(task)
	if explicit != "" {
		return explicit
	}
	for _, slot := range DefaultAuxiliarySlots() {
		if slot.Task == task {
			return slot.Slot
		}
	}
	return ""
}

// slotFromConfig 读取配置里显式指定的档位。
func (c *AuxiliaryConfig) slotFromConfig(task AuxiliaryTask) string {
	if c == nil {
		return ""
	}
	switch task {
	case AuxiliaryCompression:
		return c.Compression
	case AuxiliaryMemory:
		return c.Memory
	case AuxiliaryApproval:
		return c.Approval
	case AuxiliaryReview:
		return c.Review
	case AuxiliarySelfReview:
		return c.SelfReview
	case AuxiliaryTitle:
		return c.Title
	default:
		return ""
	}
}

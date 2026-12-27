package tools

// ToolSearchOptions 是 deferred 检索的运行时配置，对齐 Hermes ToolSearchConfig。
type ToolSearchOptions struct {
	// Enabled 对应 tools.tool_search.enabled：off 关闭整个 deferred 面；on/auto 打开。
	Enabled bool
	// SearchDefaultLimit 是模型未传 limit 时的返回条数。
	SearchDefaultLimit int
	// MaxSearchLimit 是模型传入 limit 的硬上限。
	MaxSearchLimit int
	// Listing 对应嵌入提示词的目录清单：auto/on/off。
	Listing string
	// ListingMaxTokens 是嵌入清单的 token 预算（约 4 字符/token）。
	ListingMaxTokens int
	// ThresholdPct 是上下文窗口中可用于目录嵌入的最大百分比。
	ThresholdPct float64
}

// ToolSearch 默认值：与 Hermes 的 auto / 5 / 25 / auto / 4000 一致。
func DefaultToolSearchOptions() ToolSearchOptions {
	return ToolSearchOptions{
		Enabled:            true,
		SearchDefaultLimit: 5,
		MaxSearchLimit:     25,
		Listing:            "auto",
		ListingMaxTokens:   4000,
		ThresholdPct:       5.0,
	}
}

// NormalizeToolSearchOptions 修剪配置错误，避免 typo 让 agent 不可用。
func NormalizeToolSearchOptions(options ToolSearchOptions) ToolSearchOptions {
	normalized := DefaultToolSearchOptions()
	normalized.Enabled = options.Enabled
	normalized.SearchDefaultLimit = clampInt(options.SearchDefaultLimit, 1, normalized.MaxSearchLimit)
	if options.MaxSearchLimit > 0 {
		normalized.MaxSearchLimit = clampInt(options.MaxSearchLimit, 1, 50)
		if normalized.SearchDefaultLimit > normalized.MaxSearchLimit {
			normalized.SearchDefaultLimit = normalized.MaxSearchLimit
		}
	}
	if normalized.SearchDefaultLimit < 1 {
		normalized.SearchDefaultLimit = 1
	}
	switch options.Listing {
	case "on", "off", "auto":
		normalized.Listing = options.Listing
	}
	normalized.ListingMaxTokens = clampInt(options.ListingMaxTokens, 200, 60000)
	normalized.ThresholdPct = options.ThresholdPct
	if normalized.ThresholdPct <= 0 || normalized.ThresholdPct > 100 {
		normalized.ThresholdPct = 5
	}
	return normalized
}

// ToolSearchListingTokenBudget 计算 listing 的 token 预算，对齐 Hermes：
// 已知 context_length 取 min(listing_max_tokens, context_length × threshold_pct%)；
// 未知 context_length 使用 10K 窗口估算。
func ToolSearchListingTokenBudget(listingMaxTokens int, thresholdPct float64, contextLength int) int {
	if listingMaxTokens < 0 {
		listingMaxTokens = 0
	}
	if thresholdPct < 0 {
		thresholdPct = 0
	}
	if thresholdPct > 100 {
		thresholdPct = 100
	}
	knownContext := contextLength
	if knownContext <= 0 {
		knownContext = 10000
	}
	pctBudget := int(float64(knownContext) * thresholdPct / 100)
	if pctBudget < 0 {
		pctBudget = 0
	}
	return minInt(listingMaxTokens, pctBudget)
}

func minInt(left, right int) int {
	if right < left {
		return right
	}
	return left
}

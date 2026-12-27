package maisaka

import (
	stdcontext "context"
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/maisaka/tools"
)

// toolSearchListingBlock 生成嵌入提示词的 deferred 工具目录。
//
// 对齐 Hermes 的 tools.tool_search.listing：off 只保留可检索桥接，
// auto/on 先尝试“名字+说明+参数”，超过 listing_max_tokens 预算后降级为
// 名字清单，再降级为数量提示。约 4 字符/token 与 Hermes 的估算口径一致。
func (rt *Runtime) toolSearchListingBlock() string {
	options := rt.toolSearchOptions
	if !options.Enabled || options.Listing == "off" {
		return ""
	}
	// 提示词构建与 toolOptions 一样刷新目录；off 时由调用方跳过。
	rt.syncDeferredCatalog(stdcontext.Background())
	rt.mu.RLock()
	registry := rt.toolRegistry
	rt.mu.RUnlock()
	if registry == nil {
		return ""
	}
	specs := registry.List()
	deferred := make([]tools.Spec, 0, len(specs))
	for _, spec := range specs {
		if tools.GetBuiltinToolVisibility(spec) == tools.VisibilityDeferred {
			deferred = append(deferred, spec)
		}
	}
	if len(deferred) == 0 {
		return ""
	}
	budget := tools.ToolSearchListingTokenBudget(options.ListingMaxTokens, options.ThresholdPct, rt.opts.ContextLength) * 4
	if budget <= 0 {
		return ""
	}

	full := buildFullToolSearchListing(deferred)
	if runeLen(full) <= budget {
		return full
	}
	names := buildNameToolSearchListing(deferred)
	if runeLen(names) <= budget {
		return names
	}
	return fmt.Sprintf("【deferred 工具目录】\n共 %d 个 deferred 工具。用 tool_search 检索，再用 tool_call 调用。",
		len(deferred))
}

func buildFullToolSearchListing(specs []tools.Spec) string {
	var b strings.Builder
	b.WriteString("【deferred 工具目录】\n")
	b.WriteString("以下工具默认不直接进工具定义块；需要时先调用 tool_search 确认，再用 tool_call 调用。\n")
	for _, spec := range specs {
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			continue
		}
		fmt.Fprintf(&b, "- %s", name)
		if desc := strings.TrimSpace(spec.Description); desc != "" {
			fmt.Fprintf(&b, " — %s", clipPromptDescription(desc, 80))
		}
		b.WriteString("\n")
		if params := tools.DescribeToolParameters(spec.Parameters); params != "" {
			fmt.Fprintf(&b, "  参数：%s\n", params)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func buildNameToolSearchListing(specs []tools.Spec) string {
	var b strings.Builder
	b.WriteString("【deferred 工具目录】\n")
	b.WriteString("以下工具可通过 tool_search 检索，再用 tool_call 调用（只列名字以符合预算）：\n")
	for _, spec := range specs {
		if name := strings.TrimSpace(spec.Name); name != "" {
			fmt.Fprintf(&b, "- %s\n", name)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func runeLen(text string) int { return len([]rune(text)) }

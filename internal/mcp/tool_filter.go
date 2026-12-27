package mcp

// 本文件实现 MCP 工具的 include/exclude 过滤。
//
// 为什么需要：一个 MCP 服务器可能暴露几十个工具，其中大部分对当前 agent
// 没用（甚至不该被模型看见）。没有过滤时，**全部**工具都会进模型清单 ——
// 既烧 prompt，又把不该用的能力交给模型。
//
// 口径（对齐参考实现 tools/mcp_tool_registration.py 的 include/exclude）：
//   - Include 非空 = **白名单**：只有命中白名单的工具放行；
//   - Exclude 命中 = **黑名单**：直接排除（白名单里的也能被排除掉）；
//   - 两者都没配 = **全部放行**（默认行为不变）。
//
// 模式匹配：精确匹配优先；含 * ? [ 的按通配模式处理（大小写敏感）。

import (
	"path"
	"strings"
)

// MatchToolFilter 判断工具名是否通过过滤。
//
// 都没配过滤时返回 true（全部放行）—— 这是默认行为，不能因为加了过滤
// 功能就改变既有服务器的工具可见性。
func MatchToolFilter(name string, filter ToolFilterRuntimeConfig) bool {
	include := nonEmptyToolPatterns(filter.Include)
	exclude := nonEmptyToolPatterns(filter.Exclude)
	if len(include) > 0 && !matchAnyToolPattern(name, include) {
		// 白名单没命中 → 排除。
		return false
	}
	if len(exclude) > 0 && matchAnyToolPattern(name, exclude) {
		// 黑名单命中 → 排除。
		return false
	}
	return true
}

// nonEmptyToolPatterns 去掉空模式。
//
// 只有空串的模式等于没配 —— 不能因为写了 `include = [""]` 就把工具全排掉。
func nonEmptyToolPatterns(patterns []string) []string {
	out := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		if strings.TrimSpace(pattern) != "" {
			out = append(out, pattern)
		}
	}
	return out
}

// matchAnyToolPattern 判断工具名是否命中任一模式。
func matchAnyToolPattern(name string, patterns []string) bool {
	for _, pattern := range patterns {
		if matchToolPattern(name, pattern) {
			return true
		}
	}
	return false
}

// matchToolPattern 判断工具名是否命中单个模式。
//
// 精确匹配优先；含通配字符时按 path.Match 的通配语义处理
// （* 不跨 "/" —— 工具名里不会出现路径分隔符，所以没有影响）。
func matchToolPattern(name, pattern string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if name == pattern {
		return true
	}
	if !strings.ContainsAny(pattern, "*?[") {
		return false
	}
	matched, err := path.Match(pattern, name)
	return err == nil && matched
}

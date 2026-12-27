package authz

import "strings"

// 本文件实现「引号感知的命令扫描」，产出两个变体：
//
//	marked：引号外的分隔符（`; && || | &` 与换行）归一成换行 ✓
//	        —— 用于「命令位置」锚定 ✓（哪一段是命令词、哪一段是操作数 ✓）；
//	masked：引号内的字面量替换成空格 ✓
//	        —— 用于**位置无关**的规则（fork bomb ✓、写块设备 ✓、危险工具名 ✓）。
//
// ⚠️⚠️ **关键口径（照抄 Hermes 的 `tools/approval_detection.py:1253-1272` ✓）**：
//
//	**单引号 `'...'`** ⇒ 里面的一切都是**数据** ✓
//	  （shell 语义：单引号里**不做任何替换** ✓ ⇒ 连 `$(...)` 也不是命令 ✓）
//	  ⇒ **完全不扫描** ✓✓；
//
//	**双引号 `"..."`** ⇒ 是数据 ✓，**但 `$(...)` / 反引号是「可执行的」** ✗✗
//	  ⇒ 那部分**不遮蔽** ✓ ⇒ 且**用全新的引号状态重新扫描** ✓
//	  ⇒ 里面的换行**保留为命令边界** ✓✓。
//
// ⇒ ⇒ **改对之前**：`echo "$(reboot)"` 整段被当数据遮掉 ✓ ⇒
//　　　　分不出 `reboot` 是操作数还是命令 ✗ ⇒ **漏判** ✗✗；
// ⇒ ⇒ **改对之后**：`reboot` **被当成真命令** ✓ ⇒ 命中危险规则 ✓✓。
//
// ⇒ ⇒ 这条**只在配了 shell 时才可达** ✓（默认直接 exec ✓ ⇒ `$(...)` 不会被展开 ✓）⇒
//　　　但**配了 shell 就是开后门** ✗ ⇒ 所以**要在配之前补上** ✓✓。

// maxSubstitutionDepth 是命令替换（`$(...)` / 反引号）的**递归上限**。
//
// ⚠️ **必须有上限** ✓ —— 无限嵌套会把自己变成一个**栈溢出**入口 ✗✗，
// 而这条路径的输入是**模型给的命令** ✓ ⇒ 它是**外部输入** ✓ ⇒ 不能无界 ✓✓。
// 超限时按**数据**处理（遮蔽 ✓）⇒ **宁可漏判，也不让它炸栈** ✓。
const maxSubstitutionDepth = 4

// scanCommandVariants 同时产出 marked / masked 两个变体。
//
// depth 是命令替换的递归深度 ✓（顶层传 0 ✓）。
func scanCommandVariants(command string, depth int) (marked string, masked string) {
	// ⚠️ **递归上限** ✓ —— 超过就按**数据**处理 ✓（宁可漏判，也不炸栈 ✓）。
	if depth > maxSubstitutionDepth {
		return command, maskAllProse(command)
	}
	var mb, kb strings.Builder
	i := 0
	for i < len(command) {
		c := command[i]
		switch {
		case c == '\\':
			// 转义：原样保留两个字节 ✓（转义后的字符是**数据** ✓ ⇒ 两个变体都保留 ✓）。
			mb.WriteByte(c)
			kb.WriteByte(c)
			if i+1 < len(command) {
				i++
				mb.WriteByte(command[i])
				kb.WriteByte(command[i])
			}
			i++

		case c == '\'':
			// **单引号：里面的一切都是数据** ✓ ⇒ 完全不扫描 ✓✓。
			content, next, closed := takeUntilQuote(command, i+1, '\'')
			mb.WriteByte('\'')
			mb.WriteString(content)
			mb.WriteByte('\'')
			kb.WriteByte('\'')
			kb.WriteString(strings.Repeat(" ", len(content)))
			kb.WriteByte('\'')
			if !closed {
				// 引号未闭合 ⇒ 后面的调用方会判「无法安全分析」✗ ⇒ 这里全遮蔽 ✓。
				kb.WriteString(strings.Repeat(" ", len(command)-next))
				return mb.String(), kb.String()
			}
			i = next

		case c == '"':
			// **双引号：数据，但 `$(...)` / 反引号可执行** ✓ ⇒ 递归扫描 ✓。
			var dm, dk strings.Builder
			dm.WriteByte('"')
			dk.WriteByte('"')
			j := i + 1
			closed := false
			for j < len(command) {
				ch := command[j]
				switch {
				case ch == '\\' && j+1 < len(command):
					dm.WriteByte(ch)
					dk.WriteByte(ch)
					j++
					dm.WriteByte(command[j])
					dk.WriteByte(command[j])
					j++
				case ch == '"':
					closed = true
					j++
				case ch == '$' && j+1 < len(command) && command[j+1] == '(':
					body, next, ok := takeParenBody(command, j+2)
					if !ok {
						// 括号没闭合 ⇒ 剩下的当数据处理 ✓。
						dm.WriteString(command[j:])
						dk.WriteString(strings.Repeat(" ", len(command)-j))
						j = len(command)
						break
					}
					subM, subK := scanCommandVariants(body, depth+1)
					// ⚠️ **函数体是「自己的命令」** ✓ ⇒ 在 marked 变体里**单独成行** ✓
					// ⇒ 否则它会被当成外层命令的**操作数** ✗ ⇒ 里面的 `rm -rf /` 就不是命令词了 ✗✗。
					dm.WriteString("\n")
					dm.WriteString(subM)
					dm.WriteString("\n")
					dk.WriteString("$(")
					dk.WriteString(subK)
					dk.WriteByte(')')
					j = next
				case ch == '`':
					body, next, ok := takeUntilQuote(command, j+1, '`')
					if !ok {
						dm.WriteString(command[j:])
						dk.WriteString(strings.Repeat(" ", len(command)-j))
						j = len(command)
						break
					}
					subM, subK := scanCommandVariants(body, depth+1)
					dm.WriteString("\n")
					dm.WriteString(subM)
					dm.WriteString("\n")
					dk.WriteByte('`')
					dk.WriteString(subK)
					dk.WriteByte('`')
					j = next
				default:
					// 双引号里的普通字符是**数据** ✓ ⇒ masked 变体**必须遮蔽它** ✓。
					//
					// ⚠️ **这里曾经写错** ✓ —— 写的是 `dk.WriteByte(ch)`（原样写出）✗
					// ⇒ ⇒ 于是双引号里的普通文字**在 masked 变体里仍然可见** ✗
					// ⇒ ⇒ `echo "run: cat f | sh"` ⇒ **被误判成「管道给 shell」** ✗✗
					// ⇒ ⇒ 是「管道硬线」那条新规则把这个问题**逼出来**的 ✓✓
					// ⇒ ⇒ **教训**：注释写了「遮蔽」但代码没遮 ⇒ **注释不能替代行为** ✓
					// ⇒ ⇒ ⇒ 这次是**测试**发现的 ✓（`pipe_hardline_test.go` 的正常用法用例 ✓ ✓）。
					dm.WriteByte(ch)
					dk.WriteByte(' ')
					j++
				}
				if j >= len(command) {
					break
				}
			}
			mb.WriteString(dm.String())
			kb.WriteString(dk.String())
			if !closed {
				kb.WriteString(strings.Repeat(" ", len(command)-i))
				return mb.String(), kb.String()
			}
			i = j

		case c == '$' && i+1 < len(command) && command[i+1] == '(':
			// 命令替换（引号外）⇒ 递归扫描 ✓（函数体是**可执行的** ✓）。
			body, next, ok := takeParenBody(command, i+2)
			if !ok {
				mb.WriteString(command[i:])
				kb.WriteString(command[i:])
				return mb.String(), kb.String()
			}
			subM, subK := scanCommandVariants(body, depth+1)
			// 函数体是「自己的命令」⇒ 在 marked 变体里**单独成行** ✓（同上 ✓）。
			mb.WriteString("\n")
			mb.WriteString(subM)
			mb.WriteString("\n")
			kb.WriteString("$(")
			kb.WriteString(subK)
			kb.WriteByte(')')
			i = next

		case c == '`':
			// 反引号（引号外）⇒ 递归扫描 ✓。
			body, next, ok := takeUntilQuote(command, i+1, '`')
			if !ok {
				mb.WriteString(command[i:])
				kb.WriteString(command[i:])
				return mb.String(), kb.String()
			}
			subM, subK := scanCommandVariants(body, depth+1)
			mb.WriteString("\n")
			mb.WriteString(subM)
			mb.WriteString("\n")
			kb.WriteByte('`')
			kb.WriteString(subK)
			kb.WriteByte('`')
			i = next

		case c == ';' || c == '&' || c == '|' || c == '\n' || c == '\r':
			// 引号外的分隔符 ⇒ marked 变体归一成换行 ✓（命令位置锚定 ✓）。
			mb.WriteByte('\n')
			kb.WriteByte(c)
			i++

		default:
			mb.WriteByte(c)
			kb.WriteByte(c)
			i++
		}
	}
	return mb.String(), kb.String()
}

// maskAllProse 把整段命令里的引号内容全部遮蔽 ✓（递归超限时用 ✓）。
func maskAllProse(command string) string {
	masked, _ := scanCommandVariantsNoSubst(command)
	return masked
}

// scanCommandVariantsNoSubst 只做「引号内容遮蔽」✓，**完全不识别命令替换** ✓。
// 用于递归超限的兜底 ✓ —— 宁可漏判，也不让它炸栈 ✓。
func scanCommandVariantsNoSubst(command string) (masked string, _ string) {
	var kb strings.Builder
	quote := byte(0)
	for i := 0; i < len(command); i++ {
		c := command[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				kb.WriteByte(c)
			} else {
				kb.WriteByte(' ')
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			kb.WriteByte(c)
			continue
		}
		kb.WriteByte(c)
	}
	return kb.String(), command
}

// takeUntilQuote 从 start 开始读到下一个 quote 字符 ✓。
// 返回内容 ✓、结束位置（**已越过闭合符** ✓）✓、是否闭合 ✓。
func takeUntilQuote(s string, start int, quote byte) (content string, next int, closed bool) {
	for i := start; i < len(s); i++ {
		if s[i] == quote {
			return s[start:i], i + 1, true
		}
	}
	return s[start:], len(s), false
}

// takeParenBody 从 start 开始读到 `$(` 的**配对右括号** ✓（支持嵌套 ✓）。
// 返回函数体 ✓、结束位置（**已越过右括号** ✓）✓、是否配平 ✓。
func takeParenBody(s string, start int) (body string, next int, ok bool) {
	depth := 1
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[start:i], i + 1, true
			}
		}
	}
	return s[start:], len(s), false
}

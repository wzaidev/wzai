package authz

// 本文件钉住「引号感知的命令扫描」这条口径 ✓
// （照抄 Hermes 的 `tools/approval_detection.py:1253-1272` ✓ —— 见 `quote_scan.go` ✓）。
//
// ⚠️ **单引号与双引号的差别是这条的核心** ✓✓：
//
//	单引号 '...' ⇒ 里面的一切都是**数据** ✓（shell 语义：单引号里不做任何替换 ✓
//	                ⇒ 连 `$(...)` 也不是命令 ✓）⇒ **完全不扫描** ✓✓；
//	双引号 "..." ⇒ 是数据 ✓，**但 `$(...)` / 反引号是「可执行的」** ✗✗
//	                ⇒ 那部分**不遮蔽** ✓ ⇒ 且用**全新的引号状态**重新扫描 ✓
//	                ⇒ 里面的换行**保留为命令边界** ✓✓。
//
// ⇒ ⇒ **改对之前**：`echo "$(rm -rf /)"` 整段被当数据遮掉 ⇒ **漏判** ✗✗；
// ⇒ ⇒ **改对之后** ⇒ 命中危险规则 ✓✓。

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCommandSubstitutionInsideDoubleQuotesIsExecutedNotData 验证：
// 双引号里的 `$(...)` 是**可执行的** ⇒ 里面的破坏性命令**必须被命中** ✓。
func TestCommandSubstitutionInsideDoubleQuotesIsExecutedNotData(t *testing.T) {
	cases := []string{
		`echo "$(rm -rf /)"`,
		"echo \"$(rm -rf /)\"",
		// 函数体里的换行 ⇒ **保留为命令边界** ⇒ 后半段仍被当成真命令 ✓。
		"echo \"$(echo x\nrm -rf /)\"",
		// 引号外的命令替换同样要命中 ✓。
		`echo $(rm -rf /)`,
		// 反引号同理 ✓。
		"echo `rm -rf /`",
	}
	for _, cmd := range cases {
		got := ClassifyCommand(cmd)
		assert.Equal(t, RiskBlocked, got.Level,
			"命令替换里的破坏性命令必须被硬线命中（命令：%s，实际理由：%v）", cmd, got.Reasons)
	}
}

// TestQuotedProseRemainsData 验证：
// **引号里的普通文字仍是数据** ✓ ⇒ 不该被拦 ✓（否则就是「一律拦住」✗ ⇒ 误报率失控 ✗）。
func TestQuotedProseRemainsData(t *testing.T) {
	cases := []string{
		`echo 'rm -rf /'`,
		`echo "rm -rf /"`,
		`echo '$(rm -rf /)'`,
		`echo "delete everything: rm -rf /"`,
		`git commit -m "fix rm -rf bug"`,
	}
	for _, cmd := range cases {
		got := ClassifyCommand(cmd)
		assert.NotEqual(t, RiskBlocked, got.Level,
			"引号里的文字是数据，不该被硬线拦下（命令：%s，实际理由：%v）", cmd, got.Reasons)
	}
}

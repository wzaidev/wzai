package safepaths

// 本文件钉住「**受保护的指令文件**」这一类 ✓。
//
// 背景（见 `docs/hermes/m6-command-boundary.md` §4 ✓）：
// Hermes 把「指令文件」单列成一类守卫 ✓
// （`reference/hermes-agent-main/tools/file_tools_write_guards.py:192` 的
// `_PROTECTED_INSTRUCTION_BASENAMES` ✓ = `agents.md` ✓ `claude.md` ✓ `soul.md` ✓ `.cursorrules` ✓）。
//
// ⚠️ **为什么它单列** ✓：这些文件是模型的「**行为说明书**」✓ ⇒
// ⇒ **一次提示注入 ⇒ 让模型改写它 ⇒ 后续轮次就按被改过的规则走** ✗✗ ⇒
// ⇒ ⇒ **这是一个可被注入利用的持久化面** ✗✗✗ ⇒ ⇒ **必须挡住** ✓✓。
//
// ⇒ **我们的口径比 Hermes 更严** ✓：Hermes 是「要求人工批准」✓（可放行 ✓），
// ⇒ **我们是「默认拒绝」** ✓ ⇒ ⇒ **要放行必须显式加进 `unprotected_paths`** ✓✓（逃生口在 ✓）。

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestInstructionFilesAreProtectedAtAnyDepth 验证：
// 四类指令文件在**任意目录层级**都受保护 ✓ ——
// ⇒ 根目录 ✓ / 一层子目录 ✓ / 深层 ✓ ⇒ ⇒ **「任意层级」不能只测一层** ✓；
// ⇒ 同时**不该误伤**同名但不是指令文件的文件 ✓。
func TestInstructionFilesAreProtectedAtAnyDepth(t *testing.T) {
	protected := []string{
		filepath.Join("D:", "work", "AGENTS.md"),
		filepath.Join("D:", "work", "project", "AGENTS.md"),
		filepath.Join("D:", "work", "a", "b", "c", "claude.md"),
		filepath.Join("D:", "work", "workspace", "SOUL.md"),
		filepath.Join("D:", "work", "workspace", ".cursorrules"),
	}
	for _, target := range protected {
		assert.NotEmpty(t, Match(target, nil, nil),
			"指令文件必须受保护（路径：%s）", target)
	}

	// 同名但**不是**指令文件的 ⇒ 不该被误伤 ✓。
	assert.Empty(t, Match(filepath.Join("D:", "work", "readme.md"), nil, nil),
		"普通 README 不该被当成指令文件")
	assert.Empty(t, Match(filepath.Join("D:", "work", "notes", "agents.md.bak"), nil, nil),
		"备份文件不是指令文件本身，不该被拦")
}

// TestInstructionFilesCanBeUnprotectedExplicitly 验证：
// **逃生口是有的** ✓ —— 用户可以显式把某个条目从清单里移除 ✓
// ⇒ ⇒ **不必硬编码成不可解除** ✓ ⇒ ⇒ 运维不会被这条规则锁死 ✓；
// ⇒ 且移除是**按条目文本精确匹配**的 ✓ ⇒ 写错就等于没移除 ✓ ⇒ **这一点也要钉住** ✓。
func TestInstructionFilesCanBeUnprotectedExplicitly(t *testing.T) {
	target := filepath.Join("D:", "work", "project", "AGENTS.md")

	assert.NotEmpty(t, Match(target, nil, nil), "默认必须受保护")

	// 显式移除 ⇒ 不再受保护 ✓。
	assert.Empty(t, Match(target, nil, []string{"**/agents.md"}),
		"显式移除后不应再被拦（逃生口必须可用）")

	// 移除是**按条目文本精确匹配**的 ⇒ 写错就等于没移除 ✓。
	assert.NotEmpty(t, Match(target, nil, []string{"agents.md"}),
		"移除必须按条目文本精确匹配（写 `agents.md` 而不是 `**/agents.md` 不算移除）")
}

package authz

// 本文件钉住一个**反向**的事实 ✓：「shell 写文件**已经**被沙盒边界覆盖」✓。
//
// ⚠️ 为什么要写一个「证明不需要加规则」的测试 ✓：
// 沙盒新增「受保护路径清单」时，一个自然的念头是
// 「分类器也得判 shell 重定向是否写受保护路径」✗ ——
// 但实测发现**工作目录边界已经覆盖了** ✓：
//   - 绝对路径且在沙盒外 ⇒ `RiskDangerous`（必须审批）✓；
//   - 相对路径（沙盒内）⇒ `RiskNeedsApproval`（**也要**审批）✓；
//   - 工作目录为空时的绝对路径 ⇒ `RiskNeedsApproval` ✓。
// ⇒ 三种写法**都需要人工审批** ✓ ⇒ 再加一条「受保护路径」规则
// **不会改变任何一个结果** ✓ ⇒ **不重复实现** ✓
// （而且它还得为「让审批理由更具体」去改分类器的调用链 ✗ —— 收益不值这个复杂度 ✗）。
//
// ⚠️ 受保护路径清单的**真正价值**在别处 ✓：
// `write_file` **可以**写沙盒工作目录**里面**的文件 ✓ ⇒
// 边界管不到 `<workdir>/.git/config` 这类**目录内**的敏感文件 ✓ ⇒
// 那才是清单该管的地方 ✓（见 `internal/computer/protected.go` ✓）。
//
// ⇒ 这个测试的作用是：**将来有人想再加一条重复规则时，会先看到这里** ✓。

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestShellWriteOutsideWorkdirAlreadyRequiresApproval 验证：
// shell 往沙盒**外**写 ⇒ 已经需要审批（不必再加「受保护路径」规则）。
func TestShellWriteOutsideWorkdirAlreadyRequiresApproval(t *testing.T) {
	workdir := t.TempDir()
	outside := filepath.Join(workdir, "..", "outside.txt")

	risk := ClassifyCommandIn("echo x > "+outside, workdir)
	assert.Equal(t, RiskDangerous, risk.Level,
		"写到沙盒外必须判危险（已经覆盖，不需要额外的受保护路径规则）")
	assert.Contains(t, strings.Join(risk.Reasons, "；"), "沙盒工作目录之外",
		"原因里应当说明是越出了工作目录")
}

// TestShellWriteInsideWorkdirAlsoRequiresApproval 验证：
// shell 往沙盒**内**写 ⇒ 同样需要审批（`RiskNeedsApproval`），
// 所以「受保护路径」规则对 shell 路径**不会改变结果** ✓。
func TestShellWriteInsideWorkdirAlsoRequiresApproval(t *testing.T) {
	workdir := t.TempDir()

	inside := ClassifyCommandIn("echo x > notes.txt", workdir)
	assert.Equal(t, RiskNeedsApproval, inside.Level,
		"沙盒内的写入本来就需要审批 ⇒ 受保护路径规则对 shell 是重复的")

	// 绝对路径（工作目录为空时）也一样需要审批 ✓。
	abs := ClassifyCommandIn("echo x > /tmp/somewhere.txt", "")
	assert.NotEqual(t, RiskSafe, abs.Level,
		"写绝对路径本来就需要审批 ⇒ 不需要额外的受保护路径规则")
}

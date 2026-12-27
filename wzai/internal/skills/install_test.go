package skills

// 技能安装路径的回归测试（install.go）。
//
// 两条不变量：
//  1. 安装完成后目标目录里**没有残留的临时文件**，内容完整；
//  2. 安装失败时**不留下半个技能**，也不破坏已存在的同名技能。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// installFixture 造一份带唯一名字的 SKILL.md。
func installFixture(name string) string {
	return `---
name: ` + name + `
description: 安装路径回归测试用的技能。
version: 1.0.0
license: MIT
platforms: [linux, macos, windows]
---

# ` + name + `

正文内容，用于验证安装后内容完整。
`
}

// newCleanService 造一个空技能服务。
func newCleanService(t *testing.T) *Service {
	t.Helper()
	return New(filepath.Join(t.TempDir(), "skills"), filepath.Join(t.TempDir(), "state.json"))
}

// installAssertNoTempFiles 断言目录树里没有残留的临时文件。
func installAssertNoTempFiles(t *testing.T, root string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		name := info.Name()
		assert.NotContains(t, name, ".tmp",
			"安装后残留了临时文件: %s", path)
		return nil
	})
	require.NoError(t, err)
}

// TestInstallFromDirLeavesNoTempFiles 验证安装不残留临时文件、内容完整。
func TestInstallFromDirLeavesNoTempFiles(t *testing.T) {
	svc := newCleanService(t)
	src := t.TempDir()
	writeSkill(t, filepath.Join(src, "SKILL.md"), installFixture("install-atomic"))
	writeSkill(t, filepath.Join(src, "scripts", "run.sh"), "#!/bin/sh\necho hi\n")
	// 一个稍大的附属文件，用来验证不是被截断写入的。
	asset := strings.Repeat("资产内容\n", 500)
	writeSkill(t, filepath.Join(src, "assets", "big.txt"), asset)

	installed, err := svc.InstallFromDir(src, "imported")
	require.NoError(t, err)
	require.NotEmpty(t, installed.Dir)

	// 目标目录里没有临时文件残留。
	installAssertNoTempFiles(t, installed.Dir)

	// 正文完整。
	body, err := os.ReadFile(filepath.Join(installed.Dir, "SKILL.md"))
	require.NoError(t, err)
	assert.Equal(t, installFixture("install-atomic"), string(body), "SKILL.md 内容应完整")

	// 附属文件完整（没有被截断）。
	got, err := os.ReadFile(filepath.Join(installed.Dir, "assets", "big.txt"))
	require.NoError(t, err)
	assert.Equal(t, asset, string(got), "附属文件内容应完整")

	// 源目录仍在（安装是复制，不是移动）。
	_, err = os.Stat(filepath.Join(src, "SKILL.md"))
	assert.NoError(t, err, "源目录不应被移动")
}

// TestFailedInstallLeavesExistingSkillUntouched 验证失败的安装不破坏已有技能。
func TestFailedInstallLeavesExistingSkillUntouched(t *testing.T) {
	svc := newCleanService(t)

	// 先装一个。
	src1 := t.TempDir()
	writeSkill(t, filepath.Join(src1, "SKILL.md"), installFixture("dup-skill"))
	installed, err := svc.InstallFromDir(src1, "imported")
	require.NoError(t, err)

	// 再装一个**同名**的 —— 必须失败。
	src2 := t.TempDir()
	writeSkill(t, filepath.Join(src2, "SKILL.md"), strings.Replace(installFixture("dup-skill"), "正文内容", "篡改内容", 1))
	_, err = svc.InstallFromDir(src2, "imported")
	require.Error(t, err, "同名技能重复安装应报错")

	// 已安装的技能内容不能被改掉。
	body, err := os.ReadFile(filepath.Join(installed.Dir, "SKILL.md"))
	require.NoError(t, err)
	assert.NotContains(t, string(body), "篡改内容", "失败的安装不得改动已存在的技能")
	assert.Contains(t, string(body), "正文内容")

	// 目标目录里没有残留的临时文件。
	installAssertNoTempFiles(t, installed.Dir)
}

package skills

// 技能状态文件（skills_state.json）的健壮性测试（platform_state.go）。
//
// 两条不变量：
//  1. 状态文件损坏时，服务**照常启动**：回退到「没禁用任何技能、
//     使用次数全为 0」的默认状态，且**不碰磁盘上的技能文件**；
//  2. 状态写入是原子的：写完后文件是完整且合法的 JSON，
//     状态目录里不残留任何临时文件。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stateFixture 造一份带唯一名字的 SKILL.md。
func stateFixture(name string) string {
	return `---
name: ` + name + `
description: 状态文件健壮性测试用的技能。
version: 1.0.0
license: MIT
platforms: [linux, macos, windows]
---

# ` + name + `

正文内容，用于验证状态损坏时技能文件不受影响。
`
}

// newStateTestService 造一个「技能根目录 + 状态文件」的服务。
func newStateTestService(t *testing.T) (*Service, string, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "skills")
	statePath := filepath.Join(base, "data", "skills_state.json")
	return New(root, statePath), root, statePath
}

// stateAssertNoTempFiles 断言状态目录里没有残留的临时文件。
//
// 注意：不复用 security_test.go 里的 assertNoTempFiles（它断言的是
// 「除 SKILL.md 外无临时文件」，这里的目录里根本不该有 SKILL.md）。
func stateAssertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		name := entry.Name()
		assert.False(t, strings.Contains(name, ".tmp"),
			"状态目录里残留了临时文件: %s", filepath.Join(dir, name))
	}
}

// TestStateFileSurvivesCorruption 验证状态文件损坏不会拖垮服务。
//
// 表驱动覆盖几种典型的损坏形态：纯垃圾文本、截断的 JSON、
// 合法 JSON 但类型不对（数组而不是对象）、以及空文件。
//
// 每种情况下都断言：
//   - 服务照常启动，List 能正常列出磁盘上的技能；
//   - 回退到默认状态：没有技能被禁用、使用次数全为 0；
//   - 磁盘上的 SKILL.md **完好无损**（没有被清空或改写）。
func TestStateFileSurvivesCorruption(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"纯垃圾文本", "这不是 JSON，真的不是 \x00\x01\x02"},
		{"截断的 JSON", `{"disabled": ["alpha-skill"], "usage": {"alpha-skill": {"count":`},
		{"类型不对（数组而非对象）", `["alpha-skill", "beta-skill"]`},
		{"空文件", ""},
		{"字段类型不对", `{"disabled": "alpha-skill", "usage": 42}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, root, statePath := newStateTestService(t)

			// 先建一本技能，并记一次使用、禁用另一本，制造非默认状态。
			_, err := svc.Create(CreateInput{
				Name: "alpha-skill", Description: "甲技能", Body: "甲正文", Category: "ops",
			})
			require.NoError(t, err)
			_, err = svc.Create(CreateInput{
				Name: "beta-skill", Description: "乙技能", Body: "乙正文", Category: "ops",
			})
			require.NoError(t, err)
			svc.MarkUsed("alpha-skill")
			_, err = svc.Toggle("beta-skill", false)
			require.NoError(t, err)

			// 记下磁盘上技能文件的内容，之后要验证它没被动过。
			skillPath := filepath.Join(root, "ops", "alpha-skill", "SKILL.md")
			before, err := os.ReadFile(skillPath)
			require.NoError(t, err)

			// 把状态文件写坏。
			require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
			require.NoError(t, os.WriteFile(statePath, []byte(tc.content), 0o644))

			// 用同样的根目录与状态路径**重启**服务。
			reloaded := New(root, statePath)

			// 1) 服务照常启动，技能仍能列出。
			entries := reloaded.List("")
			require.Len(t, entries, 2, "损坏的状态文件不应影响技能读取: %#v", entries)

			// 2) 回退到默认状态：没有技能被禁用、使用次数全为 0。
			assert.Empty(t, reloaded.DisabledNames(), "状态损坏时应回退到「不禁用任何技能」")
			assert.Equal(t, 0, reloaded.UsageOf("alpha-skill").Count, "状态损坏时使用次数应为 0")
			assert.Equal(t, 0, reloaded.UsageOf("beta-skill").Count, "状态损坏时使用次数应为 0")

			// 3) 技能默认可用（没有被「幽灵禁用」）。
			assert.True(t, reloaded.IsEnabled("alpha-skill"), "状态损坏时技能应默认可用")
			assert.True(t, reloaded.IsEnabled("beta-skill"), "状态损坏时技能应默认可用")
			assert.Len(t, reloaded.Available(), 2, "状态损坏时可用列表应包含全部技能")

			// 4) 磁盘上的技能文件**完好无损**。
			after, err := os.ReadFile(skillPath)
			require.NoError(t, err, "状态损坏不应影响技能文件")
			assert.Equal(t, string(before), string(after), "状态损坏时技能文件内容不应改变")

			// 5) 损坏后仍能正常写状态（服务没有被卡死）。
			_, err = reloaded.Toggle("alpha-skill", false)
			require.NoError(t, err, "状态损坏后仍应能写入状态")
			assert.Equal(t, []string{"alpha-skill"}, reloaded.DisabledNames(), "写入后禁用状态应生效")
		})
	}
}

// TestStateFileIsWrittenAtomically 验证状态文件写入是原子的。
//
// 断言：
//   - 状态变更（切换禁用、记录使用）之后，状态文件是**完整且合法**的 JSON；
//   - 内容与内存状态一致；
//   - 状态目录里**不残留任何临时文件**；
//   - 连续多次写入后依然合法（不会被截断）。
func TestStateFileIsWrittenAtomically(t *testing.T) {
	svc, _, statePath := newStateTestService(t)

	_, err := svc.Create(CreateInput{
		Name: "alpha-skill", Description: "甲技能", Body: "甲正文", Category: "ops",
	})
	require.NoError(t, err)
	_, err = svc.Create(CreateInput{
		Name: "beta-skill", Description: "乙技能", Body: "乙正文", Category: "ops",
	})
	require.NoError(t, err)

	stateDir := filepath.Dir(statePath)

	// 一次状态变更：切换禁用。
	_, err = svc.Toggle("alpha-skill", false)
	require.NoError(t, err)

	// 文件存在且是合法 JSON。
	raw, err := os.ReadFile(statePath)
	require.NoError(t, err, "状态文件应已写入")
	var parsed stateFile
	require.NoError(t, json.Unmarshal(raw, &parsed), "状态文件应是合法 JSON: %s", raw)
	assert.Contains(t, parsed.Disabled, "alpha-skill", "禁用集合应已持久化")
	// usage 字段带 omitempty：没有使用记录时整段省略（而不是写成 null）。
	// 两种形态都必须是「可用」的——nil map 由 loadStateLocked 补成空 map。
	assert.NotContains(t, string(raw), `"usage": null`, "usage 字段不应写成 null")

	// 状态目录里没有临时文件残留。
	stateAssertNoTempFiles(t, stateDir)

	// 再一次状态变更：记录使用。
	svc.MarkUsed("beta-skill")
	raw, err = os.ReadFile(statePath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &parsed), "状态文件应是合法 JSON: %s", raw)
	assert.Equal(t, 1, parsed.Usage["beta-skill"].Count, "使用次数应已持久化")
	stateAssertNoTempFiles(t, stateDir)

	// 连续多次写入：每次都必须是完整合法的 JSON，且没有临时文件残留。
	for i := 0; i < 5; i++ {
		svc.MarkUsed("beta-skill")
		raw, err = os.ReadFile(statePath)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &parsed), "第 %d 次写入后状态文件仍应是合法 JSON", i+1)
		assert.Equal(t, i+2, parsed.Usage["beta-skill"].Count, "使用次数应逐次累加")
		stateAssertNoTempFiles(t, stateDir)
	}

	// 最终状态与内存状态一致。
	assert.Equal(t, 1, svc.UsageOf("beta-skill").Count-5, "内存与磁盘的累计次数应一致")
	assert.Equal(t, []string{"alpha-skill"}, svc.DisabledNames(), "内存与磁盘的禁用集合应一致")
}

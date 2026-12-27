package skills

// search_scope_test.go —— 技能检索的「启用标志」与「按描述检索」两条口径。
//
// ## 为什么单独盯这两条
//
// 技能检索（Search）与技能列表（List）是同一个服务的两条出口，
// 但它们对「这条技能现在能不能用」的表达方式**必须一致**：
// 同一个技能，从 Search 看到的可用性，和从 List 看到的可用性，
// 如果给出相反的答案，调用方（WebUI 管理页 / pkg/agent 公共 API）
// 就没法据此判断「这条技能能不能直接执行」。
//
// 另外，检索的第一职责是「按描述找到技能」—— 模型挑技能时，
// 手上只有一句自然语言描述（「帮我处理数据库迁移」），
// 命中的是描述而不是技能名或正文，是最常见的情形。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// searchScopeFixture 是技能文件的模板（供 writeSearchScopeSkill 填参）。
const searchScopeFixture = `---
name: %s
description: %s
version: 1.0.0
platforms: [%s]
%s---

%s
`

// writeSearchScopeSkill 写一个技能文件（用模板填参，避免手工拼 frontmatter 写错）。
func writeSearchScopeSkill(t *testing.T, root, dir, name, desc, platforms, extra, body string) {
	t.Helper()
	content := "---\n" +
		"name: " + name + "\n" +
		"description: " + desc + "\n" +
		"version: 1.0.0\n" +
		"platforms: [" + platforms + "]\n" +
		extra +
		"---\n\n" + body + "\n"
	writeSkill(t, root+"/"+dir+"/SKILL.md", content)
}

// TestSearchReportsTheSameEnablementAsList 验证：同一条技能，
// 从 **Search** 看到的启用状态，必须与从 **List** 看到的完全一致。
//
// 这里比的不只是「能不能用」，而是**两个字段各自的含义**：
//
//   - Enabled：技能**自己声明**的启用状态（frontmatter 的 enabled 开关）。
//     被运行时禁用集合关掉的技能，frontmatter 仍然是 enabled: true ——
//     那它就仍然 Enabled=true，只是 Usable=false。
//   - Usable：当前**实际能不能用**（启用 + 平台匹配 + 没被运行时禁用）。
//
// 为什么要分两个字段：
//
//   - 只看 Enabled=true，用户看到「启用中」却执行不了（平台不匹配/被禁用）；
//   - 只看 Usable=false，用户分不清是「技能自己关了」还是「这次环境用不了」——
//     这两种情况的处置完全不同（前者去改技能，后者去改环境/启用开关）。
//
// 之前 Search 把「实际能不能用」塞进了名为 Enabled 的字段，
// 于是同一个技能在 List 里 Enabled=true、Usable=false，
// 在 Search 里却 Enabled=false（Usable 的语义被塞进了 Enabled 的名字）——
// 同一条技能、两个出口、两个互相矛盾的答案。
func TestSearchReportsTheSameEnablementAsList(t *testing.T) {
	root := t.TempDir()
	svc := New(root, root+"/skills_state.json")

	writeSearchScopeSkill(t, root, "ops/plain", "plain-skill",
		"处理数据库迁移的常规流程", "linux, macos, windows", "",
		"普通正文。")
	writeSearchScopeSkill(t, root, "ops/fm-off", "fm-off-skill",
		"frontmatter 里被关掉的技能", "linux, macos, windows", "enabled: false\n",
		"正文。")
	writeSearchScopeSkill(t, root, "ops/platform", "platform-skill",
		"只支持某个特定平台的技能", "solaris", "",
		"正文。")
	writeSearchScopeSkill(t, root, "ops/toggled", "toggled-skill",
		"被运行时禁用集合关掉的技能", "linux, macos, windows", "",
		"正文。")

	// 运行时禁用（等价于 WebUI 上点「禁用」/ skills.disabled 配置）。
	enabled, err := svc.Toggle("toggled-skill", false)
	require.NoError(t, err)
	require.False(t, enabled, "Toggle(false) 后应为禁用状态")

	// List 侧的答案（作为基准）。
	listByName := map[string]Entry{}
	for _, e := range svc.List("") {
		listByName[e.Name] = e
	}
	require.Len(t, listByName, 4, "应发现 4 条技能")

	// 每条技能都用**自己的名字**去搜（保证必然命中），
	// 然后逐字段与 List 的答案比对。
	for _, name := range []string{"plain-skill", "fm-off-skill", "platform-skill", "toggled-skill"} {
		t.Run(name, func(t *testing.T) {
			hits := svc.Search(name, 10)
			require.Len(t, hits, 1, "按名字应精确命中一条: %#v", hits)
			got := hits[0]
			want := listByName[name]

			assert.Equal(t, want.Enabled, got.Enabled,
				"%s 的 Enabled（技能自己声明的启用状态）在 Search 与 List 之间必须一致", name)
			assert.Equal(t, want.Usable, got.Usable,
				"%s 的 Usable（当前实际能不能用）在 Search 与 List 之间必须一致", name)
		})
	}

	// 具体值也钉死，避免「两边一致但都错」这种假绿。
	hits := map[string]SearchResult{}
	for _, h := range svc.Search("skill", 10) {
		hits[h.Name] = h
	}
	require.Len(t, hits, 4, "应检索到 4 条技能")

	assert.True(t, hits["plain-skill"].Enabled, "默认启用的技能 Enabled 应为 true")
	assert.True(t, hits["plain-skill"].Usable, "默认启用的技能 Usable 应为 true")

	assert.False(t, hits["fm-off-skill"].Enabled, "frontmatter 关掉的技能 Enabled 应为 false")
	assert.False(t, hits["fm-off-skill"].Usable, "frontmatter 关掉的技能 Usable 应为 false")

	assert.True(t, hits["platform-skill"].Enabled,
		"平台不匹配的技能自身仍是启用的，Enabled 应为 true")
	assert.False(t, hits["platform-skill"].Usable,
		"平台不匹配的技能当前不可用，Usable 应为 false")

	assert.True(t, hits["toggled-skill"].Enabled,
		"被运行时禁用的技能，frontmatter 仍是启用的，Enabled 应为 true")
	assert.False(t, hits["toggled-skill"].Usable,
		"被运行时禁用的技能当前不可用，Usable 应为 false")
}

// TestSearchMatchesOnDescription 验证：按**描述**检索能命中技能。
//
// 这是技能检索最主要的用法 —— 调用方（模型）手上只有一句自然语言，
// 不知道技能叫什么，只知道「有个技能是做这个的」。
//
// 同时验证：描述命中时返回的 Description 必须是**技能自己的描述**
// （而不是空串或正文片段），否则调用方拿到命中后没法判断「是不是这本」。
func TestSearchMatchesOnDescription(t *testing.T) {
	root := t.TempDir()
	svc := New(root, root+"/skills_state.json")

	writeSearchScopeSkill(t, root, "ops/db", "database-migration",
		"按步骤完成数据库迁移，含回滚预案", "linux, macos, windows", "",
		"正文里没有出现「回滚预案」这个词。")
	writeSearchScopeSkill(t, root, "ops/deploy", "deploy-service",
		"把服务发布到生产环境的标准流程", "linux, macos, windows", "",
		"正文。")

	t.Run("描述里的词能命中", func(t *testing.T) {
		hits := svc.Search("数据库迁移", 10)
		require.Len(t, hits, 1, "应按描述命中一条: %#v", hits)
		assert.Equal(t, "database-migration", hits[0].Name)
		assert.Contains(t, hits[0].Description, "数据库迁移",
			"命中结果的 Description 必须是技能自己的描述")
	})

	t.Run("描述里的长词组能命中", func(t *testing.T) {
		hits := svc.Search("回滚预案", 10)
		require.Len(t, hits, 1,
			"描述里的长词组也应命中（不要求它是完整句子）: %#v", hits)
		assert.Equal(t, "database-migration", hits[0].Name)
	})

	t.Run("大小写不敏感", func(t *testing.T) {
		hits := svc.Search("DATABASE-MIGRATION", 10)
		require.Len(t, hits, 1, "技能名匹配应大小写不敏感: %#v", hits)
	})

	t.Run("描述不相关的技能不命中", func(t *testing.T) {
		hits := svc.Search("完全不相关的词xyz", 10)
		assert.Empty(t, hits, "不相关查询不应命中: %#v", hits)
	})

	t.Run("两条技能描述都含同一关键词时都能命中", func(t *testing.T) {
		writeSearchScopeSkill(t, root, "ops/release", "release-notes",
			"整理发布说明，含回滚预案", "linux, macos, windows", "", "正文。")
		hits := svc.Search("回滚预案", 10)
		require.Len(t, hits, 2, "两条描述都含该词的技能都应命中: %#v", hits)
		names := []string{hits[0].Name, hits[1].Name}
		assert.Contains(t, names, "database-migration")
		assert.Contains(t, names, "release-notes")
	})
}

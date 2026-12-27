package skills

// 技能正文更新与 frontmatter 校验的测试（skills.go 的 Update）。
//
// 两条不变量：
//  1. 更新正文**不丢内容**：更新后的正文必须同时含有旧内容与新内容；
//     只改正文时，frontmatter 的 name/description/version 一律不变；
//  2. frontmatter 非法（缺 name / name 违反命名规则）的技能**拒绝更新**，
//     磁盘上的文件与内存索引都保持原样。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newContentTestService 造一个「技能根目录 + 状态文件」的服务。
func newContentTestService(t *testing.T) (*Service, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "skills")
	return New(root, filepath.Join(base, "data", "skills_state.json")), root
}

// TestSkillBodyIsPreservedThroughUpdates 验证更新正文不丢内容。
//
// 覆盖三种更新方式：
//   - Body：整体替换正文（新正文应完整落地，旧正文被替换——这是语义要求，
//     所以这里断言的是**新正文完整**且 frontmatter 不变）；
//   - AppendBody：追加正文（**旧正文必须原样保留**，这是「不丢内容」的关键）；
//   - Body + AppendBody：先替换再追加。
//
// 另外断言：只改正文时，frontmatter 的 name/description/version 完全不变。
func TestSkillBodyIsPreservedThroughUpdates(t *testing.T) {
	originalBody := "# 原始技能\n\n第一段：原始内容。\n\n第二段：更多原始内容。\n"
	originalDesc := "原始描述。"

	cases := []struct {
		name string
		// update 是本次的更新参数。
		update UpdateInput
		// wantContains 是更新后正文必须包含的片段。
		wantContains []string
		// wantNotContains 是更新后正文**不应**包含的片段（整体替换时用）。
		wantNotContains []string
	}{
		{
			name: "整体替换正文",
			update: UpdateInput{
				Body: strPtr("# 全新正文\n\n全新的段落。\n"),
			},
			wantContains:    []string{"全新正文", "全新的段落"},
			wantNotContains: []string{"原始内容"},
		},
		{
			name: "追加正文（不丢旧内容）",
			update: UpdateInput{
				AppendBody: "追加的段落。",
			},
			wantContains: []string{"原始技能", "第一段：原始内容。", "第二段：更多原始内容。", "追加的段落"},
		},
		{
			name: "先替换再追加",
			update: UpdateInput{
				Body:       strPtr("# 替换后的正文\n"),
				AppendBody: "再追加的段落。",
			},
			wantContains:    []string{"替换后的正文", "再追加的段落"},
			wantNotContains: []string{"原始内容"},
		},
		{
			name: "空追加不改变正文",
			update: UpdateInput{
				AppendBody: "   ",
			},
			wantContains: []string{"原始技能", "第一段：原始内容。", "第二段：更多原始内容。"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newContentTestService(t)
			created, err := svc.Create(CreateInput{
				Name:        "content-skill",
				Description: originalDesc,
				Body:        originalBody,
				Category:    "ops",
				Version:     "1.2.3",
			})
			require.NoError(t, err)

			updated, err := svc.Update("content-skill", tc.update)
			require.NoError(t, err, "更新应成功")
			require.NotNil(t, updated)

			// 1) 正文包含预期的片段。
			for _, want := range tc.wantContains {
				assert.Contains(t, updated.Body, want, "更新后的正文应包含 %q", want)
			}
			for _, unwanted := range tc.wantNotContains {
				assert.NotContains(t, updated.Body, unwanted, "更新后的正文不应包含 %q", unwanted)
			}

			// 2) frontmatter 在只改正文时保持不变。
			assert.Equal(t, created.Name, updated.Name, "name 不应因正文更新而改变")
			assert.Equal(t, created.Description, updated.Description, "description 不应因正文更新而改变")
			assert.Equal(t, created.Version, updated.Version, "version 不应因正文更新而改变")
			assert.Equal(t, created.Category, updated.Category, "category 不应因正文更新而改变")
			assert.Equal(t, created.CategoryName, updated.CategoryName, "目录分类不应因正文更新而改变")

			// 3) 磁盘上的文件与索引一致：正文确实落盘了。
			raw, err := os.ReadFile(updated.Path)
			require.NoError(t, err)
			for _, want := range tc.wantContains {
				assert.Contains(t, string(raw), want, "磁盘文件应包含 %q", want)
			}
			// frontmatter 里的名字/描述/版本在磁盘上也没被改。
			assert.Contains(t, string(raw), "name: content-skill", "磁盘文件应保留 name")
			assert.Contains(t, string(raw), "description: "+originalDesc, "磁盘文件应保留 description")
			assert.Contains(t, string(raw), "version: 1.2.3", "磁盘文件应保留 version")

			// 4) 没有残留临时文件。
			entries, err := os.ReadDir(updated.Dir)
			require.NoError(t, err)
			for _, entry := range entries {
				assert.False(t, strings.Contains(entry.Name(), ".tmp"),
					"更新后残留了临时文件: %s", entry.Name())
			}
		})
	}
}

// TestSkillUpdateRejectsInvalidFrontmatter 验证非法 frontmatter 的技能在加载前被拒绝，
// 因而也不会进入可更新索引。
//
// 表驱动覆盖两类非法 frontmatter：
//   - 缺少 name（技能名靠目录名兜底，frontmatter 与目录名可能对不上）；
//   - name 违反命名规则（如 "../../evil"，会把非法身份写进库）。
//
// 每种情况都断言：
//   - 加载**报错**且返回 nil；
//   - 更新**报错**且返回 nil；
//   - 磁盘上的 SKILL.md **原样保留**（没有写入、没有追加内容）。
func TestSkillUpdateRejectsInvalidFrontmatter(t *testing.T) {
	cases := []struct {
		name string
		// frontmatter 是磁盘上 SKILL.md 的完整内容。
		frontmatter string
		// lookupName 是用来查找这本技能的名字（目录名）。
		lookupName string
		// wantErrIn 是错误信息里应出现的关键词。
		wantErrIn string
	}{
		{
			name:        "缺少 name",
			frontmatter: "---\ndescription: 没有名字的技能。\nversion: 1.0.0\nlicense: MIT\n---\n\n原始正文。\n",
			lookupName:  "no-name-skill",
			wantErrIn:   "name",
		},
		{
			name:        "name 是路径穿越",
			frontmatter: "---\nname: ../../evil\ndescription: 名字违规的技能。\nversion: 1.0.0\nlicense: MIT\n---\n\n原始正文。\n",
			lookupName:  "evil-name-skill",
			wantErrIn:   "name",
		},
		{
			name:        "name 含 .. 段",
			frontmatter: "---\nname: evil..skill\ndescription: 名字含 .. 的技能。\nversion: 1.0.0\nlicense: MIT\n---\n\n原始正文。\n",
			lookupName:  "dotdot-skill",
			wantErrIn:   "技能",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, root := newContentTestService(t)

			// 直接在磁盘上放一本 frontmatter 非法的技能。
			dir := filepath.Join(root, tc.lookupName)
			path := filepath.Join(dir, "SKILL.md")
			writeSkill(t, path, tc.frontmatter)

			// 加载前校验必须直接拒绝非法 frontmatter。
			before, err := svc.Get(tc.lookupName)
			require.Error(t, err, "非法 frontmatter 的技能不应被加载")
			assert.Nil(t, before)
			assert.Contains(t, err.Error(), tc.wantErrIn, "错误信息应说明 name 有问题: %q", err.Error())

			// 更新必须被拒绝。
			updated, err := svc.Update(tc.lookupName, UpdateInput{AppendBody: "追加的内容。"})
			require.Error(t, err, "frontmatter 非法的技能不应被更新")
			assert.Nil(t, updated, "失败的更新不应返回技能")
			assert.Contains(t, err.Error(), tc.wantErrIn, "错误信息应说明 name 有问题: %q", err.Error())

			// 磁盘上的文件必须原样保留。
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.frontmatter, string(raw), "被拒绝的更新不得改动磁盘文件")
			assert.NotContains(t, string(raw), "追加的内容。", "被拒绝的更新不得写入任何内容")

			// 坏技能不得进入索引。
			for _, entry := range svc.List("") {
				assert.NotEqual(t, tc.lookupName, entry.Name, "非法技能不应进入索引")
			}

			// 目录里也不应残留临时文件。
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			for _, entry := range entries {
				assert.False(t, strings.Contains(entry.Name(), ".tmp"),
					"被拒绝的更新残留了临时文件: %s", entry.Name())
			}
		})
	}
}

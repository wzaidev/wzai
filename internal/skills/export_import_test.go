package skills

// 技能导出/导入往返的测试（install.go 的 Export / Import / InstallFromZip）。
//
// 两条不变量：
//  1. 导出后再导入到**另一个服务**，技能必须被**精确复现**：
//     名字、描述、正文、frontmatter 元信息、分类、以及附属资源文件
//     全部一致；
//  2. 损坏/非法/恶意的压缩包必须被明确拒绝，并且**不改动目标服务**：
//     没有半截技能、没有残留目录、已有技能不受影响。

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exportImportAsset 是随技能一起打包的附属资源内容。
const exportImportAsset = "这是附属资源文件。\n第二行。\n"

// newExportImportService 造一个「技能根目录 + 状态文件」的服务。
func newExportImportService(t *testing.T) (*Service, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "skills")
	return New(root, filepath.Join(base, "data", "skills_state.json")), root
}

// listRootDirs 列出技能根目录下的**一级目录名**（用于检测残留目录）。
func listRootDirs(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			out = append(out, entry.Name())
		}
	}
	return out
}

// makeZipBytes 造一个 zip 包。
//
// entries 是「包内路径 → 内容」的列表。
func makeZipBytes(t *testing.T, entries [][2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		w, err := zw.Create(entry[0])
		require.NoError(t, err)
		_, err = w.Write([]byte(entry[1]))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// TestExportImportRoundTripPreservesSkill 验证导出→导入能精确复现技能。
//
// 技能带：正文、frontmatter 元信息（版本/作者/许可/平台/标签/依赖）、
// 分类目录，以及一个附属资源文件。导入到**全新的服务**后逐项比对。
func TestExportImportRoundTripPreservesSkill(t *testing.T) {
	src, _ := newExportImportService(t)

	platforms := []string{"linux", "macos", "windows"}
	tags := []string{"导出", "往返"}
	requires := []string{"read_file"}
	body := "# 导出往返\n\n正文段落一。\n\n正文段落二。\n"

	created, err := src.Create(CreateInput{
		Name:        "round-trip-skill",
		Description: "用来验证导出导入往返的技能。",
		Body:        body,
		Category:    "ops",
		Version:     "2.3.4",
		Author:      "Test Author",
		License:     "Apache-2.0",
		Platforms:   platforms,
		Tags:        tags,
		Requires:    requires,
	})
	require.NoError(t, err)

	// 放一个附属资源文件（Create 不支持附件，这里直接写进技能目录）。
	writeSkill(t, filepath.Join(created.Dir, "assets", "notes.txt"), exportImportAsset)

	// 导出。
	data, err := src.Export("round-trip-skill")
	require.NoError(t, err, "导出应成功")
	require.NotEmpty(t, data, "导出结果不应为空")

	// 导入到一个**全新的服务**。
	dst, dstRoot := newExportImportService(t)
	installed, err := dst.Import(data, "")
	require.NoError(t, err, "导入应成功")
	require.NotNil(t, installed)

	// 1) 名字一致。
	assert.Equal(t, created.Name, installed.Name, "技能名应一致")

	// 2) 描述一致。
	assert.Equal(t, created.Description, installed.Description, "描述应一致")

	// 3) 正文一致。
	assert.Equal(t, created.Body, installed.Body, "正文应一致")
	assert.Contains(t, installed.Body, "正文段落一。", "正文内容不应丢失")
	assert.Contains(t, installed.Body, "正文段落二。", "正文内容不应丢失")

	// 4) 分类一致（目录分类与 frontmatter 分类都要保住）。
	assert.Equal(t, created.Category, installed.Category, "frontmatter 分类应一致")
	assert.Equal(t, created.CategoryName, installed.CategoryName, "目录分类应一致")
	assert.Equal(t, "ops", installed.Category, "分类应为 ops")
	// 分类目录本身也应在磁盘上。
	assert.DirExists(t, filepath.Join(dstRoot, "ops"), "分类目录应被创建")

	// 5) 其余 frontmatter 元信息一致。
	assert.Equal(t, created.Version, installed.Version, "版本应一致")
	assert.Equal(t, created.Author, installed.Author, "作者应一致")
	assert.Equal(t, created.License, installed.License, "许可应一致")
	assert.Equal(t, created.Platforms, installed.Platforms, "平台列表应一致")
	assert.Equal(t, created.Tags, installed.Tags, "标签应一致")
	assert.Equal(t, created.Requires, installed.Requires, "依赖应一致")

	// 6) 附属资源文件存在且内容一致。
	assetPath := filepath.Join(installed.Dir, "assets", "notes.txt")
	got, err := os.ReadFile(assetPath)
	require.NoError(t, err, "附属资源文件应随包安装")
	assert.Equal(t, exportImportAsset, string(got), "附属资源文件内容应一致")

	// 7) 导入后的服务确实收录了这本技能。
	entries := dst.List("")
	require.Len(t, entries, 1, "目标服务应有 1 本技能")
	assert.Equal(t, "round-trip-skill", entries[0].Name)
	assert.True(t, entries[0].Usable, "导入的技能应默认可用")

	// 8) 导入不应该在目标根目录里留下临时文件。
	for _, dir := range listRootDirs(t, dstRoot) {
		entries, err := os.ReadDir(filepath.Join(dstRoot, dir))
		require.NoError(t, err)
		for _, entry := range entries {
			assert.False(t, strings.Contains(entry.Name(), ".tmp"),
				"导入后残留了临时文件: %s", entry.Name())
		}
	}
}

// TestImportRejectsMalformedArchive 验证损坏/非法的压缩包被明确拒绝，
// 且目标服务**完全不受影响**。
//
// 表驱动覆盖：空包、纯文本（不是 zip）、截断的 zip、
// 合法 zip 但没有 SKILL.md、SKILL.md 的技能名是路径穿越、
// 以及 zip 条目路径本身是路径穿越。
//
// 每种情况都断言：
//   - 返回**明确的错误**（错误信息非空）；
//   - 目标服务里**没有**多出任何技能；
//   - 目标根目录里**没有**残留目录；
//   - 已有的技能内容**没有被改动**。
func TestImportRejectsMalformedArchive(t *testing.T) {
	validSKILL := "---\nname: good-skill\ndescription: 正常技能。\nversion: 1.0.0\nlicense: MIT\nplatforms: [linux, macos, windows]\n---\n\n正文。\n"
	evilNameSKILL := "---\nname: ../../evil\ndescription: 穿越名字。\nversion: 1.0.0\n---\n\n正文。\n"

	// 造一个完整合法的 zip，用于派生「截断」版本。
	goodZip := makeZipBytes(t, [][2]string{{"good-skill/SKILL.md", validSKILL}})

	cases := []struct {
		name string
		data []byte
	}{
		{"空数据", nil},
		{"纯文本（不是 zip）", []byte("这不是一个 zip 文件，只是一段文字。")},
		{"截断的 zip", goodZip[:len(goodZip)/2]},
		{"zip 里没有 SKILL.md", makeZipBytes(t, [][2]string{{"random/readme.txt", "随便写点什么"}})},
		{"SKILL.md 的技能名是路径穿越", makeZipBytes(t, [][2]string{{"evil/SKILL.md", evilNameSKILL}})},
		{"zip 条目路径是路径穿越", makeZipBytes(t, [][2]string{{"../evil.txt", "逃逸内容"}})},
		{"zip 条目是绝对路径", makeZipBytes(t, [][2]string{{"/etc/passwd", "逃逸内容"}})},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst, dstRoot := newExportImportService(t)

			// 先放一本已有技能，用来验证它不受失败的导入影响。
			existing, err := dst.Create(CreateInput{
				Name: "existing-skill", Description: "已有技能。", Body: "已有正文。", Category: "keep",
			})
			require.NoError(t, err)
			before, err := os.ReadFile(filepath.Join(existing.Dir, "SKILL.md"))
			require.NoError(t, err)
			dirsBefore := listRootDirs(t, dstRoot)

			// 导入坏包：必须失败。
			installed, err := dst.Import(tc.data, "imported")
			require.Error(t, err, "损坏的压缩包必须被拒绝")
			assert.Nil(t, installed, "失败的导入不应返回技能")
			assert.NotEmpty(t, err.Error(), "错误信息不应为空")

			// 目标服务不应多出任何技能。
			entries := dst.List("")
			require.Len(t, entries, 1, "目标服务不应多出技能: %#v", entries)
			assert.Equal(t, "existing-skill", entries[0].Name, "已有的技能应保留")

			// 已有技能的内容不能被改动。
			after, err := os.ReadFile(filepath.Join(existing.Dir, "SKILL.md"))
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "失败的导入不得改动已有技能")

			// 目标根目录里不得残留目录。
			assert.ElementsMatch(t, dirsBefore, listRootDirs(t, dstRoot),
				"失败的导入不应留下残留目录")

			// 残留目录里也不该有半截技能文件。
			for _, dir := range listRootDirs(t, dstRoot) {
				sub, err := os.ReadDir(filepath.Join(dstRoot, dir))
				require.NoError(t, err)
				for _, entry := range sub {
					assert.False(t, strings.Contains(entry.Name(), ".tmp"),
						"失败的导入残留了临时文件: %s", entry.Name())
				}
			}
		})
	}
}

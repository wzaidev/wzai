package skills

// 技能系统测试：frontmatter 解析、目录发现、平台过滤、CRUD、检索、
// zip 安装（含 zip-slip 拒绝）与禁用状态持久化。

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// obsidianFixture 是与 reference/hermes-agent-main/skills/note-taking/obsidian/SKILL.md
// 同构的 frontmatter 样例（嵌套 metadata.hermes + 行内列表 + 注释）。
const obsidianFixture = `---
name: obsidian
description: Read, search, create, and edit notes in the Obsidian vault. # 行尾注释
version: 1.0.0
author: Teknium (teknium1), Hermes Agent
license: MIT
platforms: [linux, macos, windows]
# 整行注释
metadata:
  hermes:
    tags: [Obsidian, Notes, Markdown, Vault]
    related_skills: []
---

# Obsidian Vault

Use this skill for filesystem-first Obsidian vault work.
`

// blockListFixture 覆盖块列表、引号标量与布尔。
const blockListFixture = `---
name: sdlc-review
description: Review Kanban handoffs and route verified outcomes.
version: 1.1.0
license: MIT
platforms: [linux, macos, windows]
requires:
  - kanban_show
  - kanban_comment
enabled: false
environments:
  - kanban
---

正文
`

func TestParseFrontmatter_NestedAndInline(t *testing.T) {
	fm, body := ParseFrontmatter(obsidianFixture)
	if got := fm["name"]; got != "obsidian" {
		t.Fatalf("name = %v", got)
	}
	if got := fm["description"]; got != "Read, search, create, and edit notes in the Obsidian vault." {
		t.Fatalf("description 行尾注释应被去掉: %v", got)
	}
	platforms, ok := fm["platforms"].([]string)
	if !ok || len(platforms) != 3 || platforms[0] != "linux" {
		t.Fatalf("platforms = %#v", fm["platforms"])
	}
	meta, ok := fm["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("metadata 应为映射: %#v", fm["metadata"])
	}
	hermes, ok := meta["hermes"].(map[string]any)
	if !ok {
		t.Fatalf("metadata.hermes 应为映射: %#v", meta["hermes"])
	}
	tags, ok := hermes["tags"].([]string)
	if !ok || len(tags) != 4 || tags[1] != "Notes" {
		t.Fatalf("hermes.tags = %#v", hermes["tags"])
	}
	if related, ok := hermes["related_skills"].([]string); !ok || len(related) != 0 {
		t.Fatalf("空列表应解析为空切片: %#v", hermes["related_skills"])
	}
	if !strings.HasPrefix(body, "# Obsidian Vault") {
		t.Fatalf("正文应以标题开头: %q", body[:30])
	}
	if strings.Contains(body, "---") {
		t.Fatalf("正文不应包含围栏: %q", body)
	}
}

func TestParseFrontmatter_BlockListAndBooleans(t *testing.T) {
	fm, _ := ParseFrontmatter(blockListFixture)
	requires, ok := fm["requires"].([]string)
	if !ok || len(requires) != 2 || requires[1] != "kanban_comment" {
		t.Fatalf("requires = %#v", fm["requires"])
	}
	if fm["enabled"] != false {
		t.Fatalf("enabled 应解析为布尔 false: %#v", fm["enabled"])
	}
	envs, ok := fm["environments"].([]string)
	if !ok || len(envs) != 1 || envs[0] != "kanban" {
		t.Fatalf("environments = %#v", fm["environments"])
	}
}

func TestParseFrontmatter_Malformed(t *testing.T) {
	// 没有围栏：整体作为正文。
	fm, body := ParseFrontmatter("name: x\n正文")
	if len(fm) != 0 || body != "name: x\n正文" {
		t.Fatalf("无围栏应返回空 frontmatter: %#v / %q", fm, body)
	}
	// 围栏未闭合。
	fm2, body2 := ParseFrontmatter("---\nname: x\n没有结束")
	if len(fm2) != 0 || body2 != "---\nname: x\n没有结束" {
		t.Fatalf("未闭合围栏应整体回退为正文")
	}
	// 空输入。
	fm3, body3 := ParseFrontmatter("")
	if len(fm3) != 0 || body3 != "" {
		t.Fatalf("空输入: %#v %q", fm3, body3)
	}
	// 值里的 URL 不应被当作嵌套映射键。
	fm4, _ := ParseFrontmatter("---\nname: x\nhomepage: https://example.com/a:b\n---\nbody")
	if fm4["homepage"] != "https://example.com/a:b" {
		t.Fatalf("URL 值解析错误: %#v", fm4["homepage"])
	}
	// 带引号的描述保留逗号与冒号。
	fm5, _ := ParseFrontmatter("---\nname: \"x, y\"\ndescription: 'a: b, c'\n---\n")
	if fm5["name"] != "x, y" || fm5["description"] != "a: b, c" {
		t.Fatalf("引号解析错误: %#v", fm5)
	}
}

func TestParseFrontmatter_BOMAndListMap(t *testing.T) {
	// Windows 编辑器常见的 UTF-8 BOM。
	content := "\ufeff---\nname: bom-test\ndescription: x\n---\nbody"
	fm, body := ParseFrontmatter(content)
	if fm["name"] != "bom-test" || body != "body" {
		t.Fatalf("BOM 应被剥离: %#v %q", fm, body)
	}
	// required_credential_files 这类映射列表应被跳过而不是卡死。
	withMapList := "---\nname: gw\ndescription: x\nrequired_credential_files:\n  - path: a.json\n    description: t\n  - path: b.json\n    description: u\n---\nbody"
	fm2, body2 := ParseFrontmatter(withMapList)
	if fm2["name"] != "gw" || body2 != "body" {
		t.Fatalf("映射列表应被跳过: %#v %q", fm2, body2)
	}
}

func TestPlatformFilter(t *testing.T) {
	if !matchesPlatformList(nil, "windows") {
		t.Fatal("空平台列表应全平台可用")
	}
	if !matchesPlatformList([]string{"linux", "macos", "windows"}, "windows") {
		t.Fatal("windows 应命中")
	}
	if !matchesPlatformList([]string{"macos"}, "darwin") {
		t.Fatal("macos 应映射到 darwin")
	}
	if matchesPlatformList([]string{"macos"}, "windows") {
		t.Fatal("macos 不应命中 windows")
	}
	if !matchesPlatformList([]string{"win32"}, "windows") {
		t.Fatal("win32 应映射到 windows")
	}
}

// newTestService 在临时目录创建服务并写入两个技能。
func newTestService(t *testing.T) *Service {
	t.Helper()
	root := t.TempDir()
	svc := New(root, filepath.Join(root, "..", "skills_state.json"))
	writeSkill(t, filepath.Join(root, "note-taking", "obsidian", "SKILL.md"), obsidianFixture)
	writeSkill(t, filepath.Join(root, "flat-only", "SKILL.md"), strings.Replace(obsidianFixture, "obsidian", "flat-only", 1))
	return svc
}

func writeSkill(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscovery_CategoryNesting(t *testing.T) {
	svc := newTestService(t)
	entries := svc.List("")
	if len(entries) != 2 {
		t.Fatalf("应发现 2 个技能: %#v", entries)
	}
	byName := map[string]Entry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	obsidian, ok := byName["obsidian"]
	if !ok {
		t.Fatalf("应发现 obsidian: %#v", byName)
	}
	if obsidian.Category != "note-taking" {
		t.Fatalf("obsidian 分类应为 note-taking: %q", obsidian.Category)
	}
	if !obsidian.Usable {
		t.Fatal("obsidian 默认可用")
	}
	if byName["flat-only"].Category != "" {
		t.Fatalf("扁平技能分类应为空: %#v", byName["flat-only"])
	}
	if cat := svc.List("note-taking"); len(cat) != 1 || cat[0].Name != "obsidian" {
		t.Fatalf("按分类过滤失败: %#v", cat)
	}
	// Get 支持名字与相对路径。
	if skill, err := svc.Get("obsidian"); err != nil || skill.Body == "" {
		t.Fatalf("Get 失败: %v", err)
	}
	if _, err := svc.Get("no-such"); err == nil {
		t.Fatal("Get 不存在的技能应报错")
	}
}

func TestDiscovery_SkipsUnderscoreAndDot(t *testing.T) {
	root := t.TempDir()
	svc := New(root, filepath.Join(root, "state.json"))
	writeSkill(t, filepath.Join(root, "_archive", "x", "SKILL.md"), obsidianFixture)
	writeSkill(t, filepath.Join(root, ".hidden", "y", "SKILL.md"), obsidianFixture)
	writeSkill(t, filepath.Join(root, "real", "SKILL.md"), obsidianFixture)
	if entries := svc.List(""); len(entries) != 1 || entries[0].Name != "obsidian" {
		t.Fatalf("应只发现 real 下的技能: %#v", entries)
	}
}

func TestCreateUpdateDeleteRoundTrip(t *testing.T) {
	svc := newTestService(t)
	created, err := svc.Create(CreateInput{
		Name:        "代码评审",
		Description: "逐文件评审 Go 代码变更。",
		Category:    "devops",
		Body:        "# 代码评审\n\n1. 读 diff\n2. 给意见",
		Requires:    []string{"read_file", " patch "},
		Tags:        []string{"评审", "Go", "评审"},
	})
	if err != nil {
		t.Fatalf("Create 失败: %v", err)
	}
	if created.Category != "devops" {
		t.Fatalf("分类应为 devops: %q", created.Category)
	}
	if created.Requires[0] != "read_file" || len(created.Requires) != 2 {
		t.Fatalf("requires 清洗失败: %#v", created.Requires)
	}
	if len(created.Tags) != 2 {
		t.Fatalf("tags 应去重: %#v", created.Tags)
	}

	// 磁盘文件可被重新解析。
	raw, err := os.ReadFile(created.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "name: 代码评审") {
		t.Fatalf("frontmatter 应包含名字: %s", raw)
	}

	// 重复创建报错。
	if _, err := svc.Create(CreateInput{Name: "代码评审", Description: "x"}); err == nil {
		t.Fatal("重复创建应报错")
	}

	// Update 只改 body，frontmatter 其余字段保留。
	updated, err := svc.Update("代码评审", UpdateInput{Body: strPtr("新正文")})
	if err != nil {
		t.Fatalf("Update 失败: %v", err)
	}
	if updated.Body != "新正文" {
		t.Fatalf("正文应更新: %q", updated.Body)
	}
	if updated.Description != "逐文件评审 Go 代码变更。" {
		t.Fatalf("描述应保留: %q", updated.Description)
	}
	if len(updated.Requires) != 2 {
		t.Fatalf("requires 应保留: %#v", updated.Requires)
	}

	// Update 描述。
	updated2, err := svc.Update("代码评审", UpdateInput{Description: strPtr("新描述")})
	if err != nil || updated2.Description != "新描述" {
		t.Fatalf("描述更新失败: %v %q", err, updated2.Description)
	}
	// 描述更新后正文仍保留。
	if updated2.Body != "新正文" {
		t.Fatalf("正文应保留: %q", updated2.Body)
	}

	// Delete 移除目录与分类目录。
	if err := svc.Delete("代码评审"); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	if _, err := os.Stat(created.Dir); !os.IsNotExist(err) {
		t.Fatalf("技能目录应被删除: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(created.Dir)); !os.IsNotExist(err) {
		t.Fatalf("空分类目录应被删除: %v", err)
	}
	if entries := svc.List(""); len(entries) != 2 {
		t.Fatalf("删除后应剩 2 个技能: %d", len(entries))
	}
}

func TestSearch(t *testing.T) {
	svc := newTestService(t)
	hits := svc.Search("obsidian", 10)
	if len(hits) == 0 {
		t.Fatal("应命中 obsidian")
	}
	if !strings.Contains(hits[0].Snippet, "Obsidian") && hits[0].Snippet == "" {
		t.Fatalf("应返回摘要片段: %q", hits[0].Snippet)
	}
	// 正文命中。
	if hits := svc.Search("filesystem-first", 10); len(hits) == 0 {
		t.Fatal("正文命中失败")
	}
	// 大小写不敏感。
	if hits := svc.Search("OBSIDIAN", 10); len(hits) == 0 {
		t.Fatal("大小写不敏感匹配失败")
	}
	if hits := svc.Search("绝对不存在的内容xyz", 10); len(hits) != 0 {
		t.Fatalf("不应命中: %#v", hits)
	}
}

func TestZipInstallRejectsTraversal(t *testing.T) {
	svc := newTestService(t)
	// 构造含 ../ 的恶意 zip。
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("../evil/SKILL.md")
	w.Write([]byte("---\nname: evil\ndescription: x\n---\nbody"))
	zw.Close()
	if _, err := svc.InstallFromZip(buf.Bytes(), ""); err == nil {
		t.Fatal("zip-slip 应被拒绝")
	}
	// 绝对路径条目也应被拒绝。
	buf2 := &bytes.Buffer{}
	zw2 := zip.NewWriter(buf2)
	w2, _ := zw2.Create("/abs/SKILL.md")
	w2.Write([]byte("---\nname: abs\ndescription: x\n---\nbody"))
	zw2.Close()
	if _, err := svc.InstallFromZip(buf2.Bytes(), ""); err == nil {
		t.Fatal("绝对路径条目应被拒绝")
	}
}

func TestZipInstallRoundTrip(t *testing.T) {
	svc := newTestService(t)
	created, err := svc.Create(CreateInput{
		Name:        "export-me",
		Description: "可导出的技能。",
		Category:    "utils",
		Body:        "# Export me",
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := svc.Export("export-me")
	if err != nil {
		t.Fatalf("Export 失败: %v", err)
	}
	// 导出到另一个空服务再安装。
	other := New(filepath.Join(t.TempDir(), "skills"), filepath.Join(t.TempDir(), "state.json"))
	installed, err := other.InstallFromZip(data, "")
	if err != nil {
		t.Fatalf("InstallFromZip 失败: %v", err)
	}
	if installed.Name != "export-me" {
		t.Fatalf("安装的技能名错误: %q", installed.Name)
	}
	if installed.Category != "utils" {
		t.Fatalf("frontmatter 分类应保留: %q", installed.Category)
	}
	body, err := os.ReadFile(filepath.Join(installed.Dir, "SKILL.md"))
	if err != nil || !strings.Contains(string(body), "# Export me") {
		t.Fatalf("正文应随包安装: %v", err)
	}
	if _, err := other.InstallFromZip(data, ""); err == nil {
		t.Fatal("重复安装应报错")
	}
	_ = created
}

func TestInstallFromDir(t *testing.T) {
	svc := newTestService(t)
	src := t.TempDir()
	writeSkill(t, filepath.Join(src, "SKILL.md"), strings.Replace(obsidianFixture, "obsidian", "copied", 1))
	writeSkill(t, filepath.Join(src, "scripts", "run.sh"), "#!/bin/sh\n")
	installed, err := svc.InstallFromDir(src, "imported")
	if err != nil {
		t.Fatalf("InstallFromDir 失败: %v", err)
	}
	if installed.Name != "copied" {
		t.Fatalf("名字错误: %q", installed.Name)
	}
	if _, err := os.Stat(filepath.Join(installed.Dir, "scripts", "run.sh")); err != nil {
		t.Fatalf("附带文件应一起复制: %v", err)
	}
	if _, err := os.Stat(filepath.Join(src, "scripts", "run.sh")); err != nil {
		t.Fatal("源目录不应被移动")
	}
}

func TestDisabledStatePersistence(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(root, "data", "skills_state.json")
	svc := New(filepath.Join(root, "skills"), statePath)
	writeSkill(t, filepath.Join(root, "skills", "a", "SKILL.md"), obsidianFixture)

	// 默认可用。
	if !svc.IsEnabled("obsidian") {
		t.Fatal("默认应可用")
	}
	// 禁用并持久化。
	if ok, err := svc.Toggle("obsidian", false); err != nil || ok {
		t.Fatalf("Toggle 失败: %v", err)
	}
	if svc.IsEnabled("obsidian") {
		t.Fatal("禁用后应不可用")
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("状态文件应存在: %v", err)
	}
	if names := svc.DisabledNames(); len(names) != 1 || names[0] != "obsidian" {
		t.Fatalf("禁用列表错误: %#v", names)
	}
	// 重新打开服务（模拟重启）后禁用状态仍在。
	svc2 := New(filepath.Join(root, "skills"), statePath)
	if svc2.IsEnabled("obsidian") {
		t.Fatal("重启后禁用状态应保留")
	}
	// 重新启用。
	if ok, err := svc2.Toggle("obsidian", true); err != nil || !ok {
		t.Fatalf("重新启用失败: %v", err)
	}
	if !svc2.IsEnabled("obsidian") {
		t.Fatal("重新启用后应可用")
	}
	// 使用统计。
	svc2.MarkUsed("obsidian")
	svc2.MarkUsed("obsidian")
	if usage := svc2.UsageOf("obsidian"); usage.Count != 2 {
		t.Fatalf("使用次数应为 2: %#v", usage)
	}
	// 平台不匹配的技能不可用。
	writeSkill(t, filepath.Join(root, "skills", "mac-only", "SKILL.md"),
		strings.Replace(obsidianFixture, "platforms: [linux, macos, windows]", "platforms: [macos]", 1))
	if entries := svc2.List(""); len(entries) != 2 {
		t.Fatalf("应发现 2 个技能: %d", len(entries))
	}
	for _, e := range svc2.List("") {
		if e.Name == "mac-only" && e.Usable {
			t.Fatal("macos 技能在 windows 上应不可用")
		}
	}
}

func TestIndexBlock(t *testing.T) {
	root := t.TempDir()
	svc := New(filepath.Join(root, "skills"), filepath.Join(root, "state.json"))
	if svc.IndexBlock(20) != "" {
		t.Fatal("空目录应返回空索引")
	}
	writeSkill(t, filepath.Join(root, "skills", "note-taking", "obsidian", "SKILL.md"), obsidianFixture)
	writeSkill(t, filepath.Join(root, "skills", "flat-only", "SKILL.md"), strings.Replace(obsidianFixture, "obsidian", "flat-only", 1))
	block := svc.IndexBlock(20)
	lines := strings.Split(strings.TrimSpace(block), "\n")
	if len(lines) != 2 {
		t.Fatalf("索引应有 2 行: %q", block)
	}
	if !strings.Contains(block, "note-taking] obsidian") {
		t.Fatalf("索引应带分类前缀: %q", block)
	}
	if !strings.Contains(block, "flat-only —") {
		t.Fatalf("扁平技能应无分类前缀: %q", block)
	}
	if limited := svc.IndexBlock(1); !strings.Contains(limited, "另有 1 个技能") {
		t.Fatalf("超出上限应提示: %q", limited)
	}
}

func TestRenderParseRoundTrip(t *testing.T) {
	raw := map[string]any{
		"name":        "round-trip",
		"description": "含冒号: 与 [方括号] 的描述",
		"version":     "1.2.3",
		"platforms":   []string{"linux", "windows"},
		"enabled":     true,
		"metadata": map[string]any{
			"hermes": map[string]any{
				"tags": []string{"a", "b"},
			},
		},
	}
	rendered := RenderSkillFile(raw, "# 正文\n")
	fm, body := ParseFrontmatter(rendered)
	if fm["name"] != "round-trip" {
		t.Fatalf("name 回读失败: %#v", fm["name"])
	}
	if fm["description"] != "含冒号: 与 [方括号] 的描述" {
		t.Fatalf("description 回读失败: %#v", fm["description"])
	}
	platforms, ok := fm["platforms"].([]string)
	if !ok || len(platforms) != 2 {
		t.Fatalf("platforms 回读失败: %#v", fm["platforms"])
	}
	if body != "# 正文\n" && strings.TrimSpace(body) != "# 正文" {
		t.Fatalf("正文回读失败: %q", body)
	}
	meta := asMap(asMap(fm["metadata"])["hermes"])
	if tags := asStringList(meta["tags"]); len(tags) != 2 {
		t.Fatalf("嵌套 tags 回读失败: %#v", meta)
	}
	// 布尔字段。
	if fm["enabled"] != true {
		t.Fatalf("enabled 回读失败: %#v", fm["enabled"])
	}
}

func strPtr(s string) *string { return &s }

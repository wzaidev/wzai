package tools

// 技能工具（skill_*）测试：用内存版 SkillsAccess 覆盖
// 参数校验、结果构造与"无分页全文返回"语义。

import (
	"fmt"
	"strings"
	"testing"

	"github.com/maibot/maibot/internal/skills"
)

// fakeSkillService 是 SkillsAccess 的内存实现。
type fakeSkillService struct {
	entries    []skills.Entry
	byName     map[string]*skills.Skill
	created    []skills.CreateInput
	updated    []string
	deleted    []string
	used       []string
	failDelete bool
}

func newFakeSkillService() *fakeSkillService {
	return &fakeSkillService{byName: map[string]*skills.Skill{}}
}

func (f *fakeSkillService) put(name, description, body string, usable bool) {
	entry := skills.Entry{Name: name, Description: description, Enabled: true, Usable: usable}
	f.entries = append(f.entries, entry)
	f.byName[name] = &skills.Skill{Frontmatter: skills.Frontmatter{Name: name, Description: description}, Body: body}
}

func (f *fakeSkillService) List(category string) []skills.Entry {
	if category == "" {
		return f.entries
	}
	out := make([]skills.Entry, 0, len(f.entries))
	for _, e := range f.entries {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out
}

func (f *fakeSkillService) Available() []skills.Entry {
	out := make([]skills.Entry, 0, len(f.entries))
	for _, e := range f.entries {
		if e.Usable {
			out = append(out, e)
		}
	}
	return out
}

func (f *fakeSkillService) Get(name string) (*skills.Skill, error) {
	if s, ok := f.byName[name]; ok {
		return s, nil
	}
	return nil, fmt.Errorf("没有找到技能 %q", name)
}

func (f *fakeSkillService) Search(query string, limit int) []skills.SearchResult {
	return nil
}

func (f *fakeSkillService) Create(input skills.CreateInput) (*skills.Skill, error) {
	if input.Name == "dup" {
		return nil, fmt.Errorf("技能 %q 已存在，请用 skill_update 改进它", input.Name)
	}
	f.created = append(f.created, input)
	f.put(input.Name, input.Description, input.Body, true)
	return f.byName[input.Name], nil
}

func (f *fakeSkillService) Update(name string, input skills.UpdateInput) (*skills.Skill, error) {
	s, ok := f.byName[name]
	if !ok {
		return nil, fmt.Errorf("没有找到技能 %q", name)
	}
	if input.Body != nil {
		s.Body = *input.Body
	}
	f.updated = append(f.updated, name)
	return s, nil
}

func (f *fakeSkillService) Delete(name string) error {
	if f.failDelete {
		return fmt.Errorf("拒绝删除")
	}
	if _, ok := f.byName[name]; !ok {
		return fmt.Errorf("没有找到技能 %q", name)
	}
	delete(f.byName, name)
	f.deleted = append(f.deleted, name)
	return nil
}

func (f *fakeSkillService) Toggle(name string, enabled bool) (bool, error) { return enabled, nil }

func (f *fakeSkillService) MarkUsed(name string) { f.used = append(f.used, name) }

func TestHandleSkillList(t *testing.T) {
	fake := newFakeSkillService()
	fake.put("obsidian", "整理笔记", "# Obsidian", true)
	fake.put("mac-only", "macOS 专用", "# Mac", false)
	ctx := &RuntimeContext{Skills: fake}

	result := HandleSkillList(ctx, Invocation{ToolName: "skill_list", Arguments: map[string]any{}})
	if !result.Success {
		t.Fatalf("应成功: %s", result.ErrorMessage)
	}
	if !strings.Contains(result.Content, "obsidian") || !strings.Contains(result.Content, "整理笔记") {
		t.Fatalf("应列出名字与描述: %s", result.Content)
	}
	if !strings.Contains(result.Content, "平台不匹配") {
		t.Fatalf("不可用技能应标注: %s", result.Content)
	}

	// 无技能时的提示。
	empty := newFakeSkillService()
	res2 := HandleSkillList(&RuntimeContext{Skills: empty}, Invocation{ToolName: "skill_list"})
	if !res2.Success || !strings.Contains(res2.Content, "skill_create") {
		t.Fatalf("空列表应引导创建: %s", res2.Content)
	}

	// 未注入能力。
	res3 := HandleSkillList(&RuntimeContext{}, Invocation{ToolName: "skill_list"})
	if res3.Success {
		t.Fatal("未注入技能能力应失败")
	}
}

func TestHandleSkillView_FullBodyNoPagination(t *testing.T) {
	fake := newFakeSkillService()
	longBody := strings.Repeat("步骤行。\n", 500) // 远超任何分页阈值
	fake.put("deploy", "部署文档站", longBody, true)
	ctx := &RuntimeContext{Skills: fake}

	result := HandleSkillView(ctx, Invocation{ToolName: "skill_view", Arguments: map[string]any{"name": "deploy"}})
	if !result.Success {
		t.Fatalf("应成功: %s", result.ErrorMessage)
	}
	// 全文返回：内容长度必须接近原文（无分页截断）。
	if len([]rune(result.Content)) < len([]rune(longBody)) {
		t.Fatalf("skill_view 必须返回全文（无 offset/limit 分页）: %d < %d", len([]rune(result.Content)), len([]rune(longBody)))
	}
	if !strings.Contains(result.Content, "严格执行") {
		t.Fatalf("应包含照做指令: %s", result.Content[:120])
	}
	if !strings.Contains(result.Content, longBody[:12]) {
		t.Fatal("正文应原样包含")
	}
	if len(fake.used) != 1 || fake.used[0] != "deploy" {
		t.Fatalf("应记录使用: %v", fake.used)
	}

	// 缺参数 / 不存在。
	if r := HandleSkillView(ctx, Invocation{ToolName: "skill_view"}); r.Success {
		t.Fatal("缺 name 应失败")
	}
	if r := HandleSkillView(ctx, Invocation{ToolName: "skill_view", Arguments: map[string]any{"name": "nope"}}); r.Success {
		t.Fatal("不存在的技能应失败")
	}
}

func TestHandleSkillCreateAndUpdate(t *testing.T) {
	fake := newFakeSkillService()
	ctx := &RuntimeContext{Skills: fake}

	created := HandleSkillCreate(ctx, Invocation{ToolName: "skill_create", Arguments: map[string]any{
		"name":        "git-热修复",
		"description": "从 master 拉热修复分支并发布。",
		"body":        "# 步骤\n1. git checkout -b hotfix",
		"requires":    "terminal, read_file",
		"category":    "devops",
	}})
	if !created.Success {
		t.Fatalf("创建应成功: %s", created.ErrorMessage)
	}
	if len(fake.created) != 1 {
		t.Fatal("应调用 Create")
	}
	input := fake.created[0]
	if len(input.Requires) != 2 || input.Requires[0] != "terminal" {
		t.Fatalf("requires 应按逗号拆分: %#v", input.Requires)
	}
	if input.Category != "devops" {
		t.Fatalf("category 应透传: %q", input.Category)
	}

	// 重复创建。
	dup := HandleSkillCreate(ctx, Invocation{ToolName: "skill_create", Arguments: map[string]any{
		"name": "dup", "description": "x",
	}})
	if dup.Success {
		t.Fatal("重复创建应失败")
	}

	// 缺参数。
	if r := HandleSkillCreate(ctx, Invocation{ToolName: "skill_create", Arguments: map[string]any{"name": "x"}}); r.Success {
		t.Fatal("缺 description 应失败")
	}

	// 更新正文。
	body := "新正文"
	updated := HandleSkillUpdate(ctx, Invocation{ToolName: "skill_update", Arguments: map[string]any{
		"name": "git-热修复", "body": body, "append": "补充：记得打 tag。",
	}})
	if !updated.Success {
		t.Fatalf("更新应成功: %s", updated.ErrorMessage)
	}
	if fake.byName["git-热修复"].Body != body {
		t.Fatalf("正文应更新: %q", fake.byName["git-热修复"].Body)
	}

	// 什么都没提供。
	if r := HandleSkillUpdate(ctx, Invocation{ToolName: "skill_update", Arguments: map[string]any{"name": "git-热修复"}}); r.Success {
		t.Fatal("无更新字段应失败")
	}
}

func TestHandleSkillDelete(t *testing.T) {
	fake := newFakeSkillService()
	fake.put("gone", "x", "y", true)
	ctx := &RuntimeContext{Skills: fake}

	result := HandleSkillDelete(ctx, Invocation{ToolName: "skill_delete", Arguments: map[string]any{"name": "gone"}})
	if !result.Success || len(fake.deleted) != 1 {
		t.Fatalf("删除应成功: %v", result.ErrorMessage)
	}
	if r := HandleSkillDelete(ctx, Invocation{ToolName: "skill_delete", Arguments: map[string]any{"name": "gone"}}); r.Success {
		t.Fatal("删除不存在的技能应失败")
	}
}

func TestSplitCommaList(t *testing.T) {
	got := splitCommaList("a, b，c、 d")
	if len(got) != 4 || got[0] != "a" || got[3] != "d" {
		t.Fatalf("中英文逗号都应拆分: %#v", got)
	}
	if splitCommaList("  ") != nil {
		t.Fatal("空串应返回 nil")
	}
}

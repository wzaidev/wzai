package tools

// 本文件实现技能（skills）内置工具：skill_list / skill_view / skill_create /
// skill_update / skill_delete。
//
// 对齐 reference/hermes-agent-main/tools/skills_tool.py 的语义：
//   - 技能是"指令性"内容（SKILL.md 的 Markdown 正文），没有 offset/limit 分页——
//     模型必须整篇读完再照做（见 tools/AGENTS.md：no pagination on instructional tools）。
//   - skill_view 返回全文并附带一条"照做"指令，让模型把技能当成操作规程执行。
//   - skill_create / skill_update 构成"用中学、学后存"的自我改进回路：
//     模型总结出可复用的流程后写成技能，下次直接 skill_view 复用。
//
// 技能服务通过 RuntimeContext.Skills 注入（app 层接 internal/skills.Service）。

import (
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/skills"
)

// SkillsAccess 是技能系统在工具层的能力接口。
type SkillsAccess interface {
	// List 列出技能；category 为空表示全部分类。
	List(category string) []skills.Entry
	// Available 返回当前可用（启用且平台匹配）的技能。
	Available() []skills.Entry
	// Get 读取完整技能（frontmatter + 正文）。
	Get(name string) (*skills.Skill, error)
	// Search 关键词检索，返回带摘要的命中。
	Search(query string, limit int) []skills.SearchResult
	// Create 创建技能。
	Create(input skills.CreateInput) (*skills.Skill, error)
	// Update 更新技能；只设置需要修改的字段。
	Update(name string, input skills.UpdateInput) (*skills.Skill, error)
	// Delete 删除技能。
	Delete(name string) error
	// Toggle 启用/禁用技能。
	Toggle(name string, enabled bool) (bool, error)
	// MarkUsed 记录一次使用。
	MarkUsed(name string)
}

// SkillServiceAdapter 把 *skills.Service 适配为 SkillsAccess（app 层装配用）。
type SkillServiceAdapter struct {
	Svc *skills.Service
}

var _ SkillsAccess = SkillServiceAdapter{}

// List 实现 SkillsAccess。
func (a SkillServiceAdapter) List(category string) []skills.Entry { return a.Svc.List(category) }

// Available 实现 SkillsAccess。
func (a SkillServiceAdapter) Available() []skills.Entry { return a.Svc.Available() }

// Get 实现 SkillsAccess。
func (a SkillServiceAdapter) Get(name string) (*skills.Skill, error) { return a.Svc.Get(name) }

// Search 实现 SkillsAccess。
func (a SkillServiceAdapter) Search(query string, limit int) []skills.SearchResult {
	return a.Svc.Search(query, limit)
}

// Create 实现 SkillsAccess。
func (a SkillServiceAdapter) Create(input skills.CreateInput) (*skills.Skill, error) {
	return a.Svc.Create(input)
}

// Update 实现 SkillsAccess。
func (a SkillServiceAdapter) Update(name string, input skills.UpdateInput) (*skills.Skill, error) {
	return a.Svc.Update(name, input)
}

// Delete 实现 SkillsAccess。
func (a SkillServiceAdapter) Delete(name string) error { return a.Svc.Delete(name) }

// Toggle 实现 SkillsAccess。
func (a SkillServiceAdapter) Toggle(name string, enabled bool) (bool, error) {
	return a.Svc.Toggle(name, enabled)
}

// MarkUsed 实现 SkillsAccess。
func (a SkillServiceAdapter) MarkUsed(name string) { a.Svc.MarkUsed(name) }

// ---------------------------------------------------------------------------
// 规格
// ---------------------------------------------------------------------------

// SkillListSpec 返回 skill_list 工具规格。
func SkillListSpec() Spec {
	return Spec{
		Name: "skill_list",
		Description: "列出可用的技能（skills）。技能是沉淀下来的操作规程；" +
			"调用 skill_view 读取完整内容后照做。可按分类过滤。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category": map[string]any{
					"type":        "string",
					"description": "可选。只列出该分类下的技能，例如 note-taking。",
				},
			},
		},
		Stage: StageAction,
	}
}

// SkillViewSpec 返回 skill_view 工具规格。
func SkillViewSpec() Spec {
	return Spec{
		Name: "skill_view",
		Description: "读取一个技能的完整内容（SKILL.md 全文）。使用某个技能前必须先读它：" +
			"内容里是具体的操作步骤与注意事项，读完按步骤执行。无分页，一次返回全文。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{
					"type":        "string",
					"description": "技能名（或分类/技能 路径），见 skill_list 的输出。",
				},
			},
			"required": []string{"name"},
		},
		Stage: StageAction,
	}
}

// SkillCreateSpec 返回 skill_create 工具规格。
func SkillCreateSpec() Spec {
	return Spec{
		Name: "skill_create",
		Description: "把你刚学会的、可重复的操作流程沉淀成技能。当用户教你做某件事、" +
			"或你摸索出一套有效步骤后调用；下次遇到同类任务先 skill_view 再照做。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{
					"type":        "string",
					"description": "技能短名，例如 deploy-docs 或 git-热修复。",
				},
				"description": map[string]any{
					"type":        "string",
					"description": "一句话说清这个技能做什么（建议 ≤60 字）。",
				},
				"category": map[string]any{
					"type":        "string",
					"description": "可选。分类目录，例如 devops。",
				},
				"body": map[string]any{
					"type":        "string",
					"description": "技能正文（Markdown）：写清楚步骤、示例与坑。留空则生成骨架。",
				},
				"requires": map[string]any{
					"type":        "string",
					"description": "可选。逗号分隔的工具名，说明本技能依赖哪些工具。",
				},
				"tags": map[string]any{
					"type":        "string",
					"description": "可选。逗号分隔的标签。",
				},
			},
			"required": []string{"name", "description"},
		},
		Stage: StageAction,
	}
}

// SkillUpdateSpec 返回 skill_update 工具规格。
func SkillUpdateSpec() Spec {
	return Spec{
		Name: "skill_update",
		Description: "改进已有技能：按本次执行的经验修正步骤、补充坑点或更新描述。" +
			"用 skill_view 读到的内容里有错或过时就改它。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{
					"type":        "string",
					"description": "技能名。",
				},
				"body": map[string]any{
					"type":        "string",
					"description": "新的完整正文（Markdown）。提供时替换原正文。",
				},
				"append": map[string]any{
					"type":        "string",
					"description": "可选。追加到正文末尾的经验/坑点段落。",
				},
				"description": map[string]any{
					"type":        "string",
					"description": "可选。新的描述。",
				},
			},
			"required": []string{"name"},
		},
		Stage: StageAction,
	}
}

// SkillDeleteSpec 返回 skill_delete 工具规格。
func SkillDeleteSpec() Spec {
	return Spec{
		Name:        "skill_delete",
		Description: "删除一个技能（连目录一起移除）。仅当技能确实没用了才调用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "技能名。"},
			},
			"required": []string{"name"},
		},
		Stage: StageAction,
	}
}

// ---------------------------------------------------------------------------
// 处理器
// ---------------------------------------------------------------------------

// skillAccess 从运行时取技能能力。
func skillAccess(ctx *RuntimeContext) SkillsAccess {
	if ctx == nil {
		return nil
	}
	return ctx.Skills
}

// HandleSkillList 执行 skill_list。
func HandleSkillList(ctx *RuntimeContext, inv Invocation) Result {
	access := skillAccess(ctx)
	if access == nil {
		return BuildFailure("skill_list", "技能能力未启用。", nil, nil)
	}
	category := strings.TrimSpace(getString(inv.Arguments, "category"))
	entries := access.List(category)
	if len(entries) == 0 {
		if category != "" {
			return BuildSuccess("skill_list", fmt.Sprintf("分类 %q 下没有技能。", category), map[string]any{"count": 0}, nil)
		}
		return BuildSuccess("skill_list", "还没有任何技能。用 skill_create 把可复用的流程沉淀下来。", map[string]any{"count": 0}, nil)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "共 %d 个技能：\n", len(entries))
	structured := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		status := ""
		switch {
		case !entry.Usable && !entry.Enabled:
			status = "（已禁用）"
		case !entry.Usable:
			status = "（平台不匹配）"
		}
		if entry.Category != "" {
			fmt.Fprintf(&b, "- [%s] %s — %s%s\n", entry.Category, entry.Name, entry.Description, status)
		} else {
			fmt.Fprintf(&b, "- %s — %s%s\n", entry.Name, entry.Description, status)
		}
		structured = append(structured, map[string]any{
			"name":     entry.Name,
			"category": entry.Category,
			"usable":   entry.Usable,
			"enabled":  entry.Enabled,
			"version":  entry.Version,
		})
	}
	return BuildSuccess("skill_list", b.String(), map[string]any{"count": len(entries), "skills": structured}, nil)
}

// HandleSkillView 执行 skill_view：返回 SKILL.md 全文 + 照做指令。
//
// 无 offset/limit 分页：技能是指令性内容，必须整篇进入模型上下文。
func HandleSkillView(ctx *RuntimeContext, inv Invocation) Result {
	access := skillAccess(ctx)
	if access == nil {
		return BuildFailure("skill_view", "技能能力未启用。", nil, nil)
	}
	name := strings.TrimSpace(getString(inv.Arguments, "name"))
	if name == "" {
		return BuildFailure("skill_view", "需要提供技能名 name。先用 skill_list 查看可用技能。", nil, nil)
	}
	skill, err := access.Get(name)
	if err != nil {
		return BuildFailure("skill_view", err.Error(), nil, nil)
	}
	access.MarkUsed(skill.Name)
	var b strings.Builder
	b.WriteString("以下是技能的完整内容。请把正文当作操作规程严格执行；与当前任务相关时按步骤照做，遇到与本机不符的细节自行变通。\n\n")
	b.WriteString("---\n")
	b.WriteString("name: " + skill.Name + "\n")
	if skill.Description != "" {
		b.WriteString("description: " + skill.Description + "\n")
	}
	if skill.Version != "" {
		b.WriteString("version: " + skill.Version + "\n")
	}
	if len(skill.Requires) > 0 {
		b.WriteString("requires: [" + strings.Join(skill.Requires, ", ") + "]\n")
	}
	b.WriteString("---\n\n")
	b.WriteString(skill.Body)
	return BuildSuccess("skill_view", b.String(), map[string]any{
		"name":       skill.Name,
		"category":   skill.Category,
		"characters": len([]rune(skill.Body)),
	}, nil)
}

// HandleSkillCreate 执行 skill_create。
func HandleSkillCreate(ctx *RuntimeContext, inv Invocation) Result {
	access := skillAccess(ctx)
	if access == nil {
		return BuildFailure("skill_create", "技能能力未启用。", nil, nil)
	}
	name := strings.TrimSpace(getString(inv.Arguments, "name"))
	description := strings.TrimSpace(getString(inv.Arguments, "description"))
	if name == "" || description == "" {
		return BuildFailure("skill_create", "需要提供 name 与 description。", nil, nil)
	}
	body := getString(inv.Arguments, "body")
	created, err := access.Create(skills.CreateInput{
		Name:        name,
		Description: description,
		Body:        body,
		Category:    getString(inv.Arguments, "category"),
		Tags:        splitCommaList(getString(inv.Arguments, "tags")),
		Requires:    splitCommaList(getString(inv.Arguments, "requires")),
		Author:      "wzai",
	})
	if err != nil {
		return BuildFailure("skill_create", err.Error(), nil, nil)
	}
	return BuildSuccess("skill_create",
		fmt.Sprintf("已创建技能 %q（分类 %s）。下次遇到同类任务，先 skill_view 读取再照做；需要完善时用 skill_update。", created.Name, created.Category),
		map[string]any{"name": created.Name, "category": created.Category, "path": created.Path}, nil)
}

// HandleSkillUpdate 执行 skill_update（自我改进回路：执行经验回写技能）。
func HandleSkillUpdate(ctx *RuntimeContext, inv Invocation) Result {
	access := skillAccess(ctx)
	if access == nil {
		return BuildFailure("skill_update", "技能能力未启用。", nil, nil)
	}
	name := strings.TrimSpace(getString(inv.Arguments, "name"))
	if name == "" {
		return BuildFailure("skill_update", "需要提供技能名 name。", nil, nil)
	}
	body := getString(inv.Arguments, "body")
	appendText := getString(inv.Arguments, "append")
	description := getString(inv.Arguments, "description")
	if strings.TrimSpace(body) == "" && strings.TrimSpace(appendText) == "" && strings.TrimSpace(description) == "" {
		return BuildFailure("skill_update", "需要提供 body / append / description 之一。", nil, nil)
	}
	input := skills.UpdateInput{}
	if strings.TrimSpace(body) != "" {
		input.Body = &body
	}
	if strings.TrimSpace(appendText) != "" {
		input.AppendBody = appendText
	}
	if strings.TrimSpace(description) != "" {
		input.Description = &description
	}
	updated, err := access.Update(name, input)
	if err != nil {
		return BuildFailure("skill_update", err.Error(), nil, nil)
	}
	return BuildSuccess("skill_update",
		fmt.Sprintf("已更新技能 %q。这套经验下次会直接生效。", updated.Name),
		map[string]any{"name": updated.Name, "path": updated.Path}, nil)
}

// HandleSkillDelete 执行 skill_delete。
func HandleSkillDelete(ctx *RuntimeContext, inv Invocation) Result {
	access := skillAccess(ctx)
	if access == nil {
		return BuildFailure("skill_delete", "技能能力未启用。", nil, nil)
	}
	name := strings.TrimSpace(getString(inv.Arguments, "name"))
	if name == "" {
		return BuildFailure("skill_delete", "需要提供技能名 name。", nil, nil)
	}
	if err := access.Delete(name); err != nil {
		return BuildFailure("skill_delete", err.Error(), nil, nil)
	}
	return BuildSuccess("skill_delete", fmt.Sprintf("已删除技能 %q。", name), map[string]any{"name": name}, nil)
}

// splitCommaList 把 "a, b, c" 拆成列表（中文逗号也支持）。
func splitCommaList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	replaced := strings.NewReplacer("，", ",", "、", ",").Replace(raw)
	parts := strings.Split(replaced, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// compile-time 检查：处理器签名与 Handler 一致。
var (
	_ Handler = HandleSkillList
	_ Handler = HandleSkillView
	_ Handler = HandleSkillCreate
	_ Handler = HandleSkillUpdate
	_ Handler = HandleSkillDelete
)

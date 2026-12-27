package agent

// 本文件是面向宿主的「能力门面」（facade）：把 aperson 内部实现
// （notes / skills / triggers / authz）收敛为稳定的公开 DTO。
//
// 宿主（如 wzai 的 human 插件）只依赖 pkg/agent 的公开类型，
// 不直接触及 internal 包，内部重构不会破坏宿主。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/notes"
	"github.com/maibot/maibot/internal/skills"
	"github.com/maibot/maibot/internal/visibility"
)

// ---------------------------------------------------------------------------
// 笔记
// ---------------------------------------------------------------------------

// Note 是一条长期笔记。
type Note struct {
	ID         uint      `json:"id"`
	Kind       string    `json:"kind"`
	Content    string    `json:"content"`
	Tags       string    `json:"tags,omitempty"`
	Importance int       `json:"importance"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Scope 是这条笔记的可见域（public/session/private）。
	//
	// 守嘴机制（两轴模型）：可见域决定「谁能知道」，Quotable 决定
	// 「当前场合能不能说」。两者必须一起透传给宿主 —— 只给内容不给
	// 可见域，宿主就无法区分「这是公开笔记」和「这是别人的私聊笔记」。
	Scope string `json:"scope,omitempty"`
	// SessionID 是这条笔记绑定的会话（空表示全局笔记）。
	SessionID string `json:"session_id,omitempty"`
	// OwnerUserID 是这条笔记的归属人（私聊里的对话对象）。
	OwnerUserID string `json:"owner_user_id,omitempty"`
	// Quotable 表示这条笔记在当前场合能否**直接说出来**。
	//
	// 守嘴机制（两轴模型）：agent 心里「知道」不等于「能说」。
	// Quotable=false 的笔记是「知道但不能说」——宿主拿到它时可以用来
	// 理解上下文，但绝不能把原文打到聊天窗口里（尤其是群聊）。
	Quotable bool `json:"quotable"`
}

// AddNote 写入一条长期笔记（kind: fact/decision/todo/insight）。
func (r *Runtime) AddNote(ctx context.Context, kind, content, sessionID, tags string) (uint, error) {
	if err := r.checkAlive(); err != nil {
		return 0, err
	}
	// nil ctx 会让 GORM / 内核在深处 panic —— 门面层统一兜底。
	ctx = nonNilCtx(ctx)
	svc := r.sys.Notes()
	if svc == nil {
		return 0, fmt.Errorf("agent: 笔记服务未启用")
	}
	id, err := svc.Add(ctx, notes.ParseKind(kind), content, sessionID, tags, 3)
	if err != nil {
		return 0, fmt.Errorf("agent: 写入笔记失败: %w", err)
	}
	return id, nil
}

// ListNotes 列出笔记；query 非空时按关键词检索。
//
// 注意：这里**没有**传入发言场合，因此返回的笔记里可能包含私聊笔记，
// 且它们的 Quotable=false。宿主如果要把它显示给人看（例如命令输出），
// 应该改用 ListNotesForAudience 并按场合过滤。
func (r *Runtime) ListNotes(ctx context.Context, query string, limit int) ([]Note, error) {
	if err := r.checkAlive(); err != nil {
		return nil, err
	}
	ctx = nonNilCtx(ctx)
	svc := r.sys.Notes()
	if svc == nil {
		return nil, fmt.Errorf("agent: 笔记服务未启用")
	}
	if limit <= 0 {
		limit = 20
	}
	out := make([]Note, 0, limit)
	if query == "" {
		rows, err := svc.List(ctx, notes.ListOptions{Limit: limit})
		if err != nil {
			return nil, fmt.Errorf("agent: 列出笔记失败: %w", err)
		}
		for _, row := range rows {
			out = append(out, noteToDTO(row))
		}
		return out, nil
	}
	rows, err := svc.Search(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("agent: 检索笔记失败: %w", err)
	}
	for _, row := range rows {
		out = append(out, noteToDTO(row))
	}
	return out, nil
}

// ListNotesForAudience 按发言场合列出笔记。
//
// aud 描述当前场合（是否群聊、会话 ID、说话人 ID）。返回的每条笔记都带
// Quotable 标记：false 表示「agent 知道但当前场合不能说」。
//
// enforceQuotable 为真时，只返回当前场合可以直接说出来的笔记 ——
// 在群聊里把别人的私聊笔记原文打到聊天窗口，是最典型的守嘴事故，
// 这个开关就是为堵住它而存在的。
func (r *Runtime) ListNotesForAudience(ctx context.Context, query string, limit int,
	aud visibility.Audience, enforceQuotable bool) ([]Note, error) {
	if err := r.checkAlive(); err != nil {
		return nil, err
	}
	ctx = nonNilCtx(ctx)
	svc := r.sys.Notes()
	if svc == nil {
		return nil, fmt.Errorf("agent: 笔记服务未启用")
	}
	if limit <= 0 {
		limit = 20
	}
	// 归一化场合：**列**与**搜**两条路径必须用同一个 aud。
	//
	// internal/notes 的 List 在 aud 为零值时会回退到 ctx 里的场合，
	// 而 Search 收到显式 aud 后就不再回退 —— 两条路径的守嘴口径会分叉，
	// 表现为「列表里看不到、检索里能看到」。这里先统一，再分派。
	aud = resolveAudience(ctx, aud)
	var rows []db.Note
	var err error
	if strings.TrimSpace(query) == "" {
		rows, err = svc.List(ctx, notes.ListOptions{
			Audience:          aud,
			EnforceVisibility: enforceQuotable,
			Limit:             limit,
		})
	} else {
		// 检索路径同样必须带上场合：
		// internal/notes 的 Search 会按 audience 标注 Quotable，
		// 但**不会**自己过滤，enforceQuotable 由下面统一执行，
		// 保证「列」和「搜」两条路径的守嘴口径完全一致。
		rows, err = svc.Search(ctx, query, limit, aud)
	}
	if err != nil {
		return nil, fmt.Errorf("agent: 读取笔记失败: %w", err)
	}
	out := make([]Note, 0, len(rows))
	for _, row := range rows {
		if enforceQuotable && !row.Quotable {
			continue
		}
		out = append(out, noteToDTO(row))
	}
	return out, nil
}

// resolveAudience 归一化发言场合。
//
// 回退条件与 internal/notes 的 List 完全一致（既没有会话也不是群聊时，
// 视为「调用方没给场合」，改用 ctx 里携带的场合）。
// 归一化的意义：List 与 Search 两条路径必须用**同一个** aud，
// 否则同一次调用里「列」和「搜」会得到不同的守嘴口径。
func resolveAudience(ctx context.Context, aud visibility.Audience) visibility.Audience {
	if aud.SessionID != "" || aud.IsGroup {
		return aud
	}
	if fromCtx, ok := visibility.AudienceFrom(ctx); ok {
		return fromCtx
	}
	return aud
}

// noteToDTO 把内部笔记转成公开 DTO。
//
// Scope / SessionID / OwnerUserID / Quotable 必须**全部**透传：
// 少了可见域与归属人，宿主拿到的就是一段没有上下文的裸文本，
// 只能「要么全说、要么全不说」——于是把别人的私聊原文也说了出去。
func noteToDTO(row db.Note) Note {
	return Note{
		ID: row.ID, Kind: row.Kind, Content: row.Content,
		Tags: row.Tags, Importance: row.Importance, UpdatedAt: row.UpdatedAt,
		Scope:       row.Scope,
		SessionID:   row.SessionID,
		OwnerUserID: row.OwnerUserID,
		Quotable:    row.Quotable,
	}
}

// CountNotes 返回未归档笔记数量。
func (r *Runtime) CountNotes(ctx context.Context) (int64, error) {
	if err := r.checkAlive(); err != nil {
		return 0, err
	}
	ctx = nonNilCtx(ctx)
	svc := r.sys.Notes()
	if svc == nil {
		return 0, fmt.Errorf("agent: 笔记服务未启用")
	}
	count, err := svc.Count(ctx)
	if err != nil {
		return 0, fmt.Errorf("agent: 统计笔记失败: %w", err)
	}
	return count, nil
}

// ---------------------------------------------------------------------------
// 技能
// ---------------------------------------------------------------------------

// Skill 是一条技能摘要。
type Skill struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version"`
	Category    string   `json:"category,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Enabled     bool     `json:"enabled"`
}

// SkillDetail 是技能详情（含正文）。
type SkillDetail struct {
	Skill
	Body string `json:"body"`
}

// ListSkills 列出可用技能；query 非空时按关键词检索。
// ConsolidateSkills 整合重叠的技能。
//
// 对应 Hermes agent/curator.py：技能库会长出重叠技能（“部署服务”与“部署到生产”），
// 需要合并成一本类别级伞形技能。
//
// dryRun=true 时只出报告不改动技能库。
// maxMerges<=0 表示不限制次数。
func (r *Runtime) ConsolidateSkills(dryRun bool, maxMerges int) (string, error) {
	if err := r.checkAlive(); err != nil {
		return "", err
	}
	svc := r.sys.Skills()
	if svc == nil {
		return "", fmt.Errorf("agent: 技能服务未启动")
	}
	report, err := svc.Consolidate(skills.ConsolidateOptions{
		DryRun:    dryRun,
		MaxMerges: maxMerges,
	}, nil)
	if err != nil {
		return "", fmt.Errorf("agent: 整合技能失败: %w", err)
	}
	return report.Summary(), nil
}

func (r *Runtime) ListSkills(query string, limit int) []Skill {
	if !r.alive() {
		return nil
	}
	svc := r.sys.Skills()
	if svc == nil {
		return nil
	}
	if limit <= 0 {
		limit = 50
	}
	if query != "" {
		hits := svc.Search(query, limit)
		out := make([]Skill, 0, len(hits))
		for _, h := range hits {
			out = append(out, Skill{
				Name: h.Name, Description: h.Description,
				Category: h.Category, Enabled: h.Enabled,
			})
		}
		return out
	}
	entries := svc.Available()
	out := make([]Skill, 0, len(entries))
	for i, e := range entries {
		if i >= limit {
			break
		}
		out = append(out, Skill{
			Name: e.Name, Description: e.Description, Version: e.Version,
			Category: e.Category, Tags: e.Tags, Enabled: e.Enabled,
		})
	}
	return out
}

// GetSkill 读取技能全文。
func (r *Runtime) GetSkill(name string) (*SkillDetail, error) {
	if err := r.checkAlive(); err != nil {
		return nil, err
	}
	svc := r.sys.Skills()
	if svc == nil {
		return nil, fmt.Errorf("agent: 技能系统未启用")
	}
	skill, err := svc.Get(name)
	if err != nil {
		return nil, fmt.Errorf("agent: 读取技能 %q 失败: %w", name, err)
	}
	return &SkillDetail{
		Skill: Skill{
			Name: skill.Name, Description: skill.Description, Version: skill.Version,
			Category: skill.CategoryName, Tags: skill.Tags, Enabled: skill.Enabled,
		},
		Body: skill.Body,
	}, nil
}

// ---------------------------------------------------------------------------
// 触发器
// ---------------------------------------------------------------------------

// Trigger 是一条定时/周期任务。
type Trigger struct {
	ID          uint   `json:"id"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Instruction string `json:"instruction"`
	NextRunAt   string `json:"next_run_at,omitempty"`
}

// AddTrigger 创建触发器。
func (r *Runtime) AddTrigger(ctx context.Context, kind, name, sessionID, instruction string,
	runAt *time.Time, everySeconds int, dailyTime string) (uint, error) {
	if err := r.checkAlive(); err != nil {
		return 0, err
	}
	ctx = nonNilCtx(ctx)
	svc := r.sys.Triggers()
	if svc == nil {
		return 0, fmt.Errorf("agent: 触发器服务未启用")
	}
	id, err := svc.Add(ctx, kind, name, sessionID, instruction, runAt, everySeconds, dailyTime)
	if err != nil {
		return 0, fmt.Errorf("agent: 创建触发器失败: %w", err)
	}
	return id, nil
}

// ListTriggers 列出某会话的触发器（sessionID 为空表示全部）。
func (r *Runtime) ListTriggers(ctx context.Context, sessionID string) ([]Trigger, error) {
	if err := r.checkAlive(); err != nil {
		return nil, err
	}
	ctx = nonNilCtx(ctx)
	svc := r.sys.Triggers()
	if svc == nil {
		return nil, fmt.Errorf("agent: 触发器服务未启用")
	}
	items, err := svc.List(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("agent: 列出触发器失败: %w", err)
	}
	out := make([]Trigger, 0, len(items))
	for _, t := range items {
		out = append(out, Trigger{
			ID: t.ID, Kind: t.Kind, Name: t.Name,
			Instruction: t.Instruction, NextRunAt: t.NextRunAt,
		})
	}
	return out, nil
}

// RemoveTrigger 停用触发器。
func (r *Runtime) RemoveTrigger(ctx context.Context, id uint) (bool, error) {
	if err := r.checkAlive(); err != nil {
		return false, err
	}
	ctx = nonNilCtx(ctx)
	svc := r.sys.Triggers()
	if svc == nil {
		return false, fmt.Errorf("agent: 触发器服务未启用")
	}
	ok, err := svc.Remove(ctx, id)
	if err != nil {
		return false, fmt.Errorf("agent: 停用触发器失败: %w", err)
	}
	return ok, nil
}

// ---------------------------------------------------------------------------
// 命令审批门
// ---------------------------------------------------------------------------

// ApprovalRequest 是一条待人工审批的命令。
type ApprovalRequest struct {
	ID        string    `json:"id"`
	Session   string    `json:"session"`
	Tool      string    `json:"tool"`
	Command   string    `json:"command"`
	Risk      string    `json:"risk"`
	Reasons   []string  `json:"reasons,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// ApprovalEntry 是永久允许列表条目。
type ApprovalEntry struct {
	Signature  string    `json:"signature"`
	Command    string    `json:"command"`
	FirstToken string    `json:"first_token"`
	CreatedAt  time.Time `json:"created_at"`
}

// ApprovalAudit 是一条审批审计记录。
type ApprovalAudit struct {
	Time     time.Time `json:"time"`
	Session  string    `json:"session"`
	Tool     string    `json:"tool"`
	Command  string    `json:"command"`
	Risk     string    `json:"risk"`
	Approved bool      `json:"approved"`
	Source   string    `json:"source"`
	Reason   string    `json:"reason"`
}

// ApprovalEnabled 返回审批门是否可用。
func (r *Runtime) ApprovalEnabled() bool {
	if !r.alive() {
		return false
	}
	return r.sys.Approval() != nil
}

// ApprovalMode 返回默认审批模式名。
func (r *Runtime) ApprovalMode() string {
	if !r.alive() {
		return ""
	}
	gate := r.sys.Approval()
	if gate == nil {
		return ""
	}
	return string(gate.Mode())
}

// ListPendingApprovals 列出待审批命令。
func (r *Runtime) ListPendingApprovals() []ApprovalRequest {
	if !r.alive() {
		return nil
	}
	gate := r.sys.Approval()
	if gate == nil {
		return nil
	}
	items := gate.ListPending()
	out := make([]ApprovalRequest, 0, len(items))
	for _, it := range items {
		out = append(out, ApprovalRequest{
			ID: it.ID, Session: it.Session, Tool: it.Tool,
			Command: it.Command, Risk: it.Risk, Reasons: it.Reasons, CreatedAt: it.CreatedAt,
		})
	}
	return out
}

// ResolveApproval 批准/拒绝一条待审批命令。
func (r *Runtime) ResolveApproval(id string, approved, remember bool) bool {
	if !r.alive() {
		return false
	}
	gate := r.sys.Approval()
	if gate == nil {
		return false
	}
	return gate.Resolve(id, approved, remember)
}

// ListApprovalAllowlist 列出永久允许条目。
func (r *Runtime) ListApprovalAllowlist() []ApprovalEntry {
	if !r.alive() {
		return nil
	}
	gate := r.sys.Approval()
	if gate == nil {
		return nil
	}
	items := gate.ListPermanent()
	out := make([]ApprovalEntry, 0, len(items))
	for _, it := range items {
		out = append(out, ApprovalEntry{
			Signature: it.Signature, Command: it.Command,
			FirstToken: it.FirstToken, CreatedAt: it.CreatedAt,
		})
	}
	return out
}

// AddApprovalAllowlist 新增永久允许条目。
func (r *Runtime) AddApprovalAllowlist(command string) (ApprovalEntry, error) {
	if err := r.checkAlive(); err != nil {
		return ApprovalEntry{}, err
	}
	gate := r.sys.Approval()
	if gate == nil {
		return ApprovalEntry{}, fmt.Errorf("agent: 审批门未启用")
	}
	entry, err := gate.AddPermanent(command)
	if err != nil {
		return ApprovalEntry{}, fmt.Errorf("agent: 新增允许列表失败: %w", err)
	}
	return ApprovalEntry{
		Signature: entry.Signature, Command: entry.Command,
		FirstToken: entry.FirstToken, CreatedAt: entry.CreatedAt,
	}, nil
}

// RemoveApprovalAllowlist 移除永久允许条目。
func (r *Runtime) RemoveApprovalAllowlist(signature string) error {
	if err := r.checkAlive(); err != nil {
		return err
	}
	gate := r.sys.Approval()
	if gate == nil {
		return fmt.Errorf("agent: 审批门未启用")
	}
	if err := gate.RemovePermanent(signature); err != nil {
		return fmt.Errorf("agent: 移除允许列表失败: %w", err)
	}
	return nil
}

// ApprovalAuditLog 返回最近 limit 条审批审计（limit <= 0 表示全部）。
func (r *Runtime) ApprovalAuditLog(limit int) []ApprovalAudit {
	if !r.alive() {
		return nil
	}
	gate := r.sys.Approval()
	if gate == nil {
		return nil
	}
	items := gate.AuditSnapshot()
	if limit > 0 && len(items) > limit {
		items = items[len(items)-limit:]
	}
	out := make([]ApprovalAudit, 0, len(items))
	for _, it := range items {
		out = append(out, ApprovalAudit{
			Time: it.Time, Session: it.Session, Tool: it.Tool, Command: it.Command,
			Risk: it.Risk, Approved: it.Approved, Source: it.Source, Reason: it.Reason,
		})
	}
	return out
}

// SetSessionYolo 切换某会话的自动放行。
func (r *Runtime) SetSessionYolo(sessionID string, on bool) {
	if !r.alive() {
		return
	}
	if gate := r.sys.Approval(); gate != nil {
		gate.SetSessionYolo(sessionID, on)
	}
}

// SessionYolo 返回某会话的自动放行状态。
func (r *Runtime) SessionYolo(sessionID string) bool {
	if !r.alive() {
		return false
	}
	gate := r.sys.Approval()
	if gate == nil {
		return false
	}
	return gate.SessionYolo(sessionID)
}

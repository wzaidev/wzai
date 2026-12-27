// Package notes 实现机器人自己的长期笔记（自我备忘录）。
//
// 区别于 A_Memorix 的对话记忆：笔记是 Agent **主动**写下的结构化知识，
// 例如"用户 X 喜欢深夜聊天"、"群 Y 里不要接某些话头"、待办计划等。
// 对应并增强 Python 版没有独立成型的笔记能力：
//   - 存储：wzai.db 的 notes 表（新增，见 internal/db/notes.go）；
//   - 写入：maisaka 内置工具 note_add / note_update / note_delete；
//   - 读取：maisaka 内置工具 note_search / note_list，以及
//     推理循环里的启发式注入（按当前话题检索相关笔记）。
package notes

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// Kind 是笔记类型。
type Kind string

// 笔记类型常量。
const (
	KindFact     Kind = "fact"     // 关于用户/世界的事实
	KindDecision Kind = "decision" // 行为决策（"以后遇到 X 就 Y"）
	KindTodo     Kind = "todo"     // 待办
	KindInsight  Kind = "insight"  // 自我反思/领悟
)

// ParseKind 宽容解析类型；未知值归为 fact。
func ParseKind(s string) Kind {
	switch Kind(strings.ToLower(strings.TrimSpace(s))) {
	case KindDecision:
		return KindDecision
	case KindTodo:
		return KindTodo
	case KindInsight:
		return KindInsight
	default:
		return KindFact
	}
}

// Service 管理笔记的增删改查与检索。
type Service struct {
	gdb *gorm.DB
	log *logger.Logger
}

// New 创建笔记服务。
func New(gdb *gorm.DB) *Service {
	return &Service{gdb: gdb, log: logger.Get("notes")}
}

// Add 写入一条笔记，返回 ID。
//
// sessionID 为空表示全局笔记；scope 为空时按 sessionID 是否为空推断：
// 有 session 默认 session（只在本会话可见），无 session 默认 public。
// 需要更严格的可见域（例如私聊内容）请用 AddScoped 显式指定。
func (s *Service) Add(ctx context.Context, kind Kind, content, sessionID, tags string, importance int) (uint, error) {
	scope := visibility.ScopeSession
	if strings.TrimSpace(sessionID) == "" {
		scope = visibility.ScopePublic
	}
	return s.AddScoped(ctx, kind, content, sessionID, scope, tags, importance)
}

// AddScoped 写入一条带显式可见域的笔记。
//
// scope=private 时强制要求 sessionID 非空：私密内容必须绑定到具体私聊，
// 否则下次检索无从判断它属于谁。
func (s *Service) AddScoped(ctx context.Context, kind Kind, content, sessionID string, scope visibility.Scope, tags string, importance int) (uint, error) {
	return s.AddOwned(ctx, kind, content, sessionID, "", scope, tags, importance)
}

// AddOwned 写入一条带归属人的笔记。
//
// ownerUserID 是私聊里的对话对象（“这是谁的私事”）。
// 群里被本人问起时，agent 可以确认“我们私下聊过”而不算泄密。
func (s *Service) AddOwned(ctx context.Context, kind Kind, content, sessionID, ownerUserID string, scope visibility.Scope, tags string, importance int) (uint, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return 0, fmt.Errorf("笔记内容不能为空")
	}
	if len([]rune(content)) > 2000 {
		return 0, fmt.Errorf("笔记内容过长（上限 2000 字）")
	}
	if importance < 1 || importance > 5 {
		importance = 3
	}
	scope = visibility.ParseScope(string(scope), visibility.ScopeSession)
	if scope == visibility.ScopePrivate && strings.TrimSpace(sessionID) == "" {
		return 0, fmt.Errorf("私密笔记必须绑定会话")
	}
	note := db.Note{
		Kind:        string(kind),
		Content:     content,
		SessionID:   sessionID,
		OwnerUserID: strings.TrimSpace(ownerUserID),
		Tags:        strings.TrimSpace(tags),
		Importance:  importance,
		Scope:       string(scope),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	if err := s.gdb.WithContext(ctx).Create(&note).Error; err != nil {
		return 0, fmt.Errorf("写入笔记失败: %w", err)
	}
	s.log.Infof("新增笔记 #%d [%s/%s]: %s", note.ID, kind, scope, truncate(content, 60))
	return note.ID, nil
}

// Update 更新笔记内容/标签/重要度；只更新非零字段。
func (s *Service) Update(ctx context.Context, id uint, content, tags string, importance int) (bool, error) {
	updates := map[string]any{"updated_at": time.Now()}
	if strings.TrimSpace(content) != "" {
		updates["content"] = strings.TrimSpace(content)
	}
	if strings.TrimSpace(tags) != "" {
		updates["tags"] = strings.TrimSpace(tags)
	}
	if importance >= 1 && importance <= 5 {
		updates["importance"] = importance
	}
	res := s.gdb.WithContext(ctx).Model(&db.Note{}).Where("id = ?", id).Updates(updates)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// Delete 删除笔记（软删：标记 archived）。
func (s *Service) Delete(ctx context.Context, id uint) (bool, error) {
	res := s.gdb.WithContext(ctx).Model(&db.Note{}).Where("id = ?", id).
		Updates(map[string]any{"archived": true, "updated_at": time.Now()})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// Get 按 ID 取一条未归档笔记。
func (s *Service) Get(ctx context.Context, id uint) (*db.Note, error) {
	var note db.Note
	err := s.gdb.WithContext(ctx).Where("id = ? AND archived = ?", id, false).First(&note).Error
	if err != nil {
		return nil, err
	}
	return &note, nil
}

// ListOptions 控制 List 行为。
type ListOptions struct {
	Kind      Kind   // 空表示全部
	SessionID string // 空表示全部
	Tags      string // 逗号分隔，任一命中
	Limit     int
	// Audience 非零值时按可见域过滤（守嘴机制）。零值表示不做可见域过滤，
	// 仅用于管理端/调试场景；所有面向模型的读取路径必须传它。
	Audience visibility.Audience
	// EnforceVisibility 为真时，只返回当前场合**可以直接说出来**的笔记
	// （Quotable=true）。
	//
	// 为假时按两轴模型返回「知道但未必能说」的笔记（Recall=true，
	// Quotable 可能为 false），由调用方负责以不泄露的方式呈现 ——
	// 这正是群里「不失忆但不漏嘴」所需要的语义。
	EnforceVisibility bool
}

// List 按条件列出笔记（重要度降序、更新时间降序）。
//
// 守嘴（两轴模型）：private/session 笔记在别的场合**仍然会被返回**
// ——agent 心里要知道，否则会显得失忆；但它们的 Quotable=false，
// 调用方必须以“不泄露”的方式呈现。
func (s *Service) List(ctx context.Context, opts ListOptions) ([]db.Note, error) {
	audience := resolveAudience(ctx, opts.Audience)
	q := s.gdb.WithContext(ctx).Where("archived = ?", false)
	if opts.Kind != "" {
		q = q.Where("kind = ?", string(opts.Kind))
	}
	if opts.SessionID != "" {
		q = q.Where("(session_id = ? OR session_id = '')", opts.SessionID)
	}
	for _, tag := range strings.Split(opts.Tags, ",") {
		tag = strings.TrimSpace(tag)
		if tag != "" {
			q = q.Where("tags LIKE ?", "%"+tag+"%")
		}
	}
	if opts.Limit <= 0 || opts.Limit > 50 {
		opts.Limit = 20
	}
	var notes []db.Note
	err := q.Order("importance DESC").Order("updated_at DESC").Limit(opts.Limit).Find(&notes).Error
	if err != nil {
		return nil, err
	}
	return annotateQuotable(notes, audience, opts.EnforceVisibility), nil
}

// annotateQuotable 给每条笔记标注“当前场合能否直接引用”以及归属。
//
// enforceQuotable 为真时，只保留当前场合**可以直接说出来**的笔记
// （对应 ListOptions.EnforceVisibility）。
func annotateQuotable(notes []db.Note, audience visibility.Audience, enforceQuotable bool) []db.Note {
	out := make([]db.Note, 0, len(notes))
	for _, n := range notes {
		scope := visibility.ParseScope(n.Scope, visibility.ScopeSession)
		access := visibility.AccessOfOwned(scope, n.SessionID, n.OwnerUserID, audience)
		if !access.Recall {
			// agent 不该知道的（例如完全没有归属的脏数据）直接剔除。
			continue
		}
		if enforceQuotable && !access.Quotable {
			// 知道但不能说：EnforceVisibility 模式下直接不返回。
			continue
		}
		n.Scope = string(scope)
		n.Quotable = access.Quotable
		out = append(out, n)
	}
	return out
}

// Search 按关键词检索笔记（LIKE 匹配内容与标签）。
//
// 守嘴（两轴模型）：private 笔记在群里**仍然会被检索到**（agent 心里
// 要知道，否则会显得失忆），但 Quotable=false —— 调用方必须把它当作
// “知道但不能说”的材料，而不是直接复述。
//
// 需要「只要可引用」时用 SearchWithOptions（EnforceVisibility），
// 这样检索路径与列表路径（ListOptions.EnforceVisibility）能给出同一个答案。
func (s *Service) Search(ctx context.Context, query string, limit int, aud ...visibility.Audience) ([]db.Note, error) {
	opts := SearchOptions{Limit: limit}
	if len(aud) > 0 {
		opts.Audience = aud[0]
	}
	return s.SearchWithOptions(ctx, query, opts)
}

// SearchOptions 控制 Search 行为。
type SearchOptions struct {
	// Audience 描述当前发言场合；零值时回退到 ctx 里携带的场合。
	Audience visibility.Audience
	// Limit 是返回条数上限（<=0 或 >50 时按 10 处理）。
	Limit int
	// EnforceVisibility 为真时，只返回当前场合**可以直接说出来**的笔记
	// （Quotable=true）——与 ListOptions.EnforceVisibility 语义一致。
	//
	// 之前只有 List 有这个开关，检索路径没有，于是调用方无法在检索时
	// 执行与列表相同的过滤：同一个「只要能说的」语义，两条路径给不了
	// 同一个答案，「列表里看不到、检索里能看到」就可能发生。
	EnforceVisibility bool
}

// SearchWithOptions 按关键词检索笔记，并按场合标注可引用性。
//
// 这是检索路径的完整入口；Search 是它的便捷包装。
func (s *Service) SearchWithOptions(ctx context.Context, query string, opts SearchOptions) ([]db.Note, error) {
	query = strings.TrimSpace(query)
	audience := resolveAudience(ctx, opts.Audience)
	limit := opts.Limit
	if limit <= 0 || limit > 50 {
		limit = 10
	}

	if query == "" {
		// 空查询走 List：同样按可见域标注可引用性，
		// 并且尊重 EnforceVisibility（否则两条路径在空查询时又分叉了）。
		return s.List(ctx, ListOptions{
			Audience:          audience,
			Limit:             limit,
			EnforceVisibility: opts.EnforceVisibility,
		})
	}

	q := s.gdb.WithContext(ctx).
		Where("archived = ? AND (content LIKE ? OR tags LIKE ?)", false, "%"+query+"%", "%"+query+"%")
	var notes []db.Note
	if err := q.Order("importance DESC").Order("updated_at DESC").Limit(limit).Find(&notes).Error; err != nil {
		return nil, err
	}
	return annotateQuotable(notes, audience, opts.EnforceVisibility), nil
}

// resolveAudience 归一化当前发言场合。
//
// 「列」与「搜」两条路径必须用**同一个**场合，否则同一次调用里
// 同一条笔记会得到两种可引用性答案。
//
// 回退条件：显式传入的场合是零值（既没有会话也不是群聊）时，
// 说明调用方「没给场合」，改用 ctx 里携带的场合。
// 注意：之前 List 会回退、Search 收到显式零值时**不**回退，
// 于是「列」与「搜」对同一条私密笔记给出的答案相反。
func resolveAudience(ctx context.Context, aud visibility.Audience) visibility.Audience {
	if aud.SessionID != "" || aud.IsGroup {
		return aud
	}
	if fromCtx, ok := visibility.AudienceFrom(ctx); ok {
		return fromCtx
	}
	return aud
}

// Count 返回未归档笔记总数。
//
// 口径与 List/Search 的 recall 过滤保持一致：只统计 agent 心里知道的笔记
// —— 公开笔记，或绑定了具体会话的笔记。没有归属的绑定型笔记
// （既不会被 List 也不会被 Search 返回）不计入，否则计数会和列表对不上。
//
// recall 判定本身与具体 audience 无关（公开笔记永远可知道，绑定型笔记
// 只要有归属就可知道），所以这里不需要 audience 参数。
func (s *Service) Count(ctx context.Context) (int64, error) {
	var n int64
	err := s.gdb.WithContext(ctx).Model(&db.Note{}).
		Where("archived = ?", false).
		Where("LOWER(TRIM(scope)) = ? OR (session_id IS NOT NULL AND session_id <> '')",
			string(visibility.ScopePublic)).
		Count(&n).Error
	return n, err
}

// ToMemoryHits 把笔记转成 MemoryHit，便于统一注入推理上下文。
//
// 守嘴（两轴模型）：Quotable 字段标明这条笔记在当前场合能否直接引用。
// 注意 Content 仍然保留原文——agent 心里要知道；但注入块会把它放进
// “知道但不可说”的分区，提示模型不要复述。
func ToMemoryHits(notes []db.Note) []contracts.MemoryHit {
	hits := make([]contracts.MemoryHit, 0, len(notes))
	for _, n := range notes {
		hits = append(hits, contracts.MemoryHit{
			ID:       fmt.Sprintf("note:%d", n.ID),
			Content:  fmt.Sprintf("[%s] %s", n.Kind, n.Content),
			Score:    float64(n.Importance),
			Source:   "notes",
			Scope:    n.Scope,
			Quotable: n.Quotable,
			Metadata: map[string]any{
				"tags":          n.Tags,
				"session_id":    n.SessionID,
				"owner_user_id": n.OwnerUserID,
				"updated_at":    n.UpdatedAt.Format(time.RFC3339),
			},
		})
	}
	return hits
}

// SearchAsMemory 实现 contracts.MemoryStore 语义的笔记侧检索，
// 供推理循环把笔记和对话记忆一起召回。
//
// aud 可选：传了以后按可见域过滤（守嘴）。不传时只放行 public 笔记。
func (s *Service) SearchAsMemory(ctx context.Context, query string, limit int, aud ...visibility.Audience) []contracts.MemoryHit {
	notes, err := s.Search(ctx, query, limit, aud...)
	if err != nil {
		s.log.Warnf("笔记检索失败: %v", err)
		return nil
	}
	return ToMemoryHits(notes)
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

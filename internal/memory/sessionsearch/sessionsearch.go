package sessionsearch

// 本包实现跨会话消息检索，对应 Hermes tools/session_search_tool.py。
//
// 目标：让 agent 能回答“我们之前在别的群/私聊里聊过 X 吗”，
// 而不只是当前会话的上下文。
//
// 数据源：SQLite 的 mai_messages 表（db.Message），包含
// processed_plain_text / session_id / timestamp / user_nickname / group_name。
//
// 优化（与 Hermes 的 FTS5 + BM25 同构）：
//  1. 优先尝试 SQLite FTS5 全文检索（mai_messages_fts），毫秒级全文匹配；
//  2. 无 FTS5 时优雅回退到 LIKE 预筛 + 内存 BM25 精排。

import (
	"context"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/memory/retrieval"
	"github.com/maibot/maibot/internal/visibility"
)

const (
	// defaultLimit 是默认返回条数。
	defaultLimit = 10
	// maxLimit 是单次返回上限。
	maxLimit = 50
	// defaultMaxCandidates 是进入 BM25 精排的候选上限。
	defaultMaxCandidates = 2000
)

// Options 是检索选项。
type Options struct {
	// Limit 返回条数（默认 10，上限 50）。
	Limit int
	// ExcludeSessionID 排除当前会话（通常传入当前 session_id，避免重复当前上下文）。
	ExcludeSessionID string
	// Platform 只检索指定平台（空表示不限）。
	Platform string
	// Since / Until 是时间范围（nil 表示不限）。
	Since *time.Time
	Until *time.Time
	// MaxCandidates 是预筛候选上限（0 用默认值）。
	MaxCandidates int
	// Audience 描述当前发言场合（守嘴机制）。
	//
	// 群聊场合必须排除私聊来源的消息：私聊里说的话不该在群里被引用。
	// 为零值时按“只看群聊来源”处理（保守）。
	Audience visibility.Audience
}

// Hit 是一条跨会话检索命中。
type Hit struct {
	MessageID string
	SessionID string
	Platform  string
	UserID    string
	UserName  string
	GroupID   string
	GroupName string
	Text      string
	Timestamp time.Time
	Score     float64
}

// Searcher 在 mai_messages 上做检索。
type Searcher struct {
	gdb *gorm.DB
	// ftsPrepared 表示 FTS5 索引已完成首次检查/重建，之后只消费增量队列。
	ftsPrepared bool
}

// New 创建检索器。gdb 为 nil 时 Search 返回空结果（fail open）。
func New(gdb *gorm.DB) *Searcher { return &Searcher{gdb: gdb} }

// Search 执行跨会话检索。
//
// 性能优化：支持 SQLite FTS5 虚拟表（mai_messages_fts）全文检索；
// 当 FTS5 可用时走全文索引（毫秒级，O(log N)），否则优雅回退到 LIKE 预筛。
func (s *Searcher) Search(ctx context.Context, query string, opts Options) ([]Hit, error) {
	query = strings.TrimSpace(query)
	if query == "" || s == nil || s.gdb == nil {
		return nil, nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	maxCandidates := opts.MaxCandidates
	if maxCandidates <= 0 {
		maxCandidates = defaultMaxCandidates
	}

	// 优先走 FTS5：首次搜索会确保索引格式正确，必要时安全重建。
	if s.ensureFTS5(ctx) {
		return s.searchFTS5(ctx, query, limit, opts)
	}
	// 回退到原有的 LIKE 预筛 + BM25 精排。
	return s.searchLIKE(ctx, query, limit, maxCandidates, opts)
}

// privateAudienceWhere 返回私聊场合下的可见性过滤条件。
//
// 私聊场合只允许看到「与当前对话对象有关」的私聊：
//   - 当前私聊会话本身；
//   - 同一对话对象的其它私聊（user_id 相同 —— 私聊消息的 user_id 就是
//     对话对象本人；bot 自己的回复不入库，所以 user_id 就是这段私聊的归属人）。
//
// 其它人的私聊必须排除：跨会话检索的用途是「找回**我**之前说过的话」，
// 如果把别人的私事原文也捞出来交给模型，等于绕过守嘴机制直接泄密。
//
// 注意不能简单地「私聊场合只查当前会话」——那样就失去了跨会话检索的意义
// （用户会问「我上次私聊跟你说的那个方案呢」）。
//
// prefix 是表别名前缀：LIKE 路径用空串，FTS5 路径用 "m."。
func privateAudienceWhere(prefix string, aud visibility.Audience) (string, []any) {
	switch {
	case aud.SessionID == "":
		// 连当前会话都不知道：保守起见不放行任何私聊。
		return "1 = 0", nil
	case aud.UserID == "":
		// 知道当前会话但不知道对话对象是谁：只放行当前会话。
		return prefix + "session_id = ?", []any{aud.SessionID}
	default:
		return "(" + prefix + "session_id = ? OR " + prefix + "user_id = ?)",
			[]any{aud.SessionID, aud.UserID}
	}
}

// searchFTS5 使用 SQLite FTS5 全文检索加速跨会话消息查找。
func (s *Searcher) searchFTS5(ctx context.Context, query string, limit int, opts Options) ([]Hit, error) {
	parsed := buildFTSQuery(query)
	if parsed.match == "" {
		return nil, nil
	}

	sql := `
		SELECT m.message_id, m.session_id, m.platform, m.user_id, m.user_nickname,
		       m.user_cardname, m.group_id, m.group_name, m.processed_plain_text, m.timestamp,
		       bm25(mai_messages_fts) AS bm25_score
		FROM mai_messages_fts f
		JOIN mai_messages m ON m.id = f.rowid
		WHERE mai_messages_fts MATCH ?
	`
	args := []any{parsed.match}

	if opts.ExcludeSessionID != "" {
		sql += " AND m.session_id <> ?"
		args = append(args, opts.ExcludeSessionID)
	}
	if opts.Platform != "" {
		sql += " AND m.platform = ?"
		args = append(args, opts.Platform)
	}
	if opts.Since != nil {
		sql += " AND m.timestamp >= ?"
		args = append(args, *opts.Since)
	}
	if opts.Until != nil {
		sql += " AND m.timestamp <= ?"
		args = append(args, *opts.Until)
	}
	if opts.Audience.IsGroup {
		sql += " AND m.group_id IS NOT NULL AND m.group_id <> ''"
	} else if opts.Audience.SessionID != "" {
		sql += " AND (m.group_id IS NULL OR m.group_id = '')"
		cond, condArgs := privateAudienceWhere("m.", opts.Audience)
		sql += " AND " + cond
		args = append(args, condArgs...)
	} else {
		sql += " AND 1 = 0"
	}

	// 按**相关性**排序，而不是按时间排序。
	//
	// 之前这里写的是 "ORDER BY m.timestamp DESC"，并且给所有命中都塞了
	// Score: 1.0 —— 也就是说 FTS5 路径完全丢掉了 bm25 的相关性信息，
	// 「搜出来的最相关的那条」实际上只是「时间最新的那条」。
	// 两条检索路径（LIKE/BM25 与 FTS5）因此会给出**不同的顺序**。
	//
	// bm25() 越小越相关，取负作为分数（与 LIKE 路径的分数方向保持一致）。
	//
	// 注意：bm25() 必须用**原表名** mai_messages_fts，
	// 用 JOIN 的别名 f 会报 "no such column: f"。
	sql += " ORDER BY bm25(mai_messages_fts) ASC LIMIT ?"
	args = append(args, limit)

	// ftsRow 在消息字段之外带上 bm25 分数。
	//
	// 必须单独定义结构体：db.Message 里没有 bm25_score 字段，
	// 直接 Scan 进 []db.Message 会把这个分数丢掉（然后就只能写死 1.0，
	// 于是 FTS5 路径又变成「按时间排序」且分数恒定）。
	type ftsRow struct {
		MessageID          string    `gorm:"column:message_id"`
		SessionID          string    `gorm:"column:session_id"`
		Platform           string    `gorm:"column:platform"`
		UserID             string    `gorm:"column:user_id"`
		UserNickname       string    `gorm:"column:user_nickname"`
		UserCardname       *string   `gorm:"column:user_cardname"`
		GroupID            *string   `gorm:"column:group_id"`
		GroupName          *string   `gorm:"column:group_name"`
		ProcessedPlainText *string   `gorm:"column:processed_plain_text"`
		Timestamp          time.Time `gorm:"column:timestamp"`
		BM25Score          float64   `gorm:"column:bm25_score"`
	}
	var rows []ftsRow
	if err := s.gdb.WithContext(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}

	out := make([]Hit, 0, len(rows))
	for _, row := range rows {
		text := strings.TrimSpace(derefString(row.ProcessedPlainText))
		// FTS5 只负责召回候选；短语还必须通过 token 连续性校验。
		// 这层校验是必需的：索引词串由 bigram 组成，单靠 MATCH 的
		// AND 条件可能把分散出现的相同 bigram 误认为短语。
		if !matchesFTSQuery(parsed, text) {
			continue
		}
		out = append(out, Hit{
			MessageID: row.MessageID,
			SessionID: row.SessionID,
			Platform:  row.Platform,
			UserID:    row.UserID,
			UserName: displayName(db.Message{
				UserNickname: row.UserNickname,
				UserCardname: row.UserCardname,
				UserID:       row.UserID,
			}),
			GroupID:   derefString(row.GroupID),
			GroupName: derefString(row.GroupName),
			Text:      text,
			Timestamp: row.Timestamp,
			// bm25 越小越相关，取负让分数与 LIKE 路径方向一致（越大越相关）。
			Score: -row.BM25Score,
		})
	}
	return out, nil
}

// searchLIKE 原有的 LIKE 预筛 + BM25 精排实现。
func (s *Searcher) searchLIKE(ctx context.Context, query string, limit, maxCandidates int, opts Options) ([]Hit, error) {
	q := s.gdb.WithContext(ctx).
		Model(&db.Message{}).
		Where("processed_plain_text IS NOT NULL AND processed_plain_text <> ''")
	if opts.ExcludeSessionID != "" {
		q = q.Where("session_id <> ?", opts.ExcludeSessionID)
	}
	if opts.Platform != "" {
		q = q.Where("platform = ?", opts.Platform)
	}
	if opts.Since != nil {
		q = q.Where("timestamp >= ?", *opts.Since)
	}
	if opts.Until != nil {
		q = q.Where("timestamp <= ?", *opts.Until)
	}
	if opts.Audience.IsGroup {
		q = q.Where("group_id IS NOT NULL AND group_id <> ''")
	} else if opts.Audience.SessionID != "" {
		q = q.Where("(group_id IS NULL OR group_id = '')")
		// 私聊场合还要排除**别人**的私聊（与 FTS5 路径口径一致）。
		cond, condArgs := privateAudienceWhere("", opts.Audience)
		q = q.Where(cond, condArgs...)
	} else {
		q = q.Where("1 = 0")
	}
	for _, term := range queryTerms(query) {
		q = q.Where(`processed_plain_text LIKE ? ESCAPE '\'`, "%"+escapeLike(term)+"%")
	}

	rows := make([]db.Message, 0, limit)
	if err := q.Order("timestamp DESC").Limit(maxCandidates).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}

	index := retrieval.NewBM25Index(retrieval.DefaultBM25Params())
	for i, row := range rows {
		index.AddDocument(retrieval.BM25Document{
			ID:      strconv.Itoa(i),
			Content: textOf(row),
		})
	}
	ranked := index.Search(query, limit)
	out := make([]Hit, 0, len(ranked))
	for _, rh := range ranked {
		i, err := strconv.Atoi(rh.ID)
		if err != nil || i < 0 || i >= len(rows) {
			continue
		}
		row := rows[i]
		out = append(out, Hit{
			MessageID: row.MessageID,
			SessionID: row.SessionID,
			Platform:  row.Platform,
			UserID:    row.UserID,
			UserName:  displayName(row),
			GroupID:   derefString(row.GroupID),
			GroupName: derefString(row.GroupName),
			Text:      textOf(row),
			Timestamp: row.Timestamp,
			Score:     rh.Score,
		})
	}
	return out, nil
}

// queryTerms 把查询拆成预筛用的词。
func queryTerms(query string) []string {
	fields := strings.Fields(query)
	if len(fields) == 0 {
		return []string{query}
	}
	if len(fields) > 5 {
		fields = fields[:5]
	}
	return fields
}

// escapeLike 转义 LIKE 通配符，避免用户输入被当成模式。
func escapeLike(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(s)
}

// textOf 返回消息的可见文本。
func textOf(row db.Message) string {
	if row.ProcessedPlainText == nil {
		return ""
	}
	return strings.TrimSpace(*row.ProcessedPlainText)
}

// displayName 依次取群名片、昵称、用户 ID 作为展示名。
func displayName(row db.Message) string {
	if name := derefString(row.UserCardname); name != "" {
		return name
	}
	if row.UserNickname != "" {
		return row.UserNickname
	}
	return row.UserID
}

// derefString 解引用可空字符串。
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

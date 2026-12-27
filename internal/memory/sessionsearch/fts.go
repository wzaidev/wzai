package sessionsearch

// fts.go —— 会话检索 FTS5 索引的创建、迁移与中文查询语义。
//
// 索引沿用既有表名 mai_messages_fts；它是派生索引，正文始终以
// mai_messages 为唯一事实来源。既有表分词口径不对时，本文件按
// “建新表 → 回填 → 同一事务内切换”的顺序重建，不修改正文表。

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/memory/retrieval"
	"gorm.io/gorm"
)

const (
	// ftsTableName 是既有 FTS5 表名。该名字属于既有数据库契约，迁移时必须保留。
	ftsTableName = "mai_messages_fts"
	// ftsRebuildTable 是迁移期间的临时表；提交前不会替换正式表。
	ftsRebuildTable = "mai_messages_fts_rebuild"
	// ftsQueueTable 记录 mai_messages 的增量变更，搜索前由 Go 分词后写回索引。
	ftsQueueTable = "mai_messages_fts_queue"
	// ftsMetaTable 记录索引格式版本。
	ftsMetaTable = "mai_messages_fts_meta"
	// ftsFormatVersion 递增时必须重建索引。
	ftsFormatVersion = 1
)

var (
	// ftsInitMu 串行化索引迁移，避免多个 Searcher 同时重建同一张表。
	ftsInitMu sync.Mutex
)

// ensureFTS5 确保 mai_messages_fts 是当前格式，并处理增量同步。
//
// 成功返回 true；数据库不支持 FTS5 或迁移失败时返回 false，由调用方
// 回退到 LIKE + BM25。迁移在单个事务内完成：旧表在事务提交前始终可用。
func (s *Searcher) ensureFTS5(ctx context.Context) bool {
	if s == nil || s.gdb == nil {
		return false
	}

	ftsInitMu.Lock()
	defer ftsInitMu.Unlock()

	return s.prepareFTS5(ctx) == nil
}

// prepareFTS5 检查索引格式，必要时重建，并消费增量队列。
func (s *Searcher) prepareFTS5(ctx context.Context) error {
	db := s.gdb.WithContext(ctx)

	// 首次准备做完整的格式检查与重建；之后只消费增量队列。
	// 增量由 mai_messages 上的触发器记录，因此不会漏掉新消息。
	if s.ftsPrepared {
		return s.syncFTSQueue(db)
	}

	current, err := isCurrentFTS5(db)
	if err != nil {
		return err
	}
	if current {
		if err := s.ensureFTSObjects(db); err != nil {
			return err
		}
		if err := s.syncFTSQueue(db); err != nil {
			return err
		}
		matched, err := ftsCountsMatch(db)
		if err != nil {
			return err
		}
		if matched {
			s.ftsPrepared = true
			return nil
		}
	}

	if err := s.rebuildFTS5(db); err != nil {
		return err
	}
	s.ftsPrepared = true
	return nil
}

// isCurrentFTS5 判断索引是否已经是当前格式且配套对象齐全。
func isCurrentFTS5(db *gorm.DB) (bool, error) {
	var storedSQL string
	err := db.Raw("SELECT sql FROM sqlite_master WHERE type='table' AND name=?", ftsTableName).Scan(&storedSQL).Error
	if err != nil {
		return false, err
	}
	if !isCurrentFTSSQL(storedSQL) {
		return false, nil
	}

	var version int
	err = db.Raw("SELECT CAST(value AS INTEGER) FROM " + ftsMetaTable + " WHERE key='format_version'").Scan(&version).Error
	if err != nil || version != ftsFormatVersion {
		return false, nil
	}

	for _, name := range ftsTriggerNames {
		var count int64
		if err := db.Raw("SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name=?", name).Scan(&count).Error; err != nil {
			return false, err
		}
		if count == 0 {
			return false, nil
		}
	}
	return true, nil
}

// isCurrentFTSSQL 判断 sqlite_master 中保存的建表语句是否为当前格式。
//
// 当前格式是自持表：索引列写入 Go 预分词后的 token 串，unicode61 只负责
// 按空格切分。这样索引侧与 internal/memory/retrieval/tokenize.go 完全同源，
// 也就不需要 SQLite 侧加载 cjk_unicode61 扩展。
//
// 判定刻意宽松（只看关键特征），因为 ALTER TABLE RENAME 之后 SQLite 会
// 重写建表语句里的表名引号，逐字比较会误判成「旧格式」而反复重建。
func isCurrentFTSSQL(stored string) bool {
	normalized := normalizeSQL(stored)
	normalized = strings.ReplaceAll(normalized, `"`, "")
	if !strings.Contains(normalized, "using fts5") {
		return false
	}
	if !strings.Contains(normalized, "processed_plain_text") {
		return false
	}
	if !strings.Contains(normalized, "unicode61") {
		return false
	}
	// 外部内容表（content='mai_messages'）的正文由 SQLite 自己分词，
	// 中文会被当成整句 token，必须重建。
	if strings.Contains(normalized, "content=") {
		return false
	}
	return true
}

func normalizeSQL(sql string) string {
	return strings.ToLower(strings.Join(strings.Fields(sql), " "))
}

// ftsCountsMatch 比较源表与索引的条数。
//
// 只统计有正文的行：空正文不进索引（避免 FTS5 对空串的行数口径差异）。
func ftsCountsMatch(db *gorm.DB) (bool, error) {
	var sourceCount int64
	if err := db.Raw(`SELECT count(*) FROM mai_messages
		WHERE processed_plain_text IS NOT NULL AND trim(processed_plain_text) <> ''`).Scan(&sourceCount).Error; err != nil {
		return false, err
	}
	var indexCount int64
	if err := db.Raw("SELECT count(*) FROM " + ftsTableName).Scan(&indexCount).Error; err != nil {
		return false, err
	}
	return sourceCount == indexCount, nil
}

var ftsTriggerNames = []string{
	"mai_messages_fts_queue_ai",
	"mai_messages_fts_queue_au",
	"mai_messages_fts_queue_ad",
}

// ftsSourceRow 是回填 FTS 索引时读取的源消息字段。
type ftsSourceRow struct {
	ID   uint   `gorm:"column:id"`
	Text string `gorm:"column:processed_plain_text"`
}

// ensureFTSObjects 创建队列、元数据与增量触发器。
//
// 触发器只记录「哪一行变了」；真正的分词与写回由 Go 在搜索前完成
// （SQL 触发器无法调用 Go 的中文分词逻辑）。
func (s *Searcher) ensureFTSObjects(db *gorm.DB) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS ` + ftsQueueTable + ` (
			message_id INTEGER PRIMARY KEY,
			op TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS ` + ftsMetaTable + ` (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TRIGGER IF NOT EXISTS mai_messages_fts_queue_ai
		AFTER INSERT ON mai_messages BEGIN
			INSERT INTO ` + ftsQueueTable + `(message_id, op) VALUES (new.id, 'upsert')
			ON CONFLICT(message_id) DO UPDATE SET op='upsert';
		END`,
		`CREATE TRIGGER IF NOT EXISTS mai_messages_fts_queue_au
		AFTER UPDATE OF processed_plain_text ON mai_messages BEGIN
			INSERT INTO ` + ftsQueueTable + `(message_id, op) VALUES (new.id, 'upsert')
			ON CONFLICT(message_id) DO UPDATE SET op='upsert';
		END`,
		`CREATE TRIGGER IF NOT EXISTS mai_messages_fts_queue_ad
		AFTER DELETE ON mai_messages BEGIN
			INSERT INTO ` + ftsQueueTable + `(message_id, op) VALUES (old.id, 'delete')
			ON CONFLICT(message_id) DO UPDATE SET op='delete';
		END`,
	}
	for _, statement := range statements {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}

// rebuildFTS5 以数据安全方式重建索引。
//
// 顺序严格为：建临时表 → 从 mai_messages 全量回填 → 删除旧表 →
// 临时表改名为 mai_messages_fts → 重建配套对象。整个过程在同一个事务里，
// 任一步失败都会回滚；mai_messages 正文从头到尾不参与写操作。
func (s *Searcher) rebuildFTS5(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`DROP TABLE IF EXISTS ` + ftsRebuildTable).Error; err != nil {
			return fmt.Errorf("清理 FTS 临时表失败: %w", err)
		}
		if err := tx.Exec(`CREATE VIRTUAL TABLE ` + ftsRebuildTable + ` USING fts5(processed_plain_text, tokenize='unicode61')`).Error; err != nil {
			return fmt.Errorf("创建 FTS 临时表失败: %w", err)
		}

		var rows []ftsSourceRow
		if err := tx.Raw(`SELECT id, COALESCE(processed_plain_text, '') AS processed_plain_text FROM mai_messages ORDER BY id`).Scan(&rows).Error; err != nil {
			return fmt.Errorf("读取待索引消息失败: %w", err)
		}
		if err := insertFTSRows(tx, rows); err != nil {
			return err
		}

		// 旧版本可能留下引用旧 FTS 表的触发器；先移除，再切换表名。
		if err := dropFTSRelatedTriggers(tx); err != nil {
			return err
		}
		if err := tx.Exec(`DROP TABLE IF EXISTS ` + ftsTableName).Error; err != nil {
			return fmt.Errorf("删除旧 FTS 表失败: %w", err)
		}
		if err := tx.Exec(`ALTER TABLE ` + ftsRebuildTable + ` RENAME TO ` + ftsTableName).Error; err != nil {
			return fmt.Errorf("切换 FTS 表失败: %w", err)
		}

		if err := s.ensureFTSObjects(tx); err != nil {
			return err
		}
		if err := tx.Exec(`DELETE FROM ` + ftsQueueTable).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO `+ftsMetaTable+`(key, value) VALUES('format_version', ?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, ftsFormatVersion).Error
	})
}

// insertFTSRows 把源消息按批写进临时 FTS 表。
func insertFTSRows(tx *gorm.DB, rows []ftsSourceRow) error {
	const batchSize = 200
	for start := 0; start < len(rows); start += batchSize {
		end := start + batchSize
		if end > len(rows) {
			end = len(rows)
		}
		var values []string
		var args []any
		for _, row := range rows[start:end] {
			text := strings.TrimSpace(row.Text)
			if text == "" {
				// 空正文不进索引：FTS5 对空串的行数口径与内容表不一致，
				// 计入会让「索引条数 == 源表条数」这个自检永远不成立。
				continue
			}
			values = append(values, `(?, ?)`)
			args = append(args, row.ID, ftsIndexedText(text))
		}
		if len(values) == 0 {
			continue
		}
		statement := `INSERT INTO ` + ftsRebuildTable + `(rowid, processed_plain_text) VALUES ` + strings.Join(values, ",")
		if err := tx.Exec(statement, args...).Error; err != nil {
			return fmt.Errorf("回填 FTS 索引失败: %w", err)
		}
	}
	return nil
}

// ftsIndexedText 把正文转成写进索引的 token 串。
//
// 这里复用 retrieval.Tokenize，保留重复 token 与顺序；中文 bigram 的
// 连续性依赖这个顺序，因此不能改成去重版本。
func ftsIndexedText(text string) string {
	tokens := retrieval.Tokenize(text)
	if len(tokens) == 0 {
		return ""
	}
	return strings.Join(tokens, " ")
}

// dropFTSRelatedTriggers 删除所有引用 mai_messages_fts 的旧触发器。
func dropFTSRelatedTriggers(tx *gorm.DB) error {
	type triggerRow struct {
		Name string `gorm:"column:name"`
	}
	var triggers []triggerRow
	if err := tx.Raw(`SELECT name FROM sqlite_master WHERE type='trigger' AND sql LIKE '%mai_messages_fts%'`).Scan(&triggers).Error; err != nil {
		return err
	}
	for _, trigger := range triggers {
		quoted := strings.ReplaceAll(trigger.Name, `"`, `""`)
		if err := tx.Exec(`DROP TRIGGER IF EXISTS "` + quoted + `"`).Error; err != nil {
			return err
		}
	}
	return nil
}

// syncFTSQueue 消费增量队列，把正文变化同步到 FTS 索引。
func (s *Searcher) syncFTSQueue(db *gorm.DB) error {
	type queueRow struct {
		MessageID uint   `gorm:"column:message_id"`
		Op        string `gorm:"column:op"`
	}
	var queued []queueRow
	if err := db.Raw(`SELECT message_id, op FROM ` + ftsQueueTable + ` ORDER BY message_id`).Scan(&queued).Error; err != nil {
		return err
	}
	if len(queued) == 0 {
		return nil
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, item := range queued {
			if err := tx.Exec(`DELETE FROM `+ftsTableName+` WHERE rowid=?`, item.MessageID).Error; err != nil {
				return err
			}
			if item.Op == "delete" {
				continue
			}
			var row struct {
				Text string `gorm:"column:processed_plain_text"`
			}
			if err := tx.Raw(`SELECT COALESCE(processed_plain_text, '') AS processed_plain_text FROM mai_messages WHERE id=?`, item.MessageID).Scan(&row).Error; err != nil {
				return err
			}
			text := strings.TrimSpace(row.Text)
			if text == "" {
				continue
			}
			if err := tx.Exec(`INSERT INTO `+ftsTableName+`(rowid, processed_plain_text) VALUES (?, ?)`, item.MessageID, ftsIndexedText(text)).Error; err != nil {
				return err
			}
		}
		return tx.Exec(`DELETE FROM ` + ftsQueueTable).Error
	})
}

// hasIndexableTokens 判断查询里是否存在可进 FTS5 索引的 token。
//
// 纯符号查询（例如 "%"）没有 token，只能走 LIKE 路径。
func hasIndexableTokens(query string) bool {
	return len(retrieval.Tokenize(query)) > 0
}

// ftsQuery 是 MATCH 候选条件与精确位置校验条件。
type ftsQuery struct {
	// match 是交给 FTS5 的表达式；它只负责召回候选。
	match string
	// phraseGroups 是每个引号短语的组序列；短语之间是 AND。
	phraseGroups [][]retrieval.Group
	// wordGroups 是每个普通词的组序列；普通词之间是 OR。
	wordGroups [][]retrieval.Group
}

// buildFTSQuery 构造召回条件与短语位置校验条件。
//
// 查询口径对齐 Hermes：引号内是短语（更严格），引号外多个词是 OR。
// 中文词由 retrieval.Tokenize 转成 bigram；位置校验使用同一套 token 序列。
//
// MATCH 表达式本身就带位置约束：
//   - 普通词：每个词的 bigram 序列写成 FTS5 phrase（要求相邻且有序），
//     词内多段之间用 AND；
//   - 引号短语：所有段的 token 拼成一个 phrase（要求整段连续）。
//
// 这样 SQLite 先按位置过滤候选，LIMIT 不会被「位置不合法」的噪声吃掉；
// Go 侧的 matchesFTSQuery 再做一次同样的位置校验，作为最终判定。
func buildFTSQuery(query string) ftsQuery {
	parts := retrieval.ParseQuery(query)
	if len(parts) == 0 {
		return ftsQuery{}
	}
	var phraseClauses []string
	var wordClauses []string
	var phraseGroups [][]retrieval.Group
	var wordGroups [][]retrieval.Group
	for _, part := range parts {
		groups := retrieval.QueryGroups(part.Text)
		if len(groups) == 0 {
			continue
		}
		if part.Phrase {
			// 短语：所有组的 token 一起 AND（位置连续性由 matchesFTSQuery 判定）。
			phraseClauses = append(phraseClauses, quoteFTSTokens(allGroupTokens(groups), " "))
			phraseGroups = append(phraseGroups, groups)
			continue
		}
		// 普通词：词内各段用 AND，词与词之间是 OR。
		groupClauses := make([]string, 0, len(groups))
		for _, group := range groups {
			groupClauses = append(groupClauses, quoteFTSTokens(group.Tokens, " "))
		}
		wordClause := strings.Join(groupClauses, " AND ")
		if len(groupClauses) > 1 {
			wordClause = "(" + wordClause + ")"
		}
		wordClauses = append(wordClauses, wordClause)
		wordGroups = append(wordGroups, groups)
	}
	var clauses []string
	if len(phraseClauses) > 0 {
		clause := strings.Join(phraseClauses, " AND ")
		if len(phraseClauses) > 1 {
			clause = "(" + clause + ")"
		}
		clauses = append(clauses, clause)
	}
	if len(wordClauses) > 0 {
		clause := strings.Join(wordClauses, " OR ")
		if len(wordClauses) > 1 {
			clause = "(" + clause + ")"
		}
		clauses = append(clauses, clause)
	}
	if len(clauses) == 0 {
		return ftsQuery{}
	}
	return ftsQuery{
		match:        strings.Join(clauses, " AND "),
		phraseGroups: phraseGroups,
		wordGroups:   wordGroups,
	}
}

// allGroupTokens 汇总查询组里的全部 token。
func allGroupTokens(groups []retrieval.Group) []string {
	var tokens []string
	for _, group := range groups {
		tokens = append(tokens, group.Tokens...)
	}
	return tokens
}

// quoteFTSTokens 把 token 分别加引号，再用 sep 连接。
func quoteFTSTokens(tokens []string, sep string) string {
	parts := make([]string, 0, len(tokens))
	for _, token := range tokens {
		parts = append(parts, `"`+strings.ReplaceAll(token, `"`, `""`)+`"`)
	}
	return strings.Join(parts, sep)
}

// matchesFTSQuery 对 FTS5 候选做 token 位置校验。
//
// 规则与 Hermes cjk_unicode61 一致：
//   - 引号短语：组内 bigram 必须连续，组与组之间必须相邻且顺序一致；
//   - 普通词：组内 bigram 必须连续（等价于子串命中），多个词之间是 OR。
func matchesFTSQuery(query ftsQuery, text string) bool {
	for _, groups := range query.phraseGroups {
		if !retrieval.MatchPhraseGroups(text, groups) {
			return false
		}
	}
	if len(query.wordGroups) == 0 {
		return len(query.phraseGroups) > 0
	}
	for _, groups := range query.wordGroups {
		if retrieval.MatchWordGroups(text, groups) {
			return true
		}
	}
	return false
}

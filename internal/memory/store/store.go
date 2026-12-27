// Package store 实现记忆系统的 SQLite 元数据存储、FTS5 全文索引与向量存储持久化。
//
// 对应 Python 版 A_memorix/core/storage 的：
//   - metadata_schema.py / metadata_store.py：表结构与元数据读写；
//   - metadata_fts.py：FTS5 外部内容表与 BM25 检索；
//   - vector_store.py：向量量化存储与检索。
//
// 使用独立的 SQLite 数据库文件（默认 data/a-memorix/memorix.db），
// 通过 gorm + glebarez/sqlite 驱动访问，无 CGO 依赖。
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/memory/retrieval"
	mempaths "github.com/maibot/maibot/internal/paths"
)

var log = logger.Get("memory.store")

// 数据库文件名。
const dbFileName = "memorix.db"

// Paragraph 对应 Python 版 paragraphs 表。
type Paragraph struct {
	Hash           string   `gorm:"column:hash;primaryKey"`
	Content        string   `gorm:"column:content"`
	VectorIndex    *int     `gorm:"column:vector_index"`
	CreatedAt      float64  `gorm:"column:created_at"`
	UpdatedAt      float64  `gorm:"column:updated_at"`
	Metadata       string   `gorm:"column:metadata"` // JSON
	Source         string   `gorm:"column:source"`
	WordCount      int      `gorm:"column:word_count"`
	EventTime      *float64 `gorm:"column:event_time"`
	EventTimeStart *float64 `gorm:"column:event_time_start"`
	EventTimeEnd   *float64 `gorm:"column:event_time_end"`
	KnowledgeType  string   `gorm:"column:knowledge_type;default:'mixed'"`
	IsDeleted      int      `gorm:"column:is_deleted;default:0"`
	DeletedAt      *float64 `gorm:"column:deleted_at"`
}

func (Paragraph) TableName() string { return "paragraphs" }

// Entity 对应 Python 版 entities 表。
type Entity struct {
	Hash            string  `gorm:"column:hash;primaryKey"`
	Name            string  `gorm:"column:name"`
	VectorIndex     *int    `gorm:"column:vector_index"`
	AppearanceCount int     `gorm:"column:appearance_count;default:1"`
	CreatedAt       float64 `gorm:"column:created_at"`
	Metadata        string  `gorm:"column:metadata"`
	IsDeleted       int     `gorm:"column:is_deleted;default:0"`
}

func (Entity) TableName() string { return "entities" }

// Relation 对应 Python 版 relations 表。
type Relation struct {
	Hash            string  `gorm:"column:hash;primaryKey"`
	Subject         string  `gorm:"column:subject"`
	Predicate       string  `gorm:"column:predicate"`
	Object          string  `gorm:"column:object"`
	VectorIndex     *int    `gorm:"column:vector_index"`
	Confidence      float64 `gorm:"column:confidence;default:1.0"`
	CreatedAt       float64 `gorm:"column:created_at"`
	SourceParagraph string  `gorm:"column:source_paragraph"`
	Metadata        string  `gorm:"column:metadata"`
	IsInactive      int     `gorm:"column:is_inactive;default:0"`
}

func (Relation) TableName() string { return "relations" }

// Episode 对应 Python 版 episodes 表。
type Episode struct {
	EpisodeID           string   `gorm:"column:episode_id;primaryKey"`
	Source              string   `gorm:"column:source"`
	Title               string   `gorm:"column:title"`
	Summary             string   `gorm:"column:summary"`
	EventTimeStart      *float64 `gorm:"column:event_time_start"`
	EventTimeEnd        *float64 `gorm:"column:event_time_end"`
	ParticipantsJSON    string   `gorm:"column:participants_json"`
	KeywordsJSON        string   `gorm:"column:keywords_json"`
	EvidenceIDsJSON     string   `gorm:"column:evidence_ids_json"`
	ParagraphCount      int      `gorm:"column:paragraph_count;default:0"`
	LLMConfidence       float64  `gorm:"column:llm_confidence;default:0.0"`
	SegmentationModel   string   `gorm:"column:segmentation_model"`
	SegmentationVersion string   `gorm:"column:segmentation_version"`
	CreatedAt           float64  `gorm:"column:created_at"`
	UpdatedAt           float64  `gorm:"column:updated_at"`
}

func (Episode) TableName() string { return "episodes" }

// Profile 对应 Python 版 person_profile_snapshots 表。
type Profile struct {
	SnapshotID     int64   `gorm:"column:snapshot_id;primaryKey;autoIncrement"`
	PersonID       string  `gorm:"column:person_id"`
	ProfileVersion int     `gorm:"column:profile_version"`
	ProfileText    string  `gorm:"column:profile_text"`
	AliasesJSON    string  `gorm:"column:aliases_json"`
	UpdatedAt      float64 `gorm:"column:updated_at"`
}

func (Profile) TableName() string { return "person_profiles" }

// MemoryFeedback 对应 Python 版 memory_feedback_tasks 表。
type MemoryFeedback struct {
	ID          int64   `gorm:"column:id;primaryKey;autoIncrement"`
	TaskType    string  `gorm:"column:task_type"`
	Status      string  `gorm:"column:status;default:'pending'"`
	PayloadJSON string  `gorm:"column:payload_json"`
	CreatedAt   float64 `gorm:"column:created_at"`
	UpdatedAt   float64 `gorm:"column:updated_at"`
}

func (MemoryFeedback) TableName() string { return "memory_feedback" }

// IngestJob 对应 ingest_jobs 表，记录写入任务。
type IngestJob struct {
	ID          int64   `gorm:"column:id;primaryKey;autoIncrement"`
	ExternalID  string  `gorm:"column:external_id"`
	Source      string  `gorm:"column:source"`
	Status      string  `gorm:"column:status;default:'pending'"`
	PayloadJSON string  `gorm:"column:payload_json"`
	CreatedAt   float64 `gorm:"column:created_at"`
	UpdatedAt   float64 `gorm:"column:updated_at"`
}

func (IngestJob) TableName() string { return "ingest_jobs" }

// EpisodeParagraph 对应 Python 版 episode_paragraphs 表。
type EpisodeParagraph struct {
	EpisodeID     string `gorm:"column:episode_id"`
	ParagraphHash string `gorm:"column:paragraph_hash"`
	Position      int    `gorm:"column:position"`
}

func (EpisodeParagraph) TableName() string { return "episode_paragraphs" }

// ParagraphRelation 对应 Python 版 paragraph_relations 表。
type ParagraphRelation struct {
	ParagraphHash string `gorm:"column:paragraph_hash"`
	RelationHash  string `gorm:"column:relation_hash"`
}

func (ParagraphRelation) TableName() string { return "paragraph_relations" }

// ParagraphEntity 对应 Python 版 paragraph_entities 表。
type ParagraphEntity struct {
	ParagraphHash string `gorm:"column:paragraph_hash"`
	EntityHash    string `gorm:"column:entity_hash"`
	MentionCount  int    `gorm:"column:mention_count;default:1"`
}

func (ParagraphEntity) TableName() string { return "paragraph_entities" }

// Metadata 是记忆系统元数据存储，封装 gorm.DB。
type Metadata struct {
	db       *gorm.DB
	mu       sync.RWMutex
	dataDir  string
	ftsReady bool
	ftsMode  string // "fts5" 或 "inverted"

	// invMu 专门保护 in-Go 倒排索引。
	//
	// 之所以不共用上面的 m.mu：m.mu 是写路径（AddParagraph/DeleteParagraph）的串行锁，
	// 而检索路径（SearchFTS）不持有它 —— 若共用一把锁，检索会被写路径完全串行化；
	// 而倒排索引是「写多读多」的结构，必须有自己的读写锁。
	invMu sync.RWMutex
	// invertedIndex 是 in-Go 倒排索引（与 FTS5 索引并行维护）。
	//
	// 与 FTS5 同时维护的原因：倒排索引是 FTS5 不可用时的 fallback，
	// 但如果只在 FTS5 不可用时才写它，那么「运行中切换检索模式」会得到空结果，
	// 两条路径也就无从比对。并行维护后，两条路径对同一语料给出一致的结果。
	invertedIndex map[string]map[string]int // term -> paragraphHash -> tf
	// invSeq 记录每篇段落的**token 序列**（去重后，顺序与写进 FTS5 索引的一致）。
	//
	// 为什么需要它：FTS5 的 phrase 查询要求「这些 token 在文档里**连续且有序**」，
	// 而倒排索引只存了「token → 文档」的映射，没有位置信息。
	// 没有 invSeq 就无法判断「数据」与「据库」在文档里是不是**相邻**，
	// 于是 FTS5 路径（phrase）与倒排路径（OR）会给出不同的结果集。
	//
	// 存的是**去重后**的序列，因为 FTS5 索引里写进去的也是去重后的文本
	// （ftsIndexedText 用 TokenizeForFTS），两边的 token 流必须完全一致，
	// 「相邻」的判定才有意义。
	invSeq map[string][]string // paragraphHash -> token 序列
	// invDocs 记录已入倒排索引的段落 hash，用来精确维护 docCount（BM25 的 N）。
	//
	// 之前 docCount 每次 Add 都 +1、Delete 从不 -1，
	// 于是 N 越滚越大，IDF 被压低（「稀有词不再稀有」）。
	invDocs  map[string]bool
	docCount int
}

// Open 打开或创建记忆数据库。
func Open(dataDir string) (*Metadata, error) {
	if dataDir == "" {
		dataDir = "data/a-memorix"
	}
	if !filepath.IsAbs(dataDir) {
		dataDir = mempaths.Instance(dataDir)
	}
	if err := mempaths.EnsureDir(dataDir); err != nil {
		return nil, fmt.Errorf("创建记忆数据目录失败: %w", err)
	}

	dbPath := filepath.Join(dataDir, dbFileName)
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(2000)&_pragma=foreign_keys(0)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-32000)", dbPath)

	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:                                   gormLogger{},
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return nil, fmt.Errorf("打开记忆数据库失败: %w", err)
	}

	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接失败: %w", err)
	}
	sqlDB.SetMaxOpenConns(4)
	sqlDB.SetMaxIdleConns(2)
	sqlDB.SetConnMaxLifetime(time.Hour)

	m := &Metadata{
		db:            gdb,
		dataDir:       dataDir,
		invertedIndex: make(map[string]map[string]int),
		invSeq:        make(map[string][]string),
		invDocs:       make(map[string]bool),
	}

	if err := m.autoMigrate(); err != nil {
		return nil, fmt.Errorf("数据库迁移失败: %w", err)
	}

	if err := m.initFTS(); err != nil {
		log.Warnf("FTS5 初始化失败，启用 in-Go 倒排索引: %v", err)
		m.ftsMode = "inverted"
	} else {
		m.ftsMode = "fts5"
	}

	// 倒排索引同样需要**回填**：它是纯内存结构，进程重启后是空的。
	// 不回填的话，进程重启后一旦切到 fallback 路径就一条都搜不到
	// （而 FTS5 路径因为有磁盘索引仍然正常 —— 两条路径行为不一致）。
	if err := m.rebuildInvertedIndex(); err != nil {
		log.Warnf("构建 in-Go 倒排索引失败: %v", err)
	}

	log.Infof("记忆数据库就绪: %s (fts=%s)", dbPath, m.ftsMode)
	return m, nil
}

// rebuildInvertedIndex 从内容表重建 in-Go 倒排索引。
//
// 只索引**未删除**的段落（与 FTS5 索引口径一致）。
func (m *Metadata) rebuildInvertedIndex() error {
	type paragraphRow struct {
		Hash    string `gorm:"column:hash"`
		Content string `gorm:"column:content"`
	}
	var rows []paragraphRow
	if err := m.db.Raw("SELECT hash, content FROM paragraphs WHERE is_deleted IS NULL OR is_deleted = 0").Scan(&rows).Error; err != nil {
		return fmt.Errorf("读取段落以重建倒排索引失败: %w", err)
	}

	m.invMu.Lock()
	m.invertedIndex = make(map[string]map[string]int)
	m.invSeq = make(map[string][]string)
	m.invDocs = make(map[string]bool)
	m.docCount = 0
	m.invMu.Unlock()

	for _, r := range rows {
		m.updateInvertedIndex(r.Hash, r.Content)
	}
	return nil
}

// DB 返回底层 gorm.DB 句柄。
func (m *Metadata) DB() *gorm.DB { return m.db }

// silentDB 返回一个**不记录日志**的 DB session。
//
// 用于「查不到记录是正常结果」的查询（如按 hash 判断段落是否存在）：
// GORM 的 First() 在查不到时返回 ErrRecordNotFound，默认 logger 会把它记成
// 一条 WARN（"SQL 执行失败: record not found"）——
// 对这种高频正常路径来说纯属噪声，而且会淹没真正的 SQL 错误。
//
// 注意：真正的 SQL 错误仍然会作为返回值冒泡，这里只是不写日志。
func (m *Metadata) silentDB() *gorm.DB {
	return m.db.Session(&gorm.Session{Logger: gormlogger.Discard})
}

// DataDir 返回数据目录路径。
func (m *Metadata) DataDir() string { return m.dataDir }

// FTSMode 返回全文检索模式："fts5" 或 "inverted"。
func (m *Metadata) FTSMode() string { return m.ftsMode }

// Close 关闭数据库连接。
func (m *Metadata) Close() error {
	sqlDB, err := m.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func (m *Metadata) autoMigrate() error {
	return m.db.AutoMigrate(
		&Paragraph{}, &Entity{}, &Relation{}, &Episode{},
		&Profile{}, &MemoryFeedback{}, &IngestJob{},
		&EpisodeParagraph{}, &ParagraphRelation{}, &ParagraphEntity{},
	)
}

// initFTS 尝试创建 FTS5 虚拟表，失败时返回错误。
//
// ## 为什么要「自持」FTS 表，而不是外部内容表
//
// 外部内容表（content='paragraphs'）的索引内容**必须**与内容表那一列完全一致，
// 由 SQLite 自己分词。但 unicode61 分词器把一整串中文当成**一个 token**
// （「数据库迁移到新版本」是一个 token），而查询侧走的是
// TokenizeForFTS 的中文 2-gram（「数据」「据库」…）。
// 两边对不上 → 中文全文检索几乎搜不到任何东西，
// 而英文（单词即 token）却正常，排查起来非常费劲。
//
// 所以这里改成**自持** FTS 表：存进去的是我们自己分好词的文本
// （token 之间用空格隔开，unicode61 会把空格当作分隔符），
// 于是索引里的 token 与查询侧的 token 完全一致，中英文行为统一。
//
// ## 还要注意：建表 ≠ 建索引
//
// 索引是独立的一份结构，只 CREATE TABLE 的话已有段落根本不在索引里 ——
// 进程重启后（表还在、索引是空的）全文检索一条都搜不到。
// 所以建表后必须检查索引条数与内容表条数，不一致就重建。
func (m *Metadata) initFTS() error {
	// FTS 索引格式版本：格式变更时（当前 v3 = bigram 索引 + phrase 查询）
	// 需要丢掉旧索引重建一次。用 PRAGMA user_version 记录，避免每次启动都重建。
	//
	// v2 → v3 的变更：CJK 索引里不再存「整段」token（只存重叠 bigram），
	// 且单字 CJK run 会存 unigram。
	// 旧索引里存着「整段」这种死重量（查询侧永远匹配不上），
	// 而且缺单字 token ⇒ 单字查询永远 0 命中。
	// 版本号一升，既有机制（DROP + rebuildFTSIndex）就会自动重建，
	// **用户不需要手动做任何事**。
	const ftsFormatVersion = 3
	var version int
	if err := m.db.Raw("PRAGMA user_version").Scan(&version).Error; err != nil {
		return err
	}
	if version != ftsFormatVersion {
		// 旧格式的索引（含外部内容表）与新格式不兼容，直接丢掉重建。
		// 索引是**派生数据**，内容都在 paragraphs 表里，丢了不影响正确性。
		if err := m.db.Exec("DROP TABLE IF EXISTS paragraphs_fts").Error; err != nil {
			return err
		}
		if err := m.db.Exec(`CREATE VIRTUAL TABLE paragraphs_fts USING fts5(content, tokenize='unicode61')`).Error; err != nil {
			return err
		}
		if err := m.rebuildFTSIndex(); err != nil {
			return err
		}
		if err := m.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", ftsFormatVersion)).Error; err != nil {
			return err
		}
		m.ftsReady = true
		return nil
	}

	if err := m.db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS paragraphs_fts USING fts5(content, tokenize='unicode61')`).Error; err != nil {
		return err
	}
	if err := m.syncFTSIndex(); err != nil {
		return err
	}
	m.ftsReady = true
	return nil
}

// ftsIndexedText 把正文转成**写进索引的文本**。
//
// 用 TokenizeForFTS 分词后用空格连接：unicode61 会把空格当作分隔符，
// 于是每个 token 在索引里都是独立的一项，与查询侧的 token 完全对应。
func ftsIndexedText(content string) string {
	tokens := TokenizeForFTS(content)
	if len(tokens) == 0 {
		return content
	}
	return strings.Join(tokens, " ")
}

// syncFTSIndex 保证 FTS 索引与内容表一致。
//
// 索引条数用 count(*) 统计；软删除的段落会从索引里移除（见 DeleteParagraph），
// 所以索引条数应当等于**未删除**的段落数。不一致就重建。
func (m *Metadata) syncFTSIndex() error {
	var activeCount int64
	if err := m.db.Raw("SELECT count(*) FROM paragraphs WHERE is_deleted IS NULL OR is_deleted = 0").Scan(&activeCount).Error; err != nil {
		return err
	}
	var indexedCount int64
	if err := m.db.Raw("SELECT count(*) FROM paragraphs_fts").Scan(&indexedCount).Error; err != nil {
		// 索引表不可用：直接重建一次最保险。
		return m.rebuildFTSIndex()
	}
	if activeCount == indexedCount {
		return nil
	}
	log.Infof("FTS 索引与内容表不一致（有效段落 %d 条 / 索引 %d 条），重建索引", activeCount, indexedCount)
	return m.rebuildFTSIndex()
}

// rebuildFTSIndex 从内容表重建整个 FTS 索引。
func (m *Metadata) rebuildFTSIndex() error {
	if err := m.db.Exec("DELETE FROM paragraphs_fts").Error; err != nil {
		return fmt.Errorf("清空 FTS 索引失败: %w", err)
	}
	// paragraphs 表的主键是 hash 字符串，rowid 是 SQLite 隐式生成的，
	// 所以要显式取出来（FTS 表用同一个 rowid 与内容表对齐）。
	type paragraphRow struct {
		RowID   int64  `gorm:"column:rowid"`
		Content string `gorm:"column:content"`
	}
	var rows []paragraphRow
	if err := m.db.Raw("SELECT rowid, content FROM paragraphs WHERE is_deleted IS NULL OR is_deleted = 0").Scan(&rows).Error; err != nil {
		return fmt.Errorf("读取段落以重建索引失败: %w", err)
	}
	for _, r := range rows {
		if err := m.db.Exec("INSERT INTO paragraphs_fts(rowid, content) VALUES (?, ?)",
			r.RowID, ftsIndexedText(r.Content)).Error; err != nil {
			return fmt.Errorf("重建 FTS 索引失败: %w", err)
		}
	}
	return nil
}

// gormLogger 把 GORM 日志接入统一日志系统。
type gormLogger struct{}

func (gormLogger) LogMode(gormlogger.LogLevel) gormlogger.Interface   { return gormLogger{} }
func (gormLogger) Info(ctx context.Context, msg string, data ...any)  { log.Debugf(msg, data...) }
func (gormLogger) Warn(ctx context.Context, msg string, data ...any)  { log.Warnf(msg, data...) }
func (gormLogger) Error(ctx context.Context, msg string, data ...any) { log.Errorf(msg, data...) }
func (gormLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if err == nil {
		return
	}
	// 「查不到记录」是正常的业务结果，不是 SQL 执行失败。
	// 不特判的话，每次按 hash 查一条不存在的段落都会刷一条 WARN，
	// 把真正的 SQL 错误淹没在噪声里。
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return
	}
	sql, _ := fc()
	log.Warnf("SQL 执行失败: %v | %s", err, sql)
}

// AddParagraph 写入一条段落，对应 Python 版 add_paragraph。
//
// 幂等：hash 已存在时**更新内容**（文档承诺的行为）。
func (m *Metadata) AddParagraph(hash, content, source string, metadata map[string]any) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := float64(time.Now().UnixNano()) / 1e9
	metaJSON := ""
	if metadata != nil {
		b, err := json.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("序列化段落元数据失败: %w", err)
		}
		metaJSON = string(b)
	}
	wordCount := countWords(content)

	// 先查后写：hash 已存在时更新内容。
	// （原来的 FirstOrCreate 在已存在时**不会**更新任何字段，
	//   而 FTS 索引却会拿到新内容 —— 数据库与索引就此分叉。）
	var existing Paragraph
	// 「hash 不存在」是新增路径的**正常**情况，用静默 session 查，
	// 否则每写一条新记忆都会刷一条 record not found 的 WARN。
	lookup := m.silentDB().Where("hash = ?", hash).First(&existing)
	switch {
	case lookup.Error == nil:
		// 已软删除的段落被重新写入时**恢复为活跃**：
		// 否则会出现「数据库说已删除、索引里却能搜到」的矛盾状态，
		// 且这条记忆永远召不回来（读路径都过滤 is_deleted）。
		updates := map[string]any{
			"content":    content,
			"source":     source,
			"word_count": wordCount,
			"metadata":   metaJSON,
			"updated_at": now,
		}
		if existing.IsDeleted != 0 {
			updates["is_deleted"] = 0
			updates["deleted_at"] = nil
		}
		if err := m.db.Model(&Paragraph{}).Where("hash = ?", hash).Updates(updates).Error; err != nil {
			return fmt.Errorf("更新段落失败: %w", err)
		}
	case errors.Is(lookup.Error, gorm.ErrRecordNotFound):
		p := Paragraph{
			Hash:          hash,
			Content:       content,
			Source:        source,
			WordCount:     wordCount,
			Metadata:      metaJSON,
			KnowledgeType: "mixed",
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := m.db.Create(&p).Error; err != nil {
			return fmt.Errorf("写入段落失败: %w", err)
		}
	default:
		return fmt.Errorf("查询段落失败: %w", lookup.Error)
	}

	// 更新 FTS / 倒排索引
	//
	// 倒排索引**始终**维护（不再只在 FTS5 不可用时维护）：
	// 它既是 FTS5 不可用时的 fallback，也是运行期切换/比对两条检索路径的依据。
	// 如果只在 FTS5 不可用时写它，那么 FTS5 可用时倒排索引是空的，
	// 一旦切到 fallback 就会一条都搜不到。
	// syncParagraphIndexes 负责两套索引（FTS5 自持表 + in-Go 倒排）的同步。
	if err := m.syncParagraphIndexes(hash, content, true); err != nil {
		return err
	}

	return nil
}

// AllParagraphsForExport 返回**全部**段落（含软删除），用于导出。
//
// 与 ListParagraphs 的区别：ListParagraphs 是面向用户的活跃视图（过滤软删除），
// 而导出/导入要求**往返保真** —— 软删除的段落连同 is_deleted / deleted_at 一起
// 搬过去，导入后仍然是软删除状态，否则「导出→清库→导入」会复活已删除的记忆。
func (m *Metadata) AllParagraphsForExport() ([]Paragraph, error) {
	var paragraphs []Paragraph
	if err := m.db.Order("created_at ASC").Find(&paragraphs).Error; err != nil {
		return nil, fmt.Errorf("导出段落失败: %w", err)
	}
	return paragraphs, nil
}

// ImportParagraphs 批量按原样写入段落，用于导入（往返保真 + 原子性）。
//
// 与 ImportParagraph 的区别：
//   - **原子性**：整个批次在一个数据库事务里执行 —— 任一条失败，
//     全部回滚，目标库保持导入前的样子。
//     （逐条写入时，前 N-1 条会留在库里，调用方却拿到 error ——
//     那是一个「一半新一半旧」的混合状态，比完全没导入更难收拾。）
//   - 幂等：已存在的 hash 被**整体覆盖**为导入包里的内容，不产生重复行。
//
// 注意：事务只覆盖**数据表**。in-Go 倒排索引是内存结构，无法回滚，
// 因此索引在事务**提交之后**再同步 —— 即使中途失败回滚，
// 内存索引最多是「暂时与数据表不一致」，重新回填即可恢复；
// 反过来若在事务内先改内存索引，回滚后就再也对不上了。
func (m *Metadata) ImportParagraphs(paragraphs []Paragraph) error {
	if len(paragraphs) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	// 先在事务外算好每条段落的写操作参数（内容、token 等），避免在事务里做重活。
	type prepared struct {
		paragraph Paragraph
		active    bool
	}
	preparedList := make([]prepared, 0, len(paragraphs))
	for _, p := range paragraphs {
		preparedList = append(preparedList, prepared{paragraph: p, active: p.IsDeleted == 0})
	}

	err := m.db.Transaction(func(tx *gorm.DB) error {
		for _, item := range preparedList {
			p := item.paragraph
			var existing Paragraph
			lookup := tx.Session(&gorm.Session{Logger: gormlogger.Discard}).Where("hash = ?", p.Hash).First(&existing)
			switch {
			case lookup.Error == nil:
				// 已存在：整体覆盖为导入包里的内容（幂等，不新增行）。
				if err := tx.Model(&Paragraph{}).Where("hash = ?", p.Hash).Updates(map[string]any{
					"content":          p.Content,
					"vector_index":     p.VectorIndex,
					"created_at":       p.CreatedAt,
					"updated_at":       p.UpdatedAt,
					"metadata":         p.Metadata,
					"source":           p.Source,
					"word_count":       p.WordCount,
					"event_time":       p.EventTime,
					"event_time_start": p.EventTimeStart,
					"event_time_end":   p.EventTimeEnd,
					"knowledge_type":   p.KnowledgeType,
					"is_deleted":       p.IsDeleted,
					"deleted_at":       p.DeletedAt,
				}).Error; err != nil {
					return fmt.Errorf("导入段落（更新 hash=%s）失败: %w", p.Hash, err)
				}
			case errors.Is(lookup.Error, gorm.ErrRecordNotFound):
				if err := tx.Create(&p).Error; err != nil {
					return fmt.Errorf("导入段落（新增 hash=%s）失败: %w", p.Hash, err)
				}
			default:
				return fmt.Errorf("导入段落（查询 hash=%s）失败: %w", p.Hash, lookup.Error)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	// 事务已提交，现在同步两套索引（活跃段落进索引，软删除段落不进索引）。
	for _, item := range preparedList {
		if err := m.syncParagraphIndexes(item.paragraph.Hash, item.paragraph.Content, item.active); err != nil {
			return err
		}
	}
	return nil
}

// ImportParagraph 按原样写入一条段落，用于导入（往返保真）。
//
// 与 AddParagraph 的区别：
//   - 保留原始 metadata JSON（AddParagraph 走 map，JSON 键序/类型可能变化）；
//   - 保留 is_deleted / deleted_at / created_at / updated_at；
//   - 保留 knowledge_type / word_count。
//
// 重复导入同一个 hash 是幂等的：已存在则整体覆盖为导入包里的内容，
// 不会产生重复行。
//
// 批量导入请用 ImportParagraphs —— 那个是**事务性的**（失败整体回滚）。
func (m *Metadata) ImportParagraph(p Paragraph) error {
	return m.ImportParagraphs([]Paragraph{p})
}

// syncParagraphIndexes 同步某条段落在 FTS5 与倒排索引中的状态。
//
// 索引写失败会返回错误：正文已经落库，但索引没同步意味着
// 「数据库里有、搜不到」——这类不一致必须让调用方知道，
// 否则会静默丢记忆。
func (m *Metadata) syncParagraphIndexes(hash, content string, active bool) error {
	if active {
		m.updateInvertedIndex(hash, content)
	} else {
		m.removeFromInvertedIndex(hash)
	}

	if !m.ftsReady {
		return nil
	}
	var rowid int64
	if err := m.db.Raw("SELECT rowid FROM paragraphs WHERE hash = ?", hash).Scan(&rowid).Error; err != nil {
		return fmt.Errorf("读取段落 rowid 失败 (hash=%s): %w", hash, err)
	}
	if rowid <= 0 {
		return nil
	}
	// 先删旧条目，再按需写入（自持 FTS 表需要先删后插，否则旧 token 会残留）。
	if err := m.db.Exec("DELETE FROM paragraphs_fts WHERE rowid = ?", rowid).Error; err != nil {
		return fmt.Errorf("删除 FTS 旧索引条目失败 (hash=%s): %w", hash, err)
	}
	if active {
		if err := m.db.Exec("INSERT INTO paragraphs_fts(rowid, content) VALUES (?, ?)", rowid, ftsIndexedText(content)).Error; err != nil {
			return fmt.Errorf("写入 FTS 索引失败 (hash=%s): %w", hash, err)
		}
	}
	return nil
}

// GetParagraph 按 hash 读取段落。
//
// 软删除的段落视为不存在：返回 gorm.ErrRecordNotFound（用 errors.Is 判断）。
//
// 注意：GORM 的 First() 在查不到记录时返回 ErrRecordNotFound，
// 但默认 logger 会把它记成一条 WARN（"record not found"）——
// 对「按需查一条」这种高频正常路径来说纯属噪声。
// 这里用 Session(&gorm.Session{Logger: ...}) 关掉该行查询的日志，
// 真正的 SQL 错误仍然会冒泡（见下方对 errors.Is 的判定）。
func (m *Metadata) GetParagraph(hash string) (*Paragraph, error) {
	var p Paragraph
	// 静默模式：查不到记录是正常情况，不该刷 WARN 日志。
	silent := m.silentDB()
	err := silent.Where("hash = ? AND (is_deleted IS NULL OR is_deleted = 0)", hash).First(&p).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("段落不存在或已删除: %s: %w", hash, gorm.ErrRecordNotFound)
		}
		return nil, fmt.Errorf("读取段落失败: %w", err)
	}
	return &p, nil
}

// GetParagraphsByHashes 批量读取段落。
//
// 查询失败时返回空 map（不返回错误）：调用方（检索融合）把「查不到」与「查失败」
// 都当作「没有可用段落」，逐条失败的语义与批量失败一致。
// 数据库错误会记日志，便于排查。
func (m *Metadata) GetParagraphsByHashes(hashes []string) map[string]*Paragraph {
	result := make(map[string]*Paragraph)
	if len(hashes) == 0 {
		return result
	}
	var paragraphs []Paragraph
	if err := m.db.Where("hash IN ? AND (is_deleted IS NULL OR is_deleted = 0)", hashes).Find(&paragraphs).Error; err != nil {
		log.Warnf("批量读取段落失败: %v", err)
		return result
	}
	for i := range paragraphs {
		p := paragraphs[i]
		result[p.Hash] = &p
	}
	return result
}

// ListParagraphs 分页列出段落。
func (m *Metadata) ListParagraphs(offset, limit int) ([]Paragraph, int64, error) {
	var total int64
	if err := m.db.Model(&Paragraph{}).Where("is_deleted IS NULL OR is_deleted = 0").Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("统计段落数失败: %w", err)
	}
	var paragraphs []Paragraph
	err := m.db.Where("is_deleted IS NULL OR is_deleted = 0").
		Order("created_at DESC").
		Offset(offset).Limit(limit).
		Find(&paragraphs).Error
	if err != nil {
		return nil, 0, fmt.Errorf("列出段落失败: %w", err)
	}
	return paragraphs, total, nil
}

// DeleteParagraph 软删除段落。
//
// 口径与所有读路径一致：只对**未删除**的段落生效。
// 重复删除同一个段落会返回「段落不存在」错误（而不是静默成功），
// 避免调用方误以为删掉了一条其实早就删掉的记录。
func (m *Metadata) DeleteParagraph(hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := float64(time.Now().UnixNano()) / 1e9
	result := m.db.Model(&Paragraph{}).
		Where("hash = ? AND (is_deleted IS NULL OR is_deleted = 0)", hash).
		Updates(map[string]any{"is_deleted": 1, "deleted_at": now})
	if result.Error != nil {
		return fmt.Errorf("删除段落失败: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("段落不存在或已删除: %s", hash)
	}

	// 从 FTS/倒排索引删除
	if err := m.syncParagraphIndexes(hash, "", false); err != nil {
		return err
	}
	return nil
}

// AddEntity 写入实体。
func (m *Metadata) AddEntity(hash, name, sourceParagraph string) error {
	now := float64(time.Now().UnixNano()) / 1e9
	e := Entity{
		Hash:      hash,
		Name:      name,
		CreatedAt: now,
	}
	result := m.db.Where("hash = ?", hash).FirstOrCreate(&e)
	if result.Error != nil {
		return fmt.Errorf("写入实体失败: %w", result.Error)
	}
	// 自增出现次数
	if err := m.db.Model(&Entity{}).Where("hash = ?", hash).UpdateColumn("appearance_count", gorm.Expr("appearance_count + 1")).Error; err != nil {
		return fmt.Errorf("更新实体出现次数失败: %w", err)
	}
	return nil
}

// AddRelation 写入关系三元组。
func (m *Metadata) AddRelation(rel Relation) error {
	if rel.CreatedAt == 0 {
		rel.CreatedAt = float64(time.Now().UnixNano()) / 1e9
	}
	result := m.db.Where("hash = ?", rel.Hash).FirstOrCreate(&rel)
	if result.Error != nil {
		return fmt.Errorf("写入关系失败: %w", result.Error)
	}
	return nil
}

// GetRelationsByEntity 返回与实体相关的关系。
//
// 查询失败时返回空切片并记日志（调用方只把它当作「没有相关关系」）。
func (m *Metadata) GetRelationsByEntity(entityName string) []Relation {
	var rels []Relation
	name := strings.ToLower(strings.TrimSpace(entityName))
	if err := m.db.Where("(LOWER(subject) = ? OR LOWER(object) = ?) AND (is_inactive IS NULL OR is_inactive = 0)", name, name).Find(&rels).Error; err != nil {
		log.Warnf("按实体查询关系失败: %v", err)
		return nil
	}
	return rels
}

// CountParagraphs 返回活跃段落数（不含软删除）。
func (m *Metadata) CountParagraphs() int64 {
	var count int64
	if err := m.db.Model(&Paragraph{}).Where("is_deleted IS NULL OR is_deleted = 0").Count(&count).Error; err != nil {
		log.Warnf("统计段落数失败: %v", err)
		return 0
	}
	return count
}

// CountRelations 返回活跃关系数。
func (m *Metadata) CountRelations() int64 {
	var count int64
	if err := m.db.Model(&Relation{}).Where("is_inactive IS NULL OR is_inactive = 0").Count(&count).Error; err != nil {
		log.Warnf("统计关系数失败: %v", err)
		return 0
	}
	return count
}

// CountEpisodes 返回情景数。
func (m *Metadata) CountEpisodes() int64 {
	var count int64
	if err := m.db.Model(&Episode{}).Count(&count).Error; err != nil {
		log.Warnf("统计情景数失败: %v", err)
		return 0
	}
	return count
}

// CountProfiles 返回画像数。
func (m *Metadata) CountProfiles() int64 {
	var count int64
	if err := m.db.Model(&Profile{}).Count(&count).Error; err != nil {
		log.Warnf("统计画像数失败: %v", err)
		return 0
	}
	return count
}

// SearchFTS 使用 FTS5 BM25 或 in-Go 倒排索引检索段落。
//
// 返回 (hash, content, score) 列表，按相关性降序。
func (m *Metadata) SearchFTS(query string, limit int, allowedHashes map[string]bool) []FTSHit {
	if limit <= 0 {
		limit = 20
	}
	if m.ftsReady {
		return m.searchFTS5(query, limit, allowedHashes)
	}
	return m.searchInverted(query, limit, allowedHashes)
}

// FTSHit 是一次全文检索命中。
type FTSHit struct {
	Hash    string
	Content string
	Score   float64
}

func (m *Metadata) searchFTS5(query string, limit int, allowedHashes map[string]bool) []FTSHit {
	matchQuery := BuildFTSMatchQuery(query)
	if matchQuery == "" {
		return nil
	}

	type ftsRow struct {
		Hash      string  `gorm:"column:hash"`
		Content   string  `gorm:"column:content"`
		BM25Score float64 `gorm:"column:bm25_score"`
	}
	var rows []ftsRow

	// 允许集合必须下推到 SQL：
	// 之前是先 LIMIT 再在 Go 侧过滤 allowedHashes，
	// 于是「前 limit 条里恰好没有允许的 hash」时会漏掉本该命中的记忆；
	// 而 in-Go 倒排索引路径是先过滤再取前 limit —— 两条路径口径不一致。
	sqlText := `
		SELECT p.hash, p.content, bm25(paragraphs_fts) AS bm25_score
		FROM paragraphs_fts
		JOIN paragraphs p ON p.rowid = paragraphs_fts.rowid
		WHERE paragraphs_fts MATCH ?
		  AND (p.is_deleted IS NULL OR p.is_deleted = 0)`
	args := []any{matchQuery}
	if allowedHashes != nil {
		if len(allowedHashes) == 0 {
			return nil
		}
		hashes := make([]string, 0, len(allowedHashes))
		for h, allowed := range allowedHashes {
			if allowed {
				hashes = append(hashes, h)
			}
		}
		if len(hashes) == 0 {
			return nil
		}
		sqlText += " AND p.hash IN ?"
		args = append(args, hashes)
	}
	sqlText += " ORDER BY bm25_score ASC LIMIT ?"
	args = append(args, limit)

	// bm25() 返回越小越相关，取负作为 score
	err := m.db.Raw(sqlText, args...).Scan(&rows).Error
	if err != nil {
		// 查询失败不能被静默吞掉：否则「索引坏了 / MATCH 语法出错」
		// 表现得和「没搜到任何东西」完全一样，排查时毫无线索。
		//
		// 注意这里只记录不返回错误：SearchFTS 的签名没有 error 返回值，
		// 且检索失败应当降级为「无结果」而不是让整个调用链崩掉。
		log.Warnf("FTS5 检索失败 (query=%q): %v", query, err)
		return nil
	}
	if len(rows) == 0 {
		return nil
	}

	hits := make([]FTSHit, 0, len(rows))
	for _, row := range rows {
		if allowedHashes != nil && !allowedHashes[row.Hash] {
			continue
		}
		hits = append(hits, FTSHit{
			Hash:    row.Hash,
			Content: row.Content,
			Score:   -row.BM25Score, // bm25 越小越相关，取反作为相对分数
		})
	}
	return hits
}

// BuildFTSMatchQuery 构造 FTS5 MATCH 查询字符串。
//
// ## 为什么用 phrase 而不是 OR
//
// 以前这里把所有 token 用 OR 连接，于是查询「数据库」会同时命中
// 「数据库迁移到新版本」与「数据备份策略」—— 后者只是碰巧含有「数据」这个
// bigram，与用户要找的「数据库」根本不是一回事。
//
// 噪声召回的代价很实在：召回结果会被注入模型的上下文，
// 多出来的噪声既挤占上下文预算，又可能把模型带偏。
//
// 改成 **phrase** 语义后：
//   - CJK 查询「数据库」→ `"数据 据库"`（两个 bigram 必须**相邻且有序**），
//     只有真的含「数据库」这个词组的文档才命中；
//   - 英文查询仍是单词 OR（「hello world」命中含 hello 或 world 的文档）——
//     英文单词本身就是完整的语义单元，不需要相邻。
//
// CJK 的 phrase 用 bigram 序列表达：FTS5 的 phrase 语义就是
// 「这些 token 连续出现且顺序一致」，而 bigram 序列连续出现
// 等价于原字符串连续出现（「数据」「据库」相邻 ⇔ 「数据库」相邻）。
func BuildFTSMatchQuery(query string) string {
	groups := retrieval.QueryGroups(query)
	if len(groups) == 0 {
		return ""
	}
	safe := make([]string, 0, len(groups))
	for _, g := range groups {
		quoted := quoteFTSTokens(g.Tokens)
		if quoted == "" {
			continue
		}
		if g.IsCJK {
			// CJK 组用 phrase：bigram 必须相邻且有序。
			safe = append(safe, quoted)
			continue
		}
		// 英文/数字组：单词之间是 OR。
		safe = append(safe, quoted)
	}
	if len(safe) == 0 {
		return ""
	}
	// 限制 token 数量
	if len(safe) > 64 {
		safe = safe[:64]
	}
	// 组与组之间用 OR：不同片段命中任一即可。
	return strings.Join(safe, " OR ")
}

// quoteFTSTokens 把一组 token 包成 FTS5 查询片段。
//
// 每个 token 用双引号包裹并转义内部双引号；
// 多个 token 之间用空格连接 —— 在双引号内，空格表示**相邻**（phrase 语义）。
//
// 单个 token 时就是一个普通的精确匹配项。
func quoteFTSTokens(tokens []string) string {
	parts := make([]string, 0, len(tokens))
	for _, token := range tokens {
		escaped := strings.ReplaceAll(token, `"`, `""`)
		escaped = strings.TrimSpace(escaped)
		if escaped == "" {
			continue
		}
		parts = append(parts, escaped)
	}
	if len(parts) == 0 {
		return ""
	}
	return `"` + strings.Join(parts, " ") + `"`
}

// TokenizeForFTS 对文本分词（索引侧与查询侧共用）。
//
// 分词规则集中在 internal/memory/retrieval/tokenize.go：
//   - 英文/数字按 [a-z0-9]+ 切（下划线是分隔符，与 unicode61 一致）；
//   - CJK 连续段长度 ≥2 时产出**重叠 bigram**（「数据库」→「数据」「据库」）；
//   - CJK 连续段长度为 1 时产出 **unigram**（「库」→「库」）。
//
// 以前这里还会把 CJK 整段也作为一个 token 存进索引，
// 于是查询侧（只有 bigram）永远匹配不上整段 —— 整段 token 是**死重量**：
// 占着索引空间，却没有任何查询能命中它。
//
// 现在整段不再入索引，索引里只有 bigram/unigram，
// 查询侧也产出同样的 token ⇒ 索引侧与查询侧口径完全一致。
func TokenizeForFTS(text string) []string {
	return retrieval.TokenizeUnique(text)
}

// EscapeFTSQuery 转义 FTS5 查询中的特殊字符。
//
// FTS5 中双引号需要翻倍，其他特殊字符通过引号包裹消除含义。
func EscapeFTSQuery(token string) string {
	return strings.ReplaceAll(token, `"`, `""`)
}

// updateInvertedIndex 更新 in-Go 倒排索引。
//
// 并发安全：整个函数持有 invMu 写锁。
// 之前这里不加锁地改 map，而 searchInverted 同时在读 —— 真实的数据竞争，
// `go test -race` 会直接报 DATA RACE。
func (m *Metadata) updateInvertedIndex(hash, content string) {
	tokens := TokenizeForFTS(content)
	tf := make(map[string]int)
	for _, token := range tokens {
		tf[token]++
	}

	m.invMu.Lock()
	defer m.invMu.Unlock()

	// 先移除旧条目（内容可能被更新）
	m.removeFromInvertedIndexLocked(hash)

	for token, freq := range tf {
		if m.invertedIndex[token] == nil {
			m.invertedIndex[token] = make(map[string]int)
		}
		m.invertedIndex[token][hash] = freq
	}
	// 记录 token 序列（phrase 查询需要位置/相邻信息）。
	m.invSeq[hash] = tokens
	// 记录 token 序列（phrase 查询需要位置/相邻信息）。
	m.invSeq[hash] = tokens
	// docCount 必须反映**当前实际在索引里的文档数**：
	// 重复写入同一个 hash 不能再 +1，否则 N 虚高、IDF 被压低。
	if !m.invDocs[hash] {
		m.invDocs[hash] = true
		m.docCount++
	}
}

// removeFromInvertedIndex 从 in-Go 倒排索引移除段落。
func (m *Metadata) removeFromInvertedIndex(hash string) {
	m.invMu.Lock()
	defer m.invMu.Unlock()
	m.removeFromInvertedIndexLocked(hash)
}

// removeFromInvertedIndexLocked 移除索引条目（调用方必须已持有 invMu 写锁）。
func (m *Metadata) removeFromInvertedIndexLocked(hash string) {
	for term, docs := range m.invertedIndex {
		if _, ok := docs[hash]; ok {
			delete(docs, hash)
			if len(docs) == 0 {
				delete(m.invertedIndex, term)
			}
		}
	}
	delete(m.invSeq, hash)
	// 文档数同步减少，否则 BM25 的 N 会一直偏大。
	if m.invDocs[hash] {
		delete(m.invDocs, hash)
		if m.docCount > 0 {
			m.docCount--
		}
	}
}

// searchInverted 使用 in-Go 倒排索引执行 BM25 检索。
//
// 这是 FTS5 不可用时的 fallback，API 与 searchFTS5 完全一致。
//
// 并发安全：读取索引结构时持有 invMu 读锁；
// 回表查 SQLite 在锁外执行（锁作用域收紧，避免把 DB IO 算进临界区）。
func (m *Metadata) searchInverted(query string, limit int, allowedHashes map[string]bool) []FTSHit {
	groups := retrieval.QueryGroups(query)
	if len(groups) == 0 {
		return nil
	}

	// BM25 参数
	k1 := 1.5
	b := 0.75

	// 先在读锁内算出每个候选文档的分数与文档长度。
	m.invMu.RLock()
	scores, n := m.scoreInvertedLocked(groups, k1, b, allowedHashes)
	m.invMu.RUnlock()

	if n == 0 || len(scores) == 0 {
		return nil
	}

	// 回表获取内容（锁外执行 DB 查询）
	hits := make([]FTSHit, 0, len(scores))
	for hash, score := range scores {
		var p Paragraph
		if err := m.db.Where("hash = ? AND (is_deleted IS NULL OR is_deleted = 0)", hash).First(&p).Error; err != nil {
			continue
		}
		hits = append(hits, FTSHit{Hash: hash, Content: p.Content, Score: score})
	}

	// 按 score 降序
	sortFTSHitsDesc(hits)

	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// scoreInvertedLocked 计算 BM25 分数（调用方必须已持有 invMu 读锁）。
//
// 返回：文档分数表、文档总数 N。
//
// ## 组（group）语义
//
// 查询被切成若干「组」，每组是一段连续的原文片段：
//
//   - CJK 组：组内 bigram 必须**全部出现且相邻有序**（phrase 语义）——
//     「数据库」不会命中「数据备份策略」；
//   - 英文/数字组：组内只有一个词，要求它出现。
//
// 组与组之间是 OR：命中任意一组即算命中。
//
// 这套语义必须与 FTS5 路径（BuildFTSMatchQuery 生成的 MATCH 表达式）**完全一致**，
// 否则两条路径对同一个查询给出不同的结果集 —— 那就失去了「可自由切换后端」的前提。
func (m *Metadata) scoreInvertedLocked(groups []retrieval.Group, k1, b float64, allowedHashes map[string]bool) (map[string]float64, int) {
	// 计算平均文档长度
	totalLen := 0
	docLens := make(map[string]int)
	for _, docs := range m.invertedIndex {
		for hash, tf := range docs {
			docLens[hash] += tf
		}
	}
	for _, l := range docLens {
		totalLen += l
	}
	avgDL := 0.0
	if m.docCount > 0 && len(docLens) > 0 {
		avgDL = float64(totalLen) / float64(len(docLens))
	}

	// 计算每个 token 的 IDF
	n := m.docCount
	if n == 0 {
		return nil, 0
	}

	scores := make(map[string]float64)
	for _, group := range groups {
		// 该组命中的文档（组内 token 必须全部满足）。
		matched := m.matchGroupLocked(group)
		for hash := range matched {
			if allowedHashes != nil && !allowedHashes[hash] {
				continue
			}
			// 分数 = 组内各 token 的 BM25 贡献之和。
			for _, token := range group.Tokens {
				docs := m.invertedIndex[token]
				if len(docs) == 0 {
					continue
				}
				tf := docs[hash]
				if tf == 0 {
					continue
				}
				df := len(docs)
				idf := naturalLog((float64(n)-float64(df)+0.5)/(float64(df)+0.5) + 1.0)
				dl := float64(docLens[hash])
				tfNorm := (float64(tf) * (k1 + 1)) / (float64(tf) + k1*(1-b+b*dl/max(avgDL, 1e-12)))
				scores[hash] += idf * tfNorm
			}
		}
	}
	return scores, n
}

// matchGroupLocked 返回满足一个查询组的文档 hash 集合。
//
// 调用方必须已持有 invMu 读锁（或写锁）。
//
// CJK 组要求组内 token 在文档的 token 序列里**连续且有序**；
// 英文/数字组只有一个 token，要求它出现即可。
func (m *Metadata) matchGroupLocked(group retrieval.Group) map[string]bool {
	out := make(map[string]bool)
	if len(group.Tokens) == 0 {
		return out
	}

	// 候选集：组内第一个 token 出现过的文档。
	candidates := m.invertedIndex[group.Tokens[0]]
	if len(candidates) == 0 {
		return out
	}

	for hash := range candidates {
		if allowed := m.groupMatchesLocked(hash, group); allowed {
			out[hash] = true
		}
	}
	return out
}

// groupMatchesLocked 判断某个文档是否满足一个查询组。
func (m *Metadata) groupMatchesLocked(hash string, group retrieval.Group) bool {
	// 组内所有 token 都必须出现。
	for _, token := range group.Tokens {
		if docs := m.invertedIndex[token]; docs == nil || docs[hash] == 0 {
			return false
		}
	}
	if !group.IsCJK || len(group.Tokens) == 1 {
		// 英文/数字组（以及只有一个 token 的组）只需要「出现」。
		return true
	}
	// CJK 组：token 必须**连续且有序**地出现在文档的 token 序列里。
	//
	// 这正是 FTS5 phrase 查询的语义（bigram 序列连续 ⇔ 原词组连续）。
	seq := m.invSeq[hash]
	if len(seq) == 0 {
		return false
	}
	return containsSubsequence(seq, group.Tokens)
}

// containsSubsequence 判断 seq 是否包含 sub 作为**连续子序列**（顺序一致）。
func containsSubsequence(seq, sub []string) bool {
	if len(sub) == 0 {
		return true
	}
	if len(sub) > len(seq) {
		return false
	}
	for i := 0; i+len(sub) <= len(seq); i++ {
		match := true
		for j := range sub {
			if seq[i+j] != sub[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// sortFTSHitsDesc 按分数降序排序 FTS 命中。
func sortFTSHitsDesc(hits []FTSHit) {
	for i := 0; i < len(hits); i++ {
		for j := i + 1; j < len(hits); j++ {
			if hits[j].Score > hits[i].Score {
				hits[i], hits[j] = hits[j], hits[i]
			}
		}
	}
}

// countWords 统计词数（简单按空格分词）。
func countWords(text string) int {
	if text == "" {
		return 0
	}
	return len(strings.Fields(text))
}

// log 自然对数（避免引入 math 包到非算法文件）。
func naturalLog(x float64) float64 {
	// math.Log 的包装，方便测试 mock
	if x <= 0 {
		return 0
	}
	return mathLog(x)
}

// Package db 提供 wzai 的持久化层。
//
// 对应 Python 版 src/common/database/*：使用 GORM + SQLite（纯 Go 驱动，无需 CGO），
// 表名与字段名与 Python 版保持一致，便于直接复用既有数据库文件。
package db

import (
	"time"
)

// ImageType 是图片类型。
type ImageType string

// 图片类型常量。
const (
	ImageEmoji ImageType = "emoji"
	ImageImage ImageType = "image"
)

// ModifiedBy 表示表达方式的修改来源。
type ModifiedBy string

// 修改来源常量。
const (
	ModifiedByAI   ModifiedBy = "AI"
	ModifiedByUser ModifiedBy = "USER"
)

// JargonCreatedBy 表示黑话的创建来源。
type JargonCreatedBy string

// 黑话创建来源常量。
const (
	JargonCreatedByAI     JargonCreatedBy = "AI"
	JargonCreatedByManual JargonCreatedBy = "MANUAL"
)

// Message 对应 mai_messages 表。
type Message struct {
	ID                 uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	MessageID          string     `gorm:"column:message_id;size:255;index" json:"message_id"`
	Timestamp          time.Time  `gorm:"column:timestamp" json:"timestamp"`
	ReceivedAt         *time.Time `gorm:"column:received_at;index" json:"received_at,omitempty"`
	Platform           string     `gorm:"column:platform;size:100;index" json:"platform"`
	AccountID          *string    `gorm:"column:account_id;size:255" json:"account_id,omitempty"`
	Scope              *string    `gorm:"column:scope;size:255" json:"scope,omitempty"`
	UserID             string     `gorm:"column:user_id;size:255;index" json:"user_id"`
	UserNickname       string     `gorm:"column:user_nickname;size:255;index" json:"user_nickname"`
	UserCardname       *string    `gorm:"column:user_cardname;size:255" json:"user_cardname,omitempty"`
	GroupID            *string    `gorm:"column:group_id;size:255;index" json:"group_id,omitempty"`
	GroupName          *string    `gorm:"column:group_name;size:255" json:"group_name,omitempty"`
	IsMentioned        bool       `gorm:"column:is_mentioned" json:"is_mentioned"`
	IsAt               bool       `gorm:"column:is_at" json:"is_at"`
	SessionID          string     `gorm:"column:session_id;size:255;index;index:ix_mai_messages_session_id_timestamp,priority:1" json:"session_id"`
	ReplyTo            *string    `gorm:"column:reply_to;size:255" json:"reply_to,omitempty"`
	IsEmoji            bool       `gorm:"column:is_emoji" json:"is_emoji"`
	IsPicture          bool       `gorm:"column:is_picture" json:"is_picture"`
	IsCommand          bool       `gorm:"column:is_command" json:"is_command"`
	IsNotify           bool       `gorm:"column:is_notify" json:"is_notify"`
	RawContent         []byte     `gorm:"column:raw_content" json:"-"`
	ProcessedPlainText *string    `gorm:"column:processed_plain_text;type:text" json:"processed_plain_text,omitempty"`
	AdditionalConfig   *string    `gorm:"column:additional_config;type:text" json:"additional_config,omitempty"`
	ReplyFrequency     *float64   `gorm:"column:reply_frequency" json:"reply_frequency,omitempty"`
}

// TableName 返回表名。
func (Message) TableName() string { return "mai_messages" }

// ModelTaskUsage 对应 model_task_usage 表。
type ModelTaskUsage struct {
	BucketTime      time.Time `gorm:"column:bucket_time;primaryKey" json:"bucket_time"`
	TaskName        string    `gorm:"column:task_name;size:100;primaryKey" json:"task_name"`
	ModelName       string    `gorm:"column:model_name;size:255;primaryKey" json:"model_name"`
	ModelIdentifier string    `gorm:"column:model_identifier;size:255;primaryKey" json:"model_identifier"`
	ProviderName    string    `gorm:"column:provider_name;size:255;primaryKey" json:"provider_name"`
	RequestCount    int       `gorm:"column:request_count" json:"request_count"`
	FailureCount    int       `gorm:"column:failure_count" json:"failure_count"`
	SuccessDuration float64   `gorm:"column:success_duration" json:"success_duration"`
}

// TableName 返回表名。
func (ModelTaskUsage) TableName() string { return "model_task_usage" }

// ModelUsage 对应 llm_usage 表。
type ModelUsage struct {
	ID                    uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	ModelName             string    `gorm:"column:model_name;size:255;index" json:"model_name"`
	ModelAssignName       *string   `gorm:"column:model_assign_name;size:255;index" json:"model_assign_name,omitempty"`
	ModelAPIProviderName  string    `gorm:"column:model_api_provider_name;size:255;index" json:"model_api_provider_name"`
	SessionID             string    `gorm:"column:session_id;size:255;index" json:"session_id"`
	TaskName              *string   `gorm:"column:task_name;size:100;index" json:"task_name,omitempty"`
	RequestType           string    `gorm:"column:request_type;size:50" json:"request_type"`
	TimeCost              float64   `gorm:"column:time_cost" json:"time_cost"`
	Timestamp             time.Time `gorm:"column:timestamp;index" json:"timestamp"`
	PromptTokens          int       `gorm:"column:prompt_tokens" json:"prompt_tokens"`
	CompletionTokens      int       `gorm:"column:completion_tokens" json:"completion_tokens"`
	TotalTokens           int       `gorm:"column:total_tokens" json:"total_tokens"`
	PromptCacheEnabled    bool      `gorm:"column:prompt_cache_enabled;default:false" json:"prompt_cache_enabled"`
	PromptCacheHitTokens  int       `gorm:"column:prompt_cache_hit_tokens;default:0" json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens int       `gorm:"column:prompt_cache_miss_tokens;default:0" json:"prompt_cache_miss_tokens"`
	Cost                  float64   `gorm:"column:cost" json:"cost"`
	// Failed 标记这次调用是否失败。
	//
	// 用 bool 而不是「TimeCost <= 0」来推断失败：TimeCost 是延迟（秒），
	// 正常调用几乎不可能恰好为 0，用它当失败标志会让失败数恒为 0。
	// 默认 false 兼容历史数据（历史行都是成功调用）。
	Failed bool `gorm:"column:failed;default:false;index" json:"failed"`
	// ErrorMessage 是失败时的错误摘要（成功时为空）。
	ErrorMessage string `gorm:"column:error_message;size:500" json:"error_message,omitempty"`
}

// TableName 返回表名。
func (ModelUsage) TableName() string { return "llm_usage" }

// Image 对应 images 表，同时承载表情与普通图片。
type Image struct {
	ID           uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	ImageHash    string     `gorm:"column:image_hash;size:255;index" json:"image_hash"`
	Description  string     `gorm:"column:description;type:text" json:"description"`
	FullPath     string     `gorm:"column:full_path;size:1024" json:"full_path"`
	ImageType    ImageType  `gorm:"column:image_type;size:16;type:text" json:"image_type"`
	QueryCount   int        `gorm:"column:query_count" json:"query_count"`
	IsRegistered bool       `gorm:"column:is_registered" json:"is_registered"`
	IsBanned     bool       `gorm:"column:is_banned" json:"is_banned"`
	NoFileFlag   bool       `gorm:"column:no_file_flag" json:"no_file_flag"`
	RecordTime   time.Time  `gorm:"column:record_time;index" json:"record_time"`
	RegisterTime *time.Time `gorm:"column:register_time" json:"register_time,omitempty"`
	LastUsedTime *time.Time `gorm:"column:last_used_time" json:"last_used_time,omitempty"`
	VLMProcessed bool       `gorm:"column:vlm_processed" json:"vlm_processed"`
}

// TableName 返回表名。
func (Image) TableName() string { return "images" }

// ToolRecord 对应 tool_records 表。
type ToolRecord struct {
	ID            uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	ToolID        string    `gorm:"column:tool_id;size:255;index" json:"tool_id"`
	Timestamp     time.Time `gorm:"column:timestamp;index" json:"timestamp"`
	SessionID     string    `gorm:"column:session_id;size:255;index" json:"session_id"`
	ToolName      string    `gorm:"column:tool_name;size:255;index;index:ix_tool_records_tool_name_timestamp,priority:1" json:"tool_name"`
	ToolReasoning *string   `gorm:"column:tool_reasoning;type:text" json:"tool_reasoning,omitempty"`
	ToolData      *string   `gorm:"column:tool_data;type:text" json:"tool_data,omitempty"`
}

// TableName 返回表名。
func (ToolRecord) TableName() string { return "tool_records" }

// MaisakaMonitorEvent 对应 maisaka_monitor_events 表。
type MaisakaMonitorEvent struct {
	EventID       uint      `gorm:"column:event_id;primaryKey;autoIncrement" json:"event_id"`
	EventType     string    `gorm:"column:event_type;size:100;index:ix_maisaka_monitor_events_type_event,priority:1" json:"event_type"`
	SessionID     string    `gorm:"column:session_id;size:255;index:ix_maisaka_monitor_events_session_event,priority:1" json:"session_id"`
	Timestamp     float64   `gorm:"column:timestamp" json:"timestamp"`
	SchemaVersion int       `gorm:"column:schema_version;default:1" json:"schema_version"`
	PayloadJSON   string    `gorm:"column:payload_json;type:text" json:"payload_json"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 返回表名。
func (MaisakaMonitorEvent) TableName() string { return "maisaka_monitor_events" }

// OneTimeMaintenanceTask 对应 one_time_maintenance_tasks 表。
type OneTimeMaintenanceTask struct {
	TaskName    string     `gorm:"column:task_name;size:100;primaryKey" json:"task_name"`
	Phase       string     `gorm:"column:phase;size:50" json:"phase"`
	Status      string     `gorm:"column:status;size:50" json:"status"`
	CursorID    int64      `gorm:"column:cursor_id" json:"cursor_id"`
	StatsJSON   string     `gorm:"column:stats_json;type:text" json:"stats_json"`
	LastError   *string    `gorm:"column:last_error;type:text" json:"last_error,omitempty"`
	CompletedAt *time.Time `gorm:"column:completed_at" json:"completed_at,omitempty"`
	UpdatedAt   time.Time  `gorm:"column:updated_at;index" json:"updated_at"`
}

// TableName 返回表名。
func (OneTimeMaintenanceTask) TableName() string { return "one_time_maintenance_tasks" }

// StatisticsAggregationCursor 对应 statistics_aggregation_cursors 表。
type StatisticsAggregationCursor struct {
	SourceName      string    `gorm:"column:source_name;size:100;primaryKey" json:"source_name"`
	LastProcessedID int64     `gorm:"column:last_processed_id" json:"last_processed_id"`
	UpdatedAt       time.Time `gorm:"column:updated_at;index" json:"updated_at"`
}

// TableName 返回表名。
func (StatisticsAggregationCursor) TableName() string { return "statistics_aggregation_cursors" }

// StatisticsMessageHourly 对应 statistics_message_hourly 表。
type StatisticsMessageHourly struct {
	ID              uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	BucketTime      time.Time `gorm:"column:bucket_time;index" json:"bucket_time"`
	ChatID          string    `gorm:"column:chat_id;size:255;uniqueIndex:uq_statistics_message_hourly_bucket_chat,priority:2" json:"chat_id"`
	ChatName        string    `gorm:"column:chat_name;size:255" json:"chat_name"`
	ChatType        string    `gorm:"column:chat_type;size:20" json:"chat_type"`
	MessageCount    int       `gorm:"column:message_count" json:"message_count"`
	LatestTimestamp time.Time `gorm:"column:latest_timestamp" json:"latest_timestamp"`
}

// TableName 返回表名。
func (StatisticsMessageHourly) TableName() string { return "statistics_message_hourly" }

// StatisticsToolHourly 对应 statistics_tool_hourly 表。
type StatisticsToolHourly struct {
	ID         uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	BucketTime time.Time `gorm:"column:bucket_time;index" json:"bucket_time"`
	ToolName   string    `gorm:"column:tool_name;size:255" json:"tool_name"`
	CallCount  int       `gorm:"column:call_count" json:"call_count"`
}

// TableName 返回表名。
func (StatisticsToolHourly) TableName() string { return "statistics_tool_hourly" }

// StatisticsModelHourly 对应 statistics_model_hourly 表。
type StatisticsModelHourly struct {
	ID               uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	BucketTime       time.Time `gorm:"column:bucket_time;index" json:"bucket_time"`
	RequestType      string    `gorm:"column:request_type;size:100" json:"request_type"`
	ModuleName       string    `gorm:"column:module_name;size:100" json:"module_name"`
	ProviderName     string    `gorm:"column:provider_name;size:255" json:"provider_name"`
	ModelName        string    `gorm:"column:model_name;size:255" json:"model_name"`
	RequestCount     int       `gorm:"column:request_count" json:"request_count"`
	PromptTokens     int       `gorm:"column:prompt_tokens" json:"prompt_tokens"`
	CompletionTokens int       `gorm:"column:completion_tokens" json:"completion_tokens"`
	TotalTokens      int       `gorm:"column:total_tokens" json:"total_tokens"`
	Cost             float64   `gorm:"column:cost" json:"cost"`
	TimeCostSum      float64   `gorm:"column:time_cost_sum" json:"time_cost_sum"`
	TimeCostSqSum    float64   `gorm:"column:time_cost_sq_sum" json:"time_cost_sq_sum"`
}

// TableName 返回表名。
func (StatisticsModelHourly) TableName() string { return "statistics_model_hourly" }

// HighFrequencyTerm 对应 high_frequency_terms 表。
type HighFrequencyTerm struct {
	ID               uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	ChatID           string    `gorm:"column:chat_id;size:255;index" json:"chat_id"`
	Term             string    `gorm:"column:term;type:text" json:"term"`
	Rank             int       `gorm:"column:rank" json:"rank"`
	OccurrenceCount  int       `gorm:"column:occurrence_count" json:"occurrence_count"`
	MessageCount     int       `gorm:"column:message_count" json:"message_count"`
	Frequency        float64   `gorm:"column:frequency" json:"frequency"`
	MessageFrequency float64   `gorm:"column:message_frequency" json:"message_frequency"`
	CreatedAt        time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt        time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 返回表名。
func (HighFrequencyTerm) TableName() string { return "high_frequency_terms" }

// OnlineTime 对应 online_time 表。
type OnlineTime struct {
	ID              uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	Timestamp       time.Time `gorm:"column:timestamp;index" json:"timestamp"`
	DurationMinutes int       `gorm:"column:duration_minutes" json:"duration_minutes"`
	StartTimestamp  time.Time `gorm:"column:start_timestamp" json:"start_timestamp"`
	EndTimestamp    time.Time `gorm:"column:end_timestamp" json:"end_timestamp"`
}

// TableName 返回表名。
func (OnlineTime) TableName() string { return "online_time" }

// Expression 对应 expressions 表。
type Expression struct {
	ID             uint        `gorm:"primaryKey;autoIncrement" json:"id"`
	Situation      string      `gorm:"column:situation;size:255;index" json:"situation"`
	Style          string      `gorm:"column:style;size:255;index" json:"style"`
	ContentList    string      `gorm:"column:content_list;type:text" json:"content_list"`
	Count          int         `gorm:"column:count" json:"count"`
	LastActiveTime time.Time   `gorm:"column:last_active_time;index" json:"last_active_time"`
	CreateTime     time.Time   `gorm:"column:create_time" json:"create_time"`
	SessionID      *string     `gorm:"column:session_id;size:255" json:"session_id,omitempty"`
	Checked        bool        `gorm:"column:checked" json:"checked"`
	ModifiedBy     *ModifiedBy `gorm:"column:modified_by;size:8" json:"modified_by,omitempty"`
}

// TableName 返回表名。
func (Expression) TableName() string { return "expressions" }

// Jargon 对应 jargons 表。
type Jargon struct {
	ID                 uint            `gorm:"primaryKey;autoIncrement" json:"id"`
	Content            string          `gorm:"column:content;size:255;index" json:"content"`
	EvidenceMessages   *string         `gorm:"column:evidence_messages;type:text" json:"evidence_messages,omitempty"`
	Meaning            string          `gorm:"column:meaning;type:text" json:"meaning"`
	SessionIDDict      string          `gorm:"column:session_id_dict;type:text" json:"session_id_dict"`
	Count              int             `gorm:"column:count" json:"count"`
	IsJargon           *bool           `gorm:"column:is_jargon" json:"is_jargon,omitempty"`
	IsComplete         bool            `gorm:"column:is_complete" json:"is_complete"`
	IsGlobal           bool            `gorm:"column:is_global" json:"is_global"`
	LastInferenceCount int             `gorm:"column:last_inference_count" json:"last_inference_count"`
	CreatedBy          JargonCreatedBy `gorm:"column:created_by;size:8" json:"created_by"`
	CreatedTimestamp   time.Time       `gorm:"column:created_timestamp;index" json:"created_timestamp"`
	UpdatedTimestamp   time.Time       `gorm:"column:updated_timestamp;index" json:"updated_timestamp"`
}

// TableName 返回表名。
func (Jargon) TableName() string { return "jargons" }

// BinaryData 对应 binary_data 表。
type BinaryData struct {
	ID       uint   `gorm:"primaryKey;autoIncrement" json:"id"`
	DataHash string `gorm:"column:data_hash;size:255;index" json:"data_hash"`
	FullPath string `gorm:"column:full_path;size:1024" json:"full_path"`
}

// TableName 返回表名。
func (BinaryData) TableName() string { return "binary_data" }

// PersonInfo 对应 person_info 表。
type PersonInfo struct {
	ID             uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	IsKnown        bool       `gorm:"column:is_known" json:"is_known"`
	PersonID       string     `gorm:"column:person_id;size:255;uniqueIndex" json:"person_id"`
	PersonName     *string    `gorm:"column:person_name;size:255" json:"person_name,omitempty"`
	NameReason     *string    `gorm:"column:name_reason;type:text" json:"name_reason,omitempty"`
	Platform       string     `gorm:"column:platform;size:100;index" json:"platform"`
	UserID         string     `gorm:"column:user_id;size:255;index" json:"user_id"`
	UserNickname   string     `gorm:"column:user_nickname;size:255;index" json:"user_nickname"`
	GroupCardname  *string    `gorm:"column:group_cardname;type:text" json:"group_cardname,omitempty"`
	MemoryPoints   *string    `gorm:"column:memory_points;type:text" json:"memory_points,omitempty"`
	KnowCounts     int        `gorm:"column:know_counts" json:"know_counts"`
	FirstKnownTime *time.Time `gorm:"column:first_known_time" json:"first_known_time,omitempty"`
	LastKnownTime  *time.Time `gorm:"column:last_known_time" json:"last_known_time,omitempty"`
}

// TableName 返回表名。
func (PersonInfo) TableName() string { return "person_info" }

// ChatSession 对应 chat_sessions 表。
type ChatSession struct {
	ID                  uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	SessionID           string     `gorm:"column:session_id;size:255;uniqueIndex" json:"session_id"`
	CreatedTimestamp    time.Time  `gorm:"column:created_timestamp;index" json:"created_timestamp"`
	LastActiveTimestamp *time.Time `gorm:"column:last_active_timestamp;index" json:"last_active_timestamp,omitempty"`
	UserID              *string    `gorm:"column:user_id;size:255;index" json:"user_id,omitempty"`
	UserNickname        *string    `gorm:"column:user_nickname;size:255" json:"user_nickname,omitempty"`
	UserCardname        *string    `gorm:"column:user_cardname;size:255" json:"user_cardname,omitempty"`
	GroupID             *string    `gorm:"column:group_id;size:255;index" json:"group_id,omitempty"`
	GroupName           *string    `gorm:"column:group_name;size:255" json:"group_name,omitempty"`
	Platform            string     `gorm:"column:platform;size:100;index" json:"platform"`
	AccountID           *string    `gorm:"column:account_id;size:255;index" json:"account_id,omitempty"`
	Scope               *string    `gorm:"column:scope;size:255;index" json:"scope,omitempty"`
}

// TableName 返回表名。
func (ChatSession) TableName() string { return "chat_sessions" }

// BotPlatformAccount 对应 bot_platform_accounts 表。
type BotPlatformAccount struct {
	ID              uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	Platform        string     `gorm:"column:platform;size:100;index" json:"platform"`
	AccountID       string     `gorm:"column:account_id;size:255;index" json:"account_id"`
	Disabled        bool       `gorm:"column:disabled;index" json:"disabled"`
	FirstSeenAt     time.Time  `gorm:"column:first_seen_at" json:"first_seen_at"`
	LastSeenAt      time.Time  `gorm:"column:last_seen_at;index" json:"last_seen_at"`
	DisabledAt      *time.Time `gorm:"column:disabled_at" json:"disabled_at,omitempty"`
	LastSource      string     `gorm:"column:last_source;size:32" json:"last_source"`
	LastAdapterID   *string    `gorm:"column:last_adapter_id;size:255" json:"last_adapter_id,omitempty"`
	LastPluginID    *string    `gorm:"column:last_plugin_id;size:255" json:"last_plugin_id,omitempty"`
	LastGatewayName *string    `gorm:"column:last_gateway_name;size:255" json:"last_gateway_name,omitempty"`
}

// TableName 返回表名。
func (BotPlatformAccount) TableName() string { return "bot_platform_accounts" }

// FileAsset 对应 file_assets 表。
type FileAsset struct {
	FileRef         string  `gorm:"column:file_ref;size:64;primaryKey" json:"file_ref"`
	Name            string  `gorm:"column:name" json:"name"`
	MimeType        string  `gorm:"column:mime_type" json:"mime_type"`
	Size            int64   `gorm:"column:size" json:"size"`
	SHA256          string  `gorm:"column:sha256" json:"sha256"`
	Origin          string  `gorm:"column:origin" json:"origin"`
	State           string  `gorm:"column:state" json:"state"`
	Source          string  `gorm:"column:source;type:text" json:"source"`
	SourceKey       *string `gorm:"column:source_key;uniqueIndex" json:"source_key,omitempty"`
	Error           string  `gorm:"column:error" json:"error"`
	CreatedAt       float64 `gorm:"column:created_at" json:"created_at"`
	AccessedAt      float64 `gorm:"column:accessed_at" json:"accessed_at"`
	ReservedBytes   int64   `gorm:"column:reserved_bytes" json:"reserved_bytes"`
	LeasedUntil     float64 `gorm:"column:leased_until" json:"leased_until"`
	OpenReaders     int     `gorm:"column:open_readers" json:"open_readers"`
	TransferID      string  `gorm:"column:transfer_id" json:"transfer_id"`
	TransferStarted float64 `gorm:"column:transfer_started" json:"transfer_started"`
}

// TableName 返回表名。
func (FileAsset) TableName() string { return "file_assets" }

// FileBinding 对应 file_bindings 表。
type FileBinding struct {
	ID        uint    `gorm:"primaryKey;autoIncrement" json:"id"`
	FileRef   string  `gorm:"column:file_ref;size:64;index" json:"file_ref"`
	SessionID string  `gorm:"column:session_id;index" json:"session_id"`
	MessageID string  `gorm:"column:message_id" json:"message_id"`
	CreatedAt float64 `gorm:"column:created_at" json:"created_at"`
}

// TableName 返回表名。
func (FileBinding) TableName() string { return "file_bindings" }

// FileParse 对应 file_parses 表。
type FileParse struct {
	FileRef       string  `gorm:"column:file_ref;size:64;primaryKey" json:"file_ref"`
	ParserVersion string  `gorm:"column:parser_version" json:"parser_version"`
	Encoding      string  `gorm:"column:encoding" json:"encoding"`
	State         string  `gorm:"column:state" json:"state"`
	Error         string  `gorm:"column:error" json:"error"`
	UpdatedAt     float64 `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 返回表名。
func (FileParse) TableName() string { return "file_parses" }

// Note 对应 notes 表——机器人自己的长期笔记（自我备忘录）。
type Note struct {
	ID         uint   `gorm:"primaryKey;autoIncrement" json:"id"`
	Kind       string `gorm:"column:kind;size:16;index" json:"kind"` // fact/decision/todo/insight
	Content    string `gorm:"column:content;type:text" json:"content"`
	SessionID  string `gorm:"column:session_id;size:255;index" json:"session_id"`
	Tags       string `gorm:"column:tags;size:255;index" json:"tags"`
	Importance int    `gorm:"column:importance" json:"importance"` // 1-5
	// Scope 是可见域（public/session/private），守嘴机制的核心字段。
	// 私聊写入默认 private，群聊写入默认 session；空值按 session 处理。
	Scope string `gorm:"column:scope;size:16;index;default:session" json:"scope"`
	// Quotable 是运行时计算字段，不落库（gorm:"-"）。
	//
	// 表示这条笔记在“当前发言场合”能否直接说出来：
	// false = agent 知道（不失忆），但回复里不能复述原文。
	Quotable bool `gorm:"-" json:"quotable"`
	// OwnerUserID 是这条笔记的“归属人”（私聊里的对话对象）。
	//
	// 用途：区分“这是当前说话人自己的私事”与“这是别人的私事”。
	// 前者在群里可以确认“我们私下聊过”（不算泄密，因为本人就在场），
	// 后者连提都不能提。
	OwnerUserID string    `gorm:"column:owner_user_id;size:255;index" json:"owner_user_id,omitempty"`
	Archived    bool      `gorm:"column:archived;index" json:"archived"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at;index" json:"updated_at"`
}

// TableName 返回表名。
func (Note) TableName() string { return "notes" }

// Trigger 对应 triggers 表——AI 自主设置的定时任务。
type Trigger struct {
	ID           uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	Kind         string     `gorm:"column:kind;size:16;index" json:"kind"` // once/interval/daily
	Name         string     `gorm:"column:name;size:255" json:"name"`
	SessionID    string     `gorm:"column:session_id;size:255;index" json:"session_id"`
	Instruction  string     `gorm:"column:instruction;type:text" json:"instruction"`
	RunAt        *time.Time `gorm:"column:run_at" json:"run_at,omitempty"`
	EverySeconds int        `gorm:"column:every_seconds" json:"every_seconds"`
	DailyTime    string     `gorm:"column:daily_time;size:5" json:"daily_time"`
	NextRunAt    *time.Time `gorm:"column:next_run_at;index" json:"next_run_at,omitempty"`
	LastRunAt    *time.Time `gorm:"column:last_run_at" json:"last_run_at,omitempty"`
	Enabled      bool       `gorm:"column:enabled;index" json:"enabled"`
	CreatedAt    time.Time  `gorm:"column:created_at" json:"created_at"`
}

// TableName 返回表名。
func (Trigger) TableName() string { return "triggers" }

// ReplyDedupKey 是已占位/已回复消息键。
//
// 仅在 replyer 原子占位时写入；definite 失败会删除，ambiguous 保留。
// 复合唯一键同时承担跨进程并发去重。
type ReplyDedupKey struct {
	ID        uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	SessionID string    `gorm:"column:session_id;size:255;uniqueIndex:idx_reply_dedup_session_key,priority:1" json:"session_id"`
	DedupKey  string    `gorm:"column:dedup_key;size:1024;uniqueIndex:idx_reply_dedup_session_key,priority:2" json:"dedup_key"`
	CreatedAt time.Time `gorm:"column:created_at;index" json:"created_at"`
}

// TableName 返回表名。
func (ReplyDedupKey) TableName() string { return "reply_dedup_keys" }

// AllModels 返回需要自动迁移的全部模型。
func AllModels() []any {
	return []any{
		&Message{}, &ModelTaskUsage{}, &ModelUsage{}, &Image{}, &ToolRecord{},
		&MaisakaMonitorEvent{}, &OneTimeMaintenanceTask{}, &StatisticsAggregationCursor{},
		&StatisticsMessageHourly{}, &StatisticsToolHourly{}, &StatisticsModelHourly{},
		&HighFrequencyTerm{}, &OnlineTime{}, &Expression{}, &Jargon{}, &BinaryData{},
		&PersonInfo{}, &ChatSession{}, &BotPlatformAccount{},
		&FileAsset{}, &FileBinding{}, &FileParse{}, &Note{}, &Trigger{}, &ReplyDedupKey{},
		&User{}, &UserSession{}, &UserGroup{}, &RegistrationSetting{}, &InviteCode{},
		&Agent{}, &AgentMember{}, &AgentBot{}, &IMIdentity{},
		&GroupSetting{}, &GroupSettingRevision{}, &SandboxTarget{},
		&AuditLog{}, &OneTimeToken{}, &Setting{},
	}
}

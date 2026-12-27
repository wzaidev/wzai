// Package config 负责 wzai 的 TOML 配置装载、校验、热重载与持久化。
//
// 对应 Python 版 src/config/*：
//   - config/bot_config.toml    主配置（本包的 Config）
//   - config/model_config.toml  模型配置（本包 ModelConfig）
//
// Go 版使用 mapstructure 风格的 tag，文件名与字段名保持 Python 版一致，
// 便于用户迁移既有配置文件。
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/paths"
)

// 版本号与 Python 版保持同一语义：主版本.配置结构版本.修订号。
const (
	ConfigVersion      = "8.15.68"
	ModelConfigVersion = "1.17.25"
)

// BotConfigFile 是主配置文件名。
const BotConfigFile = "bot_config.toml"

// ModelConfigFile 是模型配置文件名。
const ModelConfigFile = "model_config.toml"

// Config 是 bot_config.toml 的完整结构。
type Config struct {
	Bot                 BotConfig                 `toml:"bot"`
	Personality         PersonalityConfig         `toml:"personality"`
	Chat                ChatConfig                `toml:"chat"`
	MessageReceive      MessageReceiveConfig      `toml:"message_receive"`
	Visual              VisualConfig              `toml:"visual"`
	Emoji               EmojiConfig               `toml:"emoji"`
	Expression          ExpressionConfig          `toml:"expression"`
	Jargon              JargonConfig              `toml:"jargon"`
	AMemorix            AMemorixConfig            `toml:"a_memorix"`
	Voice               VoiceConfig               `toml:"voice"`
	ResponsePostProcess ResponsePostProcessConfig `toml:"response_post_process"`
	ChineseTypo         ChineseTypoConfig         `toml:"chinese_typo"`
	ResponseSplitter    ResponseSplitterConfig    `toml:"response_splitter"`
	KeywordReaction     KeywordReactionConfig     `toml:"keyword_reaction"`
	Log                 LogConfig                 `toml:"log"`
	Telemetry           TelemetryConfig           `toml:"telemetry"`
	Debug               DebugConfig               `toml:"debug"`
	MaimMessage         MaimMessageConfig         `toml:"maim_message"`
	WebUI               WebUIConfig               `toml:"webui"`
	MCP                 MCPConfig                 `toml:"mcp"`
	Plugin              PluginConfig              `toml:"plugin"`
	PluginRuntime       PluginRuntimeConfig       `toml:"plugin_runtime"`
	Experimental        ExperimentalConfig        `toml:"experimental"`
	Capabilities        CapabilitiesConfig        `toml:"capabilities"`
	Tools               ToolsConfig               `toml:"tools"`
	Agent               AgentConfig               `toml:"agent"`
	Computer            ComputerConfig            `toml:"computer"`
	Approval            ApprovalConfig            `toml:"approval"`
	Security            SecurityConfig            `toml:"security"`
	Auxiliary           AuxiliaryConfig           `toml:"auxiliary"`
	DesktopPet          DesktopPetConfig          `toml:"desktop_pet"`
	HTTP                HTTPConfig                `toml:"http"`
	Files               FilesConfig               `toml:"files"`
	Database            DatabaseConfig            `toml:"database"`
}

// SecurityConfig 是权限与安全相关的运维配置。
type SecurityConfig struct {
	// ToolLevels 覆盖工具权限级别；键是 authz 判定键（含 MCP 完整名），
	// 值为 open/operator/admin。热重载时会整体替换上一轮配置的覆盖项。
	ToolLevels map[string]string `toml:"tool_levels" json:"tool_levels"`
}

// DefaultSecurityConfig 返回权限相关配置默认值。
func DefaultSecurityConfig() SecurityConfig {
	return SecurityConfig{ToolLevels: map[string]string{}}
}

// BotConfig 描述机器人身份信息。
type BotConfig struct {
	Platform   string   `toml:"platform"`
	QQAccount  string   `toml:"qq_account"`
	Platforms  []string `toml:"platforms"`
	Nickname   string   `toml:"nickname"`
	AliasNames []string `toml:"alias_names"`
}

// PersonalityProfile 是一整套可切换的人格配置。
type PersonalityProfile struct {
	Name                string   `toml:"name"`
	Personality         string   `toml:"personality"`
	BehaviorStyle       string   `toml:"behavior_style"`
	ReplyStyle          string   `toml:"reply_style"`
	GroupChatPrompt     string   `toml:"group_chat_prompt"`
	PrivateChatPrompts  string   `toml:"private_chat_prompts"`
	MultipleReplyStyle  []string `toml:"multiple_reply_style"`
	MultipleProbability float64  `toml:"multiple_probability"`
}

// PersonalityConfig 是人格与表达风格配置。
type PersonalityConfig struct {
	Profiles            []PersonalityProfile `toml:"profiles"`
	SelectedProfile     string               `toml:"selected_profile"`
	Personality         string               `toml:"personality"`
	BehaviorStyle       string               `toml:"behavior_style"`
	ReplyStyle          string               `toml:"reply_style"`
	MultipleReplyStyle  []string             `toml:"multiple_reply_style"`
	MultipleProbability float64              `toml:"multiple_probability"`
}

// TalkRulesItem 是按群/私聊覆盖发言频率的规则。
type TalkRulesItem struct {
	Platform string  `toml:"platform"`
	ItemID   string  `toml:"item_id"`
	RuleType string  `toml:"rule_type"`
	Time     string  `toml:"time"`
	Value    float64 `toml:"value"`
}

// PrivateReplyPauseRule 是按目标覆盖私聊暂停的规则。
type PrivateReplyPauseRule struct {
	Platform string `toml:"platform"`
	ItemID   string `toml:"item_id"`
	Paused   bool   `toml:"paused"`
}

// ChatReplyTimingConfig 控制回复时机与频率。
type ChatReplyTimingConfig struct {
	MessageDebounceMode               string                  `toml:"message_debounce_mode"`
	PrivateMessageDebounceMode        string                  `toml:"private_message_debounce_mode"`
	PlannerMessageSteering            bool                    `toml:"planner_message_steering"`
	TalkValue                         float64                 `toml:"talk_value"`
	PrivateReplyPaused                bool                    `toml:"private_reply_paused"`
	PrivateReplyPauseRules            []PrivateReplyPauseRule `toml:"private_reply_pause_rules"`
	MentionedBotReply                 bool                    `toml:"mentioned_bot_reply"`
	InevitableAtReply                 bool                    `toml:"inevitable_at_reply"`
	NoActionBackoffBaseSeconds        float64                 `toml:"no_action_backoff_base_seconds"`
	NoActionBackoffCapSeconds         float64                 `toml:"no_action_backoff_cap_seconds"`
	NoActionBackoffStartCount         int                     `toml:"no_action_backoff_start_count"`
	NoActionBackoffBypassPendingCount int                     `toml:"no_action_backoff_bypass_pending_count"`
	EnableTalkValueRules              bool                    `toml:"enable_talk_value_rules"`
	TalkValueRules                    []TalkRulesItem         `toml:"talk_value_rules"`
}

// ExtraPromptItem 是针对特定会话追加的提示词。
type ExtraPromptItem struct {
	Platform string `toml:"platform"`
	ItemID   string `toml:"item_id"`
	RuleType string `toml:"rule_type"`
	Prompt   string `toml:"prompt"`
}

// ChatReplyStyleConfig 控制回复风格与引用频率。
type ChatReplyStyleConfig struct {
	GroupQuoteFrequency   string            `toml:"group_quote_frequency"`
	PrivateQuoteFrequency string            `toml:"private_quote_frequency"`
	GroupChatPrompt       string            `toml:"group_chat_prompt"`
	PrivateChatPrompts    string            `toml:"private_chat_prompts"`
	ChatPrompts           []ExtraPromptItem `toml:"chat_prompts"`
}

// ChatConfig 是聊天主配置。
type ChatConfig struct {
	EnableReplyAt                    bool                  `toml:"enable_reply_at"`
	MaxContextSize                   int                   `toml:"max_context_size"`
	MaxPrivateContextSize            int                   `toml:"max_private_context_size"`
	ContextCompactionSummaryMaxChars int                   `toml:"context_compaction_summary_max_chars"`
	ReplyTiming                      ChatReplyTimingConfig `toml:"reply_timing"`
	ReplyStyle                       ChatReplyStyleConfig  `toml:"reply_style"`
}

// MessageReceiveConfig 是消息接收过滤配置。
type MessageReceiveConfig struct {
	BanWords     []string `toml:"ban_words"`
	BanMsgsRegex []string `toml:"ban_msgs_regex"`
}

// ImageCacheCleanupConfig 控制图片缓存清理。
type ImageCacheCleanupConfig struct {
	Enabled                   bool    `toml:"enabled"`
	CheckIntervalHours        float64 `toml:"check_interval_hours"`
	ImageFileRetentionDays    int     `toml:"image_file_retention_days"`
	NoFileResultRetentionDays int     `toml:"no_file_result_retention_days"`
}

// VisualConfig 是视觉能力配置。
type VisualConfig struct {
	ImageQuality               string                  `toml:"image_quality"`
	MaxImageNum                int                     `toml:"max_image_num"`
	WaitImageRecognizeMaxTime  float64                 `toml:"wait_image_recognize_max_time"`
	HandleOversizedImages      bool                    `toml:"handle_oversized_images"`
	MaxImageSizeMB             float64                 `toml:"max_image_size_mb"`
	OversizedImageHandleMethod string                  `toml:"oversized_image_handle_method"`
	ImageCacheCleanup          ImageCacheCleanupConfig `toml:"image_cache_cleanup"`
}

// EmojiCacheCleanupConfig 控制表情缓存清理。
type EmojiCacheCleanupConfig struct {
	Enabled                   bool    `toml:"enabled"`
	CheckIntervalHours        float64 `toml:"check_interval_hours"`
	EmojiFileRetentionDays    int     `toml:"emoji_file_retention_days"`
	NoFileRecordRetentionDays int     `toml:"no_file_record_retention_days"`
}

// EmojiConfig 是表情系统配置。
type EmojiConfig struct {
	UseNewSendLogic   bool                    `toml:"use_new_send_logic"`
	EmojiSendNum      int                     `toml:"emoji_send_num"`
	MaxRegNum         int                     `toml:"max_reg_num"`
	DoReplace         bool                    `toml:"do_replace"`
	CheckInterval     int                     `toml:"check_interval"`
	StealEmoji        bool                    `toml:"steal_emoji"`
	MaxEmojiSizeMB    float64                 `toml:"max_emoji_size_mb"`
	ContentFiltration bool                    `toml:"content_filtration"`
	CacheCleanup      EmojiCacheCleanupConfig `toml:"cache_cleanup"`
}

// LearningItem 描述一个学习开关目标。
type LearningItem struct {
	Platform string `toml:"platform"`
	ItemID   string `toml:"item_id"`
	Type     string `toml:"type"`
	Use      bool   `toml:"use"`
	Learn    bool   `toml:"learn"`
}

// LearningBlacklistUser 是学习黑名单用户。
type LearningBlacklistUser struct {
	Platform string `toml:"platform"`
	UserID   string `toml:"user_id"`
}

// TargetItem 描述一个聊天目标。
type TargetItem struct {
	Platform string `toml:"platform"`
	ItemID   string `toml:"item_id"`
	RuleType string `toml:"rule_type"`
}

// ChatStreamGroup 是一组聊天目标。
type ChatStreamGroup struct {
	Targets []TargetItem `toml:"targets"`
}

// ExpressionConfig 是表达方式学习配置。
type ExpressionConfig struct {
	ExpressionCheckedOnly             bool                    `toml:"expression_checked_only"`
	ExpressionSelfReflect             bool                    `toml:"expression_self_reflect"`
	UseVectorExpression               bool                    `toml:"use_vector_expression"`
	ExpressionVectorIndexPath         string                  `toml:"expression_vector_index_path"`
	ExpressionVectorCandidatePoolSize int                     `toml:"expression_vector_candidate_pool_size"`
	MaxExpressionLearner              int                     `toml:"max_expression_learner"`
	LearningList                      []LearningItem          `toml:"learning_list"`
	ExpressionGroups                  []ChatStreamGroup       `toml:"expression_groups"`
	LearningBlacklist                 []LearningBlacklistUser `toml:"learning_blacklist"`
}

// JargonConfig 是黑话学习配置。
type JargonConfig struct {
	LearningList      []LearningItem          `toml:"learning_list"`
	JargonGroups      []ChatStreamGroup       `toml:"jargon_groups"`
	LearningBlacklist []LearningBlacklistUser `toml:"learning_blacklist"`
}

// VoiceConfig 是语音能力配置。
type VoiceConfig struct {
	EnableASR bool `toml:"enable_asr"`
}

// ResponsePostProcessConfig 控制回复后处理。
type ResponsePostProcessConfig struct {
	EnableResponsePostProcess bool    `toml:"enable_response_post_process"`
	TypingSpeed               float64 `toml:"typing_speed"`
}

// ChineseTypoConfig 控制中文错别字注入。
type ChineseTypoConfig struct {
	Enable                     bool    `toml:"enable"`
	EnableCorrectionQuote      bool    `toml:"enable_correction_quote"`
	CorrectionQuoteProbability float64 `toml:"correction_quote_probability"`
	ErrorRate                  float64 `toml:"error_rate"`
	MinFreq                    int     `toml:"min_freq"`
	ToneErrorRate              float64 `toml:"tone_error_rate"`
	WordReplaceRate            float64 `toml:"word_replace_rate"`
}

// ResponseSplitterConfig 控制回复分条。
type ResponseSplitterConfig struct {
	Mode                    string `toml:"mode"`
	Enable                  bool   `toml:"enable"`
	MaxLength               int    `toml:"max_length"`
	MaxSentenceNum          int    `toml:"max_sentence_num"`
	MaxSplitNum             int    `toml:"max_split_num"`
	EnableKaomojiProtection bool   `toml:"enable_kaomoji_protection"`
	EnableOverflowReturnAll bool   `toml:"enable_overflow_return_all"`
}

// KeywordRuleConfig 是关键词/正则触发规则。
type KeywordRuleConfig struct {
	Keywords []string `toml:"keywords"`
	Regex    []string `toml:"regex"`
	Reaction string   `toml:"reaction"`
}

// KeywordReactionConfig 是关键词反应配置。
type KeywordReactionConfig struct {
	KeywordRules []KeywordRuleConfig `toml:"keyword_rules"`
	RegexRules   []KeywordRuleConfig `toml:"regex_rules"`
}

// LogConfig 是日志配置。
type LogConfig struct {
	DateStyle                        string            `toml:"date_style"`
	LogLevelStyle                    string            `toml:"log_level_style"`
	ColorText                        string            `toml:"color_text"`
	LogLevel                         string            `toml:"log_level"`
	ConsoleLogLevel                  string            `toml:"console_log_level"`
	FileLogLevel                     string            `toml:"file_log_level"`
	LogFileMaxBytes                  int64             `toml:"log_file_max_bytes"`
	MaxLogFiles                      int               `toml:"max_log_files"`
	LogCleanupDays                   int               `toml:"log_cleanup_days"`
	LLMRequestSnapshotLimit          int               `toml:"llm_request_snapshot_limit"`
	MaisakaPromptPreviewLimit        int               `toml:"maisaka_prompt_preview_limit"`
	MemoryDiagnosticsEnabled         bool              `toml:"memory_diagnostics_enabled"`
	MemoryDiagnosticsDeepEnabled     bool              `toml:"memory_diagnostics_deep_enabled"`
	MemoryDiagnosticsIntervalSeconds float64           `toml:"memory_diagnostics_interval_seconds"`
	EventLoopWatchdogEnabled         bool              `toml:"event_loop_watchdog_enabled"`
	EventLoopWatchdogWarnSeconds     float64           `toml:"event_loop_watchdog_warn_seconds"`
	SuppressLibraries                []string          `toml:"suppress_libraries"`
	LibraryLogLevels                 map[string]string `toml:"library_log_levels"`
}

// TelemetryConfig 是遥测配置。
type TelemetryConfig struct {
	Enable bool `toml:"enable"`
}

// DebugConfig 是调试开关。
type DebugConfig struct {
	ReplyerRetroPrompt          bool `toml:"replyer_retro_prompt"`
	EnableConsoleInput          bool `toml:"enable_console_input"`
	ShowMaisakaThinking         bool `toml:"show_maisaka_thinking"`
	SaveMaisakaReasoning        bool `toml:"save_maisaka_reasoning"`
	RecordToolStructuredContent bool `toml:"record_tool_structured_content"`
	EnableLLMCacheStats         bool `toml:"enable_llm_cache_stats"`
	ForcePluginCompatibility    bool `toml:"force_plugin_compatibility"`
}

// MaimMessageConfig 是 maim_message 兼容服务配置。
type MaimMessageConfig struct {
	Enabled                 bool     `toml:"enabled"`
	WSServerHost            string   `toml:"ws_server_host"`
	WSServerPort            int      `toml:"ws_server_port"`
	AuthToken               []string `toml:"auth_token"`
	EnableAPIServer         bool     `toml:"enable_api_server"`
	APIServerHost           string   `toml:"api_server_host"`
	APIServerPort           int      `toml:"api_server_port"`
	APIServerUseWSS         bool     `toml:"api_server_use_wss"`
	APIServerCertFile       string   `toml:"api_server_cert_file"`
	APIServerKeyFile        string   `toml:"api_server_key_file"`
	APIServerAllowedAPIKeys []string `toml:"api_server_allowed_api_keys"`
}

// WebUIConfig 是 WebUI 配置。
type WebUIConfig struct {
	Enabled                  bool   `toml:"enabled"`
	Mode                     string `toml:"mode"`
	WebUIStyle               int    `toml:"webui_style"`
	AntiCrawlerMode          string `toml:"anti_crawler_mode"`
	AllowedIPs               string `toml:"allowed_ips"`
	TrustedProxies           string `toml:"trusted_proxies"`
	TrustXFF                 bool   `toml:"trust_xff"`
	SecureCookie             bool   `toml:"secure_cookie"`
	EnforcePublicOutboundURL bool   `toml:"enforce_public_outbound_url"`
}

// MCPAuthorizationConfig 是 MCP 授权配置。
type MCPAuthorizationConfig struct {
	Mode        string `toml:"mode" json:"mode"`
	BearerToken string `toml:"bearer_token" json:"bearer_token"`
}

// MCPRootItemConfig 是 MCP root 条目。
type MCPRootItemConfig struct {
	Enabled bool   `toml:"enabled" json:"enabled"`
	URI     string `toml:"uri" json:"uri"`
	Name    string `toml:"name" json:"name"`
}

// MCPRootsConfig 是 MCP roots 配置。
type MCPRootsConfig struct {
	Enable bool                `toml:"enable" json:"enable"`
	Items  []MCPRootItemConfig `toml:"items" json:"items"`
}

// MCPSamplingConfig 是 MCP sampling 配置。
type MCPSamplingConfig struct {
	Enable      bool   `toml:"enable" json:"enable"`
	TaskName    string `toml:"task_name" json:"task_name"`
	ToolSupport bool   `toml:"tool_support" json:"tool_support"`
}

// MCPElicitationConfig 是 MCP elicitation 配置。
type MCPElicitationConfig struct {
	Enable    bool `toml:"enable" json:"enable"`
	AllowForm bool `toml:"allow_form" json:"allow_form"`
	AllowURL  bool `toml:"allow_url" json:"allow_url"`
}

// MCPClientConfig 是 MCP 客户端配置。
type MCPClientConfig struct {
	ClientName    string               `toml:"client_name" json:"client_name"`
	ClientVersion string               `toml:"client_version" json:"client_version"`
	Roots         MCPRootsConfig       `toml:"roots" json:"roots"`
	Sampling      MCPSamplingConfig    `toml:"sampling" json:"sampling"`
	Elicitation   MCPElicitationConfig `toml:"elicitation" json:"elicitation"`
}

// MCPToolFilterConfig 是单个 MCP 服务器的工具过滤配置。
//
// Include 是白名单、Exclude 是黑名单，两者都支持通配模式
// （如 "search_*"）。**都没配 = 全部放行**（默认行为不变）。
//
// 两者同时命中时：Include 优先 —— 只有命中白名单的工具才会被考虑，
// 白名单里的工具再被黑名单排除掉。
type MCPToolFilterConfig struct {
	Include []string `toml:"include" json:"include"`
	Exclude []string `toml:"exclude" json:"exclude"`
}

// MCPServerItemConfig 是单个 MCP 服务器配置。
//
// ⚠️ **json tag 是"请求侧只认 snake_case"的口径** ✓：
// 这些 tag 既决定 `/api/mcp` 响应里 config 段的键名，也决定**反序列化**时
// 能收哪些键 ⇒ 多词键（tool_filter / http_timeout_seconds …）**只认 snake_case** ✓
// （老的 PascalCase 写法不再被接受 ✗）。
// ⇒ 仓内唯一的反序列化调用方是 WebUI 前端的 `/api/mcp/test` 草稿 ✓（它用新写法 ✓）
// ⇒ 且该端点带 token 保护 ✓、无外部消费方 ✓ ⇒ 故**不做请求侧兼容壳子** ✓。
type MCPServerItemConfig struct {
	Name               string                 `toml:"name" json:"name"`
	Enabled            bool                   `toml:"enabled" json:"enabled"`
	Transport          string                 `toml:"transport" json:"transport"`
	Command            string                 `toml:"command" json:"command"`
	Args               []string               `toml:"args" json:"args"`
	Env                map[string]string      `toml:"env" json:"env"`
	URL                string                 `toml:"url" json:"url"`
	Headers            map[string]string      `toml:"headers" json:"headers"`
	HTTPTimeoutSeconds float64                `toml:"http_timeout_seconds" json:"http_timeout_seconds"`
	ReadTimeoutSeconds float64                `toml:"read_timeout_seconds" json:"read_timeout_seconds"`
	Authorization      MCPAuthorizationConfig `toml:"authorization" json:"authorization"`
	ToolFilter         MCPToolFilterConfig    `toml:"tool_filter" json:"tool_filter"`
}

// MCPConfig 是 MCP 总配置。
type MCPConfig struct {
	Enable  bool                  `toml:"enable" json:"enable"`
	Client  MCPClientConfig       `toml:"client" json:"client"`
	Servers []MCPServerItemConfig `toml:"servers" json:"servers"`
}

// CommandPermissionConfig 是命令权限配置。
type CommandPermissionConfig struct {
	AllowUsers []string `toml:"allow_users"`
	AllowChats []string `toml:"allow_chats"`
}

// PluginConfig 是插件配置。
type PluginConfig struct {
	Permission             []string                           `toml:"permission"`
	SilentPermissionDenied bool                               `toml:"silent_permission_denied"`
	CommandPermissions     map[string]CommandPermissionConfig `toml:"command_permissions"`
	DisabledCommands       []string                           `toml:"disabled_commands"`
}

// PluginRuntimeRenderConfig 是插件渲染配置。
type PluginRuntimeRenderConfig struct {
	Enabled                      bool     `toml:"enabled"`
	BrowserWSEndpoint            string   `toml:"browser_ws_endpoint"`
	ExecutablePath               string   `toml:"executable_path"`
	BrowserInstallRoot           string   `toml:"browser_install_root"`
	Headless                     bool     `toml:"headless"`
	LaunchArgs                   []string `toml:"launch_args"`
	ConcurrencyLimit             int      `toml:"concurrency_limit"`
	StartupTimeoutSec            float64  `toml:"startup_timeout_sec"`
	RenderTimeoutSec             float64  `toml:"render_timeout_sec"`
	AutoDownloadChromium         bool     `toml:"auto_download_chromium"`
	DownloadConnectionTimeoutSec float64  `toml:"download_connection_timeout_sec"`
	RestartAfterRenderCount      int      `toml:"restart_after_render_count"`
}

// PluginRuntimeConfig 是插件运行时配置。
type PluginRuntimeConfig struct {
	Enabled                bool                      `toml:"enabled"`
	HealthCheckIntervalSec float64                   `toml:"health_check_interval_sec"`
	MaxRestartAttempts     int                       `toml:"max_restart_attempts"`
	RunnerSpawnTimeoutSec  float64                   `toml:"runner_spawn_timeout_sec"`
	HookBlockingTimeoutSec float64                   `toml:"hook_blocking_timeout_sec"`
	IPCSocketPath          string                    `toml:"ipc_socket_path"`
	Render                 PluginRuntimeRenderConfig `toml:"render"`
}

// AttentionDriftConfig 是注意力漂移配置。
type AttentionDriftConfig struct {
	Enabled       bool   `toml:"enabled"`
	DriftLevel    string `toml:"drift_level"`
	AnchorPolicy  string `toml:"anchor_policy"`
	ReactionStyle string `toml:"reaction_style"`
}

// ExperimentalConfig 是实验性功能配置。
type ExperimentalConfig struct {
	PassiveReplyer        bool                 `toml:"passive_replyer"`
	GroupAttentionDrift   AttentionDriftConfig `toml:"group_attention_drift"`
	PrivateAttentionDrift AttentionDriftConfig `toml:"private_attention_drift"`
	FocusMode             bool                 `toml:"focus_mode"`
	FocusOnPrivate        bool                 `toml:"focus_on_private"`
	FocusChatWhitelist    []TargetItem         `toml:"focus_chat_whitelist"`
	FocusGroups           []ChatStreamGroup    `toml:"focus_groups"`
}

// CapabilitiesConfig 是能力开关。
type CapabilitiesConfig struct {
	Files                       bool `toml:"files"`
	ToolResultCondense          bool `toml:"tool_result_condense"`
	ToolResultCondenseThreshold int  `toml:"tool_result_condense_threshold"`
	PlannerSubagent             bool `toml:"planner_subagent"`
	AdvancedSubAgent            bool `toml:"advanced_sub_agent"`
	// SubAgentWorktreeIsolation 是可选的 Git worktree 隔离开关。
	//
	// 默认 false：subagent 仍使用共享电脑工作区。开启后每个 subagent
	// 使用独立 worktree；不自动合并，提交/未提交改动的回传语义见
	// internal/subagentworktree。
	SubAgentWorktreeIsolation bool `toml:"subagent_worktree_isolation"`
	// SubAgentStallTimeoutSeconds 是**子代理停滞检测阈值**（秒）。
	//
	// 0（默认）= 用内置 Hermes 口径（闲置 450s / 在途调用 1200s）✓ ——
	// 阈值常量只有一份（internal/wzai/subagent）✓，这里**不写死数值** ✓。
	//
	// >0 时**同时**作用于两档（闲置与在途调用）⇒ 便于本地调小阈值做演练 ✓。
	SubAgentStallTimeoutSeconds float64 `toml:"sub_agent_stall_timeout_seconds"`
}

// LoadResult 描述一次配置装载结果。
type LoadResult struct {
	Config        *Config
	Path          string
	Created       bool
	Upgraded      bool
	FromVersion   string
	MissingFields []string
}

// Manager 管理主配置与模型配置的装载与热重载。
//
// 并发说明：mu 只保护字段读写，回调一律在锁外执行（监听器允许再调用
// Config()/Save() 等方法，不会出现自锁）。
type Manager struct {
	mu         sync.RWMutex
	botPath    string
	modelPath  string
	cfg        *Config
	modelCfg   *ModelConfig
	listeners  []func(*Config)
	modelHooks []func(*ModelConfig)
	watching   bool
	watchGen   uint64
}

// NewManager 创建配置管理器，使用默认路径。
func NewManager() *Manager {
	return &Manager{
		botPath:   filepath.Join(paths.Config(BotConfigFile)),
		modelPath: filepath.Join(paths.Config(ModelConfigFile)),
	}
}

// NewManagerWithPaths 创建指定路径的配置管理器（测试用）。
func NewManagerWithPaths(botPath, modelPath string) *Manager {
	return &Manager{botPath: botPath, modelPath: modelPath}
}

// BotPath 返回主配置文件路径。
func (m *Manager) BotPath() string { return m.botPath }

// ModelPath 返回模型配置文件路径。
func (m *Manager) ModelPath() string { return m.modelPath }

// OnReload 注册热重载回调（主配置变更时按注册顺序调用）。
func (m *Manager) OnReload(fn func(*Config)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	m.listeners = append(m.listeners, fn)
	m.mu.Unlock()
}

// OnModelReload 注册模型配置变更回调
// （对应 Python config_manager.register_reload_callback 的 model 范围）。
func (m *Manager) OnModelReload(fn func(*ModelConfig)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	m.modelHooks = append(m.modelHooks, fn)
	m.mu.Unlock()
}

// Load 装载（必要时创建）主配置与模型配置。
func (m *Manager) Load() (*Config, error) {
	res, err := m.LoadDetailed()
	if err != nil {
		return nil, err
	}
	return res.Config, nil
}

// LoadDetailed 装载配置并返回详细信息。
//
// 以前「这次配置是不是新建出来的」这个信息在 Load 里被直接丢掉
// （`_ = created`），调用方无从得知首次启动与后续启动的区别；
// LoadResult 这个结构也一直没有被任何地方使用。
func (m *Manager) LoadDetailed() (*LoadResult, error) {
	cfg, created, err := loadBotConfig(m.botPath)
	if err != nil {
		return nil, err
	}

	modelCfg, err := loadModelConfig(m.modelPath)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.cfg = cfg
	m.modelCfg = modelCfg
	m.mu.Unlock()
	if created {
		logger.Get("config").Infof("主配置已创建: %s", m.botPath)
	}
	return &LoadResult{
		Config:  cfg,
		Path:    m.botPath,
		Created: created,
	}, nil
}

// Config 返回当前主配置。
func (m *Manager) Config() *Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// ModelConfig 返回当前模型配置。
func (m *Manager) ModelConfig() *ModelConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.modelCfg
}

// Save 把当前配置写回 TOML 并通知监听器。
func (m *Manager) Save(cfg *Config) error {
	if cfg == nil {
		return errors.New("配置为空")
	}
	data, err := toml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	if err := paths.EnsureDir(filepath.Dir(m.botPath)); err != nil {
		return err
	}
	if err := os.WriteFile(m.botPath, data, 0o644); err != nil {
		return fmt.Errorf("写入配置失败: %w", err)
	}
	m.mu.Lock()
	m.cfg = cfg
	listeners := append([]func(*Config){}, m.listeners...)
	m.mu.Unlock()

	for _, fn := range listeners {
		fn(cfg)
	}
	return nil
}

// SaveModelConfig 把模型配置写回 TOML 并通知模型监听器。
func (m *Manager) SaveModelConfig(cfg *ModelConfig) error {
	if cfg == nil {
		return errors.New("模型配置为空")
	}
	data, err := toml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("序列化模型配置失败: %w", err)
	}
	if err := paths.EnsureDir(filepath.Dir(m.modelPath)); err != nil {
		return err
	}
	if err := os.WriteFile(m.modelPath, data, 0o644); err != nil {
		return fmt.Errorf("写入模型配置失败: %w", err)
	}
	m.mu.Lock()
	m.modelCfg = cfg
	hooks := append([]func(*ModelConfig){}, m.modelHooks...)
	m.mu.Unlock()

	for _, fn := range hooks {
		fn(cfg)
	}
	return nil
}

// Reload 重新读取配置文件并通知监听器。
//
// 对应 Python：config_manager.reload_config（Go 版把广播逻辑收敛到这里，
// 供 Watch 与手工调用共用）。
func (m *Manager) Reload() (*Config, error) {
	cfg, err := m.Load()
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	listeners := append([]func(*Config){}, m.listeners...)
	m.mu.RUnlock()
	for _, fn := range listeners {
		fn(cfg)
	}
	return cfg, nil
}

// ReloadModelConfig 只重新读取模型配置并通知模型监听器。
//
// 用于 Watch 中“仅 model_config.toml 变更”的场景，避免无谓地重读主配置。
func (m *Manager) ReloadModelConfig() (*ModelConfig, error) {
	modelCfg, err := loadModelConfig(m.modelPath)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.modelCfg = modelCfg
	hooks := append([]func(*ModelConfig){}, m.modelHooks...)
	m.mu.Unlock()

	for _, fn := range hooks {
		fn(modelCfg)
	}
	return modelCfg, nil
}

// loadBotConfig 读取主配置；文件缺失时写入默认配置。
func loadBotConfig(path string) (*Config, bool, error) {
	created := false
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("检查配置文件失败: %w", err)
		}
		cfg := DefaultConfig()
		if err := writeTOML(path, cfg); err != nil {
			return nil, false, err
		}
		created = true
		return cfg, created, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("读取配置文件失败: %w", err)
	}
	cfg := DefaultConfig()
	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, false, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	normalize(cfg)
	if err := validate(cfg); err != nil {
		return nil, false, err
	}
	return cfg, created, nil
}

func writeTOML(path string, v any) error {
	if err := paths.EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	data, err := toml.Marshal(v)
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("写入配置失败: %w", err)
	}
	return nil
}

// validate 校验关键字段，尽量避免带病启动。
func validate(cfg *Config) error {
	if cfg.Bot.Nickname == "" {
		return errors.New("配置校验失败: bot.nickname 不能为空")
	}
	switch cfg.Chat.ReplyTiming.MessageDebounceMode {
	case "", "off", "fast", "natural", "steady":
	default:
		return fmt.Errorf("配置校验失败: chat.reply_timing.message_debounce_mode 取值非法: %s",
			cfg.Chat.ReplyTiming.MessageDebounceMode)
	}
	if cfg.Visual.MaxImageNum < 0 {
		return errors.New("配置校验失败: visual.max_image_num 不能为负数")
	}
	for tool, level := range cfg.Security.ToolLevels {
		switch strings.ToLower(strings.TrimSpace(level)) {
		case "open", "operator", "admin":
		default:
			return fmt.Errorf("配置校验失败: security.tool_levels[%q] 取值非法: %q（应为 open/operator/admin）",
				tool, level)
		}
	}
	if err := validateDatabaseConfig(cfg.Database); err != nil {
		return err
	}
	if err := cfg.Agent.Validate(); err != nil {
		return err
	}
	return nil
}

// normalize 归一化空值与派生字段。
func normalize(cfg *Config) {
	if cfg.Bot.Nickname == "" {
		cfg.Bot.Nickname = "麦麦"
	}
	if cfg.Chat.MaxContextSize == 0 {
		cfg.Chat.MaxContextSize = 30
	}
	if cfg.Chat.MaxPrivateContextSize == 0 {
		cfg.Chat.MaxPrivateContextSize = 20
	}
	if cfg.Log.LogLevel == "" {
		cfg.Log.LogLevel = "INFO"
	}
	if cfg.Personality.SelectedProfile == "" && len(cfg.Personality.Profiles) > 0 {
		cfg.Personality.SelectedProfile = cfg.Personality.Profiles[0].Name
	}
	if cfg.Security.ToolLevels == nil {
		cfg.Security.ToolLevels = map[string]string{}
	} else {
		for tool, level := range cfg.Security.ToolLevels {
			cfg.Security.ToolLevels[tool] = strings.ToLower(strings.TrimSpace(level))
		}
	}
	cfg.Tools.ToolSearch.Defer = normalizeDeferToolNames(cfg.Tools.ToolSearch.Defer)
	cfg.Tools.ToolSearch = normalizeToolSearchConfig(cfg.Tools.ToolSearch)
	cfg.Agent = normalizeAgentConfigLoaded(cfg.Agent)
	normalizeDatabaseConfig(&cfg.Database)
}

// normalizeDeferToolNames 保留“显式空名单”与“未配置”的差异：
// 空白项和 deferred 桥接名移除，其余名字只去首尾空白。
func normalizeDeferToolNames(names []string) []string {
	if names == nil {
		return nil
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		switch name {
		case "", "tool_search", "tool_call":
			continue
		}
		out = append(out, name)
	}
	return out
}

// normalizeToolSearchConfig 保留 Hermes 的容错口径：非法枚举回 auto，
// limit 做边界夹取，不让配置 typo 使 agent 失效。
func normalizeToolSearchConfig(cfg ToolSearchConfig) ToolSearchConfig {
	defaults := DefaultToolSearchConfig()
	cfg.Enabled = normalizeTriState(cfg.Enabled, defaults.Enabled)
	cfg.Listing = normalizeTriState(cfg.Listing, defaults.Listing)
	if cfg.SearchDefaultLimit <= 0 {
		cfg.SearchDefaultLimit = defaults.SearchDefaultLimit
	}
	if cfg.MaxSearchLimit <= 0 {
		cfg.MaxSearchLimit = defaults.MaxSearchLimit
	}
	if cfg.MaxSearchLimit > 50 {
		cfg.MaxSearchLimit = 50
	}
	if cfg.SearchDefaultLimit > cfg.MaxSearchLimit {
		cfg.SearchDefaultLimit = cfg.MaxSearchLimit
	}
	if cfg.SearchDefaultLimit < 1 {
		cfg.SearchDefaultLimit = 1
	}
	if cfg.ListingMaxTokens < 200 {
		cfg.ListingMaxTokens = defaults.ListingMaxTokens
	}
	if cfg.ListingMaxTokens > 60000 {
		cfg.ListingMaxTokens = 60000
	}
	if cfg.ThresholdPct <= 0 || cfg.ThresholdPct > 100 {
		cfg.ThresholdPct = 5
	}
	return cfg
}

func normalizeTriState(value, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "auto":
		return "auto"
	case "on", "true", "1", "yes":
		return "on"
	case "off", "false", "0", "no":
		return "off"
	default:
		return fallback
	}
}

// ActivePersonality 返回当前生效的人格配置。
func (c *Config) ActivePersonality() PersonalityProfile {
	if c.Personality.SelectedProfile != "" {
		for _, p := range c.Personality.Profiles {
			if p.Name == c.Personality.SelectedProfile {
				return p
			}
		}
	}
	return PersonalityProfile{
		Name:                "default",
		Personality:         c.Personality.Personality,
		BehaviorStyle:       c.Personality.BehaviorStyle,
		ReplyStyle:          c.Personality.ReplyStyle,
		GroupChatPrompt:     c.Chat.ReplyStyle.GroupChatPrompt,
		PrivateChatPrompts:  c.Chat.ReplyStyle.PrivateChatPrompts,
		MultipleReplyStyle:  c.Personality.MultipleReplyStyle,
		MultipleProbability: c.Personality.MultipleProbability,
	}
}

package config

// 本文件定义与 Python 版官方配置对齐的其余子配置默认值。
// 拆分文件是为了避免 config.go 过长，同时保持字段注释集中。

// ToolsConfig 是模型工具面配置。
type ToolsConfig struct {
	// ToolSearch 控制 deferred 检索工具的行为。
	ToolSearch ToolSearchConfig `toml:"tool_search"`
}

// DefaultToolsConfig 返回模型工具面默认配置。
func DefaultToolsConfig() ToolsConfig {
	return ToolsConfig{ToolSearch: DefaultToolSearchConfig()}
}

// DefaultToolSearchConfig 返回 deferred 检索默认值（对齐 Hermes）。
func DefaultToolSearchConfig() ToolSearchConfig {
	return ToolSearchConfig{
		Enabled:            "auto",
		SearchDefaultLimit: 5,
		MaxSearchLimit:     25,
		Listing:            "auto",
		ListingMaxTokens:   4000,
		ThresholdPct:       5.0,
	}
}

// ToolSearchConfig 对齐 Hermes tools.tool_search 的显式配置语义。
type ToolSearchConfig struct {
	// Enabled 是 deferred 检索功能开关：auto/on/off；bool 语义用字符串表达。
	Enabled string `toml:"enabled"`
	// SearchDefaultLimit 是模型未传 limit 的返回条数。
	SearchDefaultLimit int `toml:"search_default_limit"`
	// MaxSearchLimit 是模型传入 limit 的硬上限。
	MaxSearchLimit int `toml:"max_search_limit"`
	// Listing 控制嵌入提示词的目录清单：auto/on/off。
	Listing string `toml:"listing"`
	// ListingMaxTokens 是嵌入清单的 token 预算（约 4 字符/token）。
	ListingMaxTokens int `toml:"listing_max_tokens"`
	// ThresholdPct 是 context_length 中可用于目录嵌入的最大百分比。
	ThresholdPct float64 `toml:"threshold_pct"`
	// Defer 是显式 deferred 名单：
	//   - nil（未配置）= 内置默认（view_forward_message + MCP/插件默认可延迟）；
	//   - []         = 不把任何内置工具放入 deferred 目录；MCP/插件默认语义不变；
	//   - ["note_add"] = 把指定核心/内置工具从 prompt 移到 tool_search 目录。
	// tool_search/tool_call 是桥接工具，不会被列入；空白项会被归一化移除。
	Defer []string `toml:"defer"`
}

// AgentConfig 是外接 ACP Agent 连接配置（对齐 MaiBot v1.5.0 src/agent/config.py）。
//
// 新字段与 Python 版一一对应；Command/Args/WorkDir/Env/TaskName/
// MaxHistoryMessages/TimeoutSeconds 为 wzai 旧版简化 Agent 的兼容字段，
// 仅在未配置新字段时作为回退，后续主链路迁移完成后可移除。
type AgentConfig struct {
	Enabled     bool     `toml:"enabled"`
	AllowUsers  []string `toml:"allow_users"`
	AllowGroups []string `toml:"allow_groups"`
	// SessionScope 是 ACP 会话隔离粒度：per_chat（默认，按聊天流独立会话）或 shared（全局共享单会话）。
	SessionScope string `toml:"session_scope"`
	// MaxChatSessions 是 per_chat 模式下最多同时保活的外部 ACP 会话数（1..64，默认 8）。
	MaxChatSessions int `toml:"max_chat_sessions"`
	// MaxConcurrentTurns 是 per_chat 模式下允许不同聊天流同时执行的 ACP 回合上限（1..16，默认 1）。
	MaxConcurrentTurns int `toml:"max_concurrent_turns"`
	// PlannerEnabled 是实验性外接 Planner 总开关；开启后仅对 PlannerSessions 中的聊天流生效。
	PlannerEnabled  bool     `toml:"planner_enabled"`
	PlannerSessions []string `toml:"planner_sessions"`
	// Connection 是连接方式：dsh（默认）/ dsh_desktop / custom。
	Connection      string `toml:"connection"`
	DesktopManifest string `toml:"desktop_manifest"`
	// ACPCommand 是外部 Agent 可执行程序或绝对路径，不是整段 shell 命令；Windows 可填写 dsh.cmd。
	ACPCommand string   `toml:"acp_command"`
	ACPArgs    []string `toml:"acp_args"`
	// ACPCwd 是本机启动 ACP 程序（或 ssh）的工作目录，留空使用 data/agent/workspace。
	ACPCwd string `toml:"acp_cwd"`
	// ACPRemoteCwd 是远端已存在的绝对路径，原样传给外部会话，不在本机创建或展开。
	ACPRemoteCwd string `toml:"acp_remote_cwd"`
	// MCPPort 是 Agent 工具回连端口；0 自动分配本机回环端口。
	MCPPort  int               `toml:"mcp_port"`
	ACPEnv   map[string]string `toml:"acp_env"`
	ACPModel string            `toml:"acp_model"`
	// ACPTimeout 是握手、会话恢复和取消确认超时（秒，>0，默认 60）。
	ACPTimeout float64 `toml:"acp_timeout"`
	// ACPTurnTimeout 是单轮 session/prompt 最长执行时间（秒，>=0，默认 600；0 不限制）。
	ACPTurnTimeout float64 `toml:"acp_turn_timeout"`
	// ACPIdleTimeout 是单轮无真实进展超时（秒，>=0，默认 0 关闭）。
	ACPIdleTimeout float64 `toml:"acp_idle_timeout"`
	// ACPApprovalTimeout 是等待 WebUI 人工权限审批的最长累计时间（秒，>=0，默认 1800；0 不限制）。
	ACPApprovalTimeout float64 `toml:"acp_approval_timeout"`
	// ACPPermissionPolicy 是纯客户端三档工具审批策略：
	// approval_required / auto_accept_edits / full_access（默认），兼容旧别名。
	ACPPermissionPolicy string `toml:"acp_permission_policy"`

	// ---- 旧版兼容字段（omitempty 避免写进新模板）----
	Command            string            `toml:"command,omitempty"`
	Args               []string          `toml:"args,omitempty"`
	WorkDir            string            `toml:"work_dir,omitempty"`
	Env                map[string]string `toml:"env,omitempty"`
	TaskName           string            `toml:"task_name,omitempty"`
	MaxHistoryMessages int               `toml:"max_history_messages,omitempty"`
	TimeoutSeconds     float64           `toml:"timeout_seconds,omitempty"`
}

// DefaultAgentConfig 返回与 Python 版 src/agent/config.py 对齐的默认配置。
func DefaultAgentConfig() AgentConfig {
	return AgentConfig{
		Enabled:             false,
		AllowUsers:          []string{},
		AllowGroups:         []string{},
		SessionScope:        AgentSessionScopePerChat,
		MaxChatSessions:     8,
		MaxConcurrentTurns:  1,
		PlannerEnabled:      false,
		PlannerSessions:     []string{},
		Connection:          AgentConnectionDSH,
		DesktopManifest:     "",
		ACPCommand:          "dsh",
		ACPArgs:             []string{},
		ACPCwd:              "",
		ACPRemoteCwd:        "",
		MCPPort:             0,
		ACPEnv:              map[string]string{},
		ACPModel:            "",
		ACPTimeout:          60,
		ACPTurnTimeout:      600,
		ACPIdleTimeout:      0,
		ACPApprovalTimeout:  1800,
		ACPPermissionPolicy: string(PermissionPolicyFullAccess),
		// 旧版简化 Agent 兼容字段默认留空，避免写入新模板或干扰新字段。
		Command:            "",
		Args:               nil,
		Env:                nil,
		TaskName:           "",
		MaxHistoryMessages: 0,
		TimeoutSeconds:     0,
	}
}

// ComputerConfig 是电脑沙盒配置。
type ComputerConfig struct {
	Enabled        bool    `toml:"enabled"`
	WorkDir        string  `toml:"work_dir"`
	Shell          string  `toml:"shell"`
	TimeoutSeconds float64 `toml:"timeout_seconds"`
	SaveState      bool    `toml:"save_state"`
	// Allowlist 是可选的命令入口白名单；空列表保持原有仅禁止列表语义。
	// 非空时仅接受单条命令，并递归检查 cmd/powershell/sh 的嵌套命令。
	Allowlist []string `toml:"allowlist"`
	// ProtectedPaths 追加到受保护路径清单的条目。
	//
	// 内置清单见 internal/computer/protected.go（凭据目录、shell 启动脚本、
	// 任意仓库的 .git/config、Windows 的 hosts/SAM/SECURITY/SYSTEM ✓）。
	// 追加项的写法与内置一致：`~` / `~/...` / 相对家目录 / 绝对路径 / `**/` 前缀 ✓。
	ProtectedPaths []string `toml:"protected_paths"`
	// UnprotectedPaths 从受保护清单里移除的条目（条目文本与内置清单精确匹配，忽略大小写）。
	UnprotectedPaths []string `toml:"unprotected_paths"`
}

// DefaultComputerConfig 返回电脑沙盒默认配置。
func DefaultComputerConfig() ComputerConfig {
	return ComputerConfig{Enabled: false, WorkDir: "data/computer", Shell: "powershell", TimeoutSeconds: 60, SaveState: true}
}

// ApprovalConfig 是命令审批门配置（对应 Hermes tools/approval*.py 的配置项）。
type ApprovalConfig struct {
	// Mode 是默认审批模式：ask / yolo / allowlist / deny。
	Mode string `toml:"mode"`
	// BreakerThreshold 是连续拒绝熔断阈值（<=0 关闭）。
	BreakerThreshold int `toml:"breaker_threshold"`
	// BreakerCooldownSeconds 是熔断冷却时间（秒）。
	BreakerCooldownSeconds int `toml:"breaker_cooldown_seconds"`
	// AutoApproveSafe 为 true 时安全命令免审。
	AutoApproveSafe bool `toml:"auto_approve_safe"`
	// AskWaitSeconds 是 Ask 模式等待人工审批的时长；0 = 立即失败关闭。
	AskWaitSeconds int `toml:"ask_wait_seconds"`
	// Deny 是用户级的「永远不许」规则列表（对应 Hermes 的 approvals.deny）。
	//
	// glob 风格（`*` / `?`），大小写不敏感；
	// 命中即拒绝，且**不可**被 Yolo / mode=off / 已批准 / 永久允许列表绕过。
	// 例：deny = ["rm -rf *", "chmod 777 *"]。
	// 为空（默认）= 行为完全不变 ✓。
	Deny []string `toml:"deny"`
	// Smart 是守卫模型（guardian LLM）配置。
	Smart SmartApprovalConfig `toml:"smart"`
}

// SmartApprovalConfig 是守卫模型配置。
type SmartApprovalConfig struct {
	Enabled  bool   `toml:"enabled"`
	TaskName string `toml:"task_name"`
}

// DefaultApprovalConfig 返回审批门默认配置（默认保守：Ask + 3 次熔断）。
func DefaultApprovalConfig() ApprovalConfig {
	return ApprovalConfig{
		Mode:                   "ask",
		BreakerThreshold:       3,
		BreakerCooldownSeconds: 300,
		AutoApproveSafe:        true,
		AskWaitSeconds:         30,
		Smart:                  SmartApprovalConfig{Enabled: false, TaskName: "utils"},
	}
}

// DesktopPetConfig 是桌面宠物配置。
type DesktopPetConfig struct {
	Enabled     bool    `toml:"enabled"`
	Skin        string  `toml:"skin"`
	AlwaysOnTop bool    `toml:"always_on_top"`
	Width       int     `toml:"width"`
	Height      int     `toml:"height"`
	Opacity     float64 `toml:"opacity"`
}

// DefaultDesktopPetConfig 返回桌面宠物默认配置。
func DefaultDesktopPetConfig() DesktopPetConfig {
	return DesktopPetConfig{Enabled: false, Skin: "default", AlwaysOnTop: true, Width: 320, Height: 480, Opacity: 1}
}

// HTTPConfig 是公共 HTTP 服务配置。
type HTTPConfig struct {
	Host string `toml:"host"`
	Port int    `toml:"port"`
}

// DefaultHTTPConfig 返回 HTTP 服务默认配置。
func DefaultHTTPConfig() HTTPConfig {
	return HTTPConfig{Host: "0.0.0.0", Port: 8010}
}

// FilesConfig 是文件服务配置。
type FilesConfig struct {
	Enabled        bool   `toml:"enabled"`
	StorageDir     string `toml:"storage_dir"`
	MaxUploadMB    int    `toml:"max_upload_mb"`
	RetentionHours int    `toml:"retention_hours"`
}

// DefaultFilesConfig 返回文件服务默认配置。
func DefaultFilesConfig() FilesConfig {
	return FilesConfig{Enabled: true, StorageDir: "data/files", MaxUploadMB: 50, RetentionHours: 72}
}

// AMemorixConfig 是 A_Memorix 记忆系统配置。
type AMemorixConfig struct {
	Plugin                     AMemorixPluginConfig    `toml:"plugin"`
	Storage                    AMemorixStorageConfig   `toml:"storage"`
	Embedding                  AMemorixEmbeddingConfig `toml:"embedding"`
	Retrieval                  AMemorixRetrievalConfig `toml:"retrieval"`
	Threshold                  AMemorixThresholdConfig `toml:"threshold"`
	Filter                     AMemorixFilterConfig    `toml:"filter"`
	GlobalMemorySharingEnabled bool                    `toml:"global_memory_sharing_enabled"`
	Advanced                   AMemorixAdvancedConfig  `toml:"advanced"`
}

// AMemorixPluginConfig 是插件开关。
type AMemorixPluginConfig struct {
	Enabled bool `toml:"enabled"`
}

// AMemorixStorageConfig 是存储路径。
type AMemorixStorageConfig struct {
	DataDir string `toml:"data_dir"`
}

// AMemorixEmbeddingConfig 是嵌入配置。
type AMemorixEmbeddingConfig struct {
	ModelName        string `toml:"model_name"`
	Dimension        int    `toml:"dimension"`
	BatchSize        int    `toml:"batch_size"`
	MaxConcurrent    int    `toml:"max_concurrent"`
	EnableCache      bool   `toml:"enable_cache"`
	QuantizationType string `toml:"quantization_type"`
}

// AMemorixRetrievalConfig 是检索配置。
type AMemorixRetrievalConfig struct {
	TopKParagraphs int     `toml:"top_k_paragraphs"`
	TopKRelations  int     `toml:"top_k_relations"`
	TopKFinal      int     `toml:"top_k_final"`
	Alpha          float64 `toml:"alpha"`
	EnablePPR      bool    `toml:"enable_ppr"`
	PPRAlpha       float64 `toml:"ppr_alpha"`
	EnableParallel bool    `toml:"enable_parallel"`
}

// AMemorixThresholdConfig 是阈值配置。
type AMemorixThresholdConfig struct {
	MinThreshold float64 `toml:"min_threshold"`
	MaxThreshold float64 `toml:"max_threshold"`
	Percentile   int     `toml:"percentile"`
	MinResults   int     `toml:"min_results"`
}

// AMemorixFilterConfig 是过滤配置。
type AMemorixFilterConfig struct {
	Enabled bool     `toml:"enabled"`
	Mode    string   `toml:"mode"`
	Chats   []string `toml:"chats"`
}

// AMemorixAdvancedConfig 是高级配置。
type AMemorixAdvancedConfig struct {
	EnableAutoSave          bool `toml:"enable_auto_save"`
	AutoSaveIntervalMinutes int  `toml:"auto_save_interval_minutes"`
	Debug                   bool `toml:"debug"`
}

// DefaultAMemorixConfig 返回记忆系统默认配置。
func DefaultAMemorixConfig() AMemorixConfig {
	return AMemorixConfig{
		Plugin:  AMemorixPluginConfig{Enabled: true},
		Storage: AMemorixStorageConfig{DataDir: "data/a-memorix"},
		Embedding: AMemorixEmbeddingConfig{
			ModelName: "", Dimension: 1024, BatchSize: 16, MaxConcurrent: 4,
			EnableCache: true, QuantizationType: "int8",
		},
		Retrieval: AMemorixRetrievalConfig{
			TopKParagraphs: 10, TopKRelations: 10, TopKFinal: 8, Alpha: 0.5,
			EnablePPR: true, PPRAlpha: 0.85, EnableParallel: true,
		},
		Threshold:                  AMemorixThresholdConfig{MinThreshold: 0.2, MaxThreshold: 0.9, Percentile: 60, MinResults: 1},
		Filter:                     AMemorixFilterConfig{Enabled: false, Mode: "blacklist", Chats: []string{}},
		GlobalMemorySharingEnabled: true,
		Advanced:                   AMemorixAdvancedConfig{EnableAutoSave: true, AutoSaveIntervalMinutes: 10, Debug: false},
	}
}

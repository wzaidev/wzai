package db

import "time"

// User is a local deployment account. Root accounts carry IsRoot=true and act
// as global super administrators.
type User struct {
	ID           uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	Username     string     `gorm:"column:username;size:128;uniqueIndex;not null" json:"username"`
	PasswordHash string     `gorm:"column:password_hash;size:255" json:"-"`
	DisplayName  string     `gorm:"column:display_name;size:255" json:"display_name"`
	GroupName    string     `gorm:"column:group_name;size:64;default:viewer;index" json:"group"`
	IsRoot       bool       `gorm:"column:is_root;default:false;index" json:"is_root"`
	Disabled     bool       `gorm:"column:disabled;default:false" json:"disabled"`
	Status       string     `gorm:"column:status;size:32;default:active;index" json:"status"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	LastLoginAt  *time.Time `json:"last_login_at,omitempty"`
}

// TableName returns the table name.
func (User) TableName() string { return "users" }

// UserSession is a persisted bearer session. Only the SHA-256 hash of the
// token is stored; TokenPrefix is kept for administrative display.
type UserSession struct {
	ID          uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	TokenHash   string     `gorm:"column:token_hash;size:128;uniqueIndex;not null" json:"-"`
	TokenPrefix string     `gorm:"column:token_prefix;size:32" json:"token_prefix"`
	Username    string     `gorm:"column:username;size:128;index;not null" json:"username"`
	Kind        string     `gorm:"column:kind;size:32;default:web" json:"kind"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   time.Time  `gorm:"column:expires_at;index" json:"expires_at"`
	RevokedAt   *time.Time `gorm:"column:revoked_at" json:"revoked_at,omitempty"`
}

// TableName returns the table name.
func (UserSession) TableName() string { return "user_sessions" }

// UserGroup is a named dashboard permission set.
type UserGroup struct {
	Name      string    `gorm:"column:name;size:64;primaryKey" json:"name"`
	Perms     string    `gorm:"column:perms;type:text" json:"perms_json"`
	BuiltIn   bool      `gorm:"column:built_in;default:false" json:"built_in"`
	Rotation  bool      `gorm:"column:rotation;default:false" json:"rotation"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (UserGroup) TableName() string { return "user_groups" }

// RegistrationSetting is a singleton row controlling account registration.
type RegistrationSetting struct {
	ID                uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	Mode              string    `gorm:"column:mode;size:32;default:closed" json:"mode"`
	RequireApproval   bool      `gorm:"column:require_approval;default:false" json:"require_approval"`
	IMRequireApproval bool      `gorm:"column:im_require_approval;default:false" json:"im_require_approval"`
	DefaultGroup      string    `gorm:"column:default_group;size:64;default:viewer" json:"default_group"`
	IMDefaultGroup    string    `gorm:"column:im_default_group;size:64;default:viewer" json:"im_default_group"`
	UpdatedBy         uint      `gorm:"column:updated_by" json:"updated_by"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (RegistrationSetting) TableName() string { return "registration_settings" }

// InviteCode is a registration invite code issued by root.
type InviteCode struct {
	ID        uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	Code      string     `gorm:"column:code;size:64;uniqueIndex;not null" json:"code"`
	CreatedBy uint       `gorm:"column:created_by" json:"created_by"`
	MaxUses   int        `gorm:"column:max_uses;default:1" json:"max_uses"`
	UsedCount int        `gorm:"column:used_count;default:0" json:"used_count"`
	ExpiresAt *time.Time `gorm:"column:expires_at" json:"expires_at,omitempty"`
	RevokedAt *time.Time `gorm:"column:revoked_at" json:"revoked_at,omitempty"`
	Note      string     `gorm:"column:note;size:255" json:"note"`
	CreatedAt time.Time  `json:"created_at"`
}

// TableName returns the table name.
func (InviteCode) TableName() string { return "invite_codes" }

// Agent is one managed agent owned by a local account.
type Agent struct {
	ID          uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	Name        string    `gorm:"column:name;size:128;not null" json:"name"`
	Description string    `gorm:"column:description;type:text" json:"description"`
	OwnerUserID uint      `gorm:"column:owner_user_id;index;not null" json:"owner_user_id"`
	Config      string    `gorm:"column:config;type:text" json:"config_json"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (Agent) TableName() string { return "agents" }

// AgentMember grants a user a role (owner/admin/viewer) on an agent.
type AgentMember struct {
	ID        uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	AgentID   uint      `gorm:"column:agent_id;not null;uniqueIndex:idx_agent_member,priority:1" json:"agent_id"`
	UserID    uint      `gorm:"column:user_id;not null;uniqueIndex:idx_agent_member,priority:2;index" json:"user_id"`
	Role      string    `gorm:"column:role;size:16;not null" json:"role"`
	InvitedBy uint      `gorm:"column:invited_by" json:"invited_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (AgentMember) TableName() string { return "agent_members" }

// AgentBot binds one bot IM account (adapter + platform + bot account id) to
// an agent. A bot identity may only be bound to one agent.
type AgentBot struct {
	ID        uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	AgentID   uint      `gorm:"column:agent_id;not null;index" json:"agent_id"`
	Adapter   string    `gorm:"column:adapter;size:64;not null;uniqueIndex:idx_agent_bot_identity,priority:1" json:"adapter"`
	Platform  string    `gorm:"column:platform;size:64;not null;uniqueIndex:idx_agent_bot_identity,priority:2" json:"platform"`
	BotID     string    `gorm:"column:bot_id;size:128;not null;uniqueIndex:idx_agent_bot_identity,priority:3" json:"bot_id"`
	Config    string    `gorm:"column:config;type:text" json:"config_json"`
	Enabled   bool      `gorm:"column:enabled;default:true" json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (AgentBot) TableName() string { return "agent_bots" }

// IMIdentity maps one IM user account (platform, im_user_id) to a local wzai
// user. One user may own several identities (merged identity); the unique key
// is scoped per platform so identical ids on different platforms never clash.
type IMIdentity struct {
	ID        uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	UserID    uint      `gorm:"column:user_id;not null;index" json:"user_id"`
	Platform  string    `gorm:"column:platform;size:64;not null;uniqueIndex:udx_im_identity_platform_user,priority:1" json:"platform"`
	IMUserID  string    `gorm:"column:im_user_id;size:128;not null;uniqueIndex:udx_im_identity_platform_user,priority:2" json:"im_user_id"`
	Nickname  string    `gorm:"column:nickname;size:255" json:"nickname"`
	Avatar    string    `gorm:"column:avatar;size:512" json:"avatar"`
	Verified  bool      `gorm:"column:verified;default:false" json:"verified"`
	BoundAt   time.Time `gorm:"column:bound_at" json:"bound_at"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (IMIdentity) TableName() string { return "im_identities" }

// GroupSetting stores per-agent, per-group overrides including an optional
// group-scoped model configuration with an encrypted API key.
type GroupSetting struct {
	ID             uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	AgentID        uint      `gorm:"column:agent_id;not null;uniqueIndex:idx_group_setting,priority:1" json:"agent_id"`
	Platform       string    `gorm:"column:platform;size:64;not null;uniqueIndex:idx_group_setting,priority:2" json:"platform"`
	GroupID        string    `gorm:"column:group_id;size:128;not null;uniqueIndex:idx_group_setting,priority:3" json:"group_id"`
	Version        int       `gorm:"column:version;default:1" json:"version"`
	Settings       string    `gorm:"column:settings;type:text" json:"settings_json"`
	ModelProvider  string    `gorm:"column:model_provider;size:128" json:"model_provider"`
	ModelBaseURL   string    `gorm:"column:model_base_url;size:512" json:"model_base_url"`
	ModelName      string    `gorm:"column:model_name;size:255" json:"model_name"`
	ModelAPIKeyEnc string    `gorm:"column:model_api_key_enc;type:text" json:"-"`
	UpdatedBy      uint      `gorm:"column:updated_by" json:"updated_by"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (GroupSetting) TableName() string { return "group_settings" }

// GroupSettingRevision keeps every version of a group setting for audit and
// rollback.
type GroupSettingRevision struct {
	ID             uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	GroupSettingID uint      `gorm:"column:group_setting_id;index" json:"group_setting_id"`
	AgentID        uint      `gorm:"column:agent_id;index" json:"agent_id"`
	Platform       string    `gorm:"column:platform;size:64" json:"platform"`
	GroupID        string    `gorm:"column:group_id;size:128" json:"group_id"`
	Version        int       `gorm:"column:version" json:"version"`
	Settings       string    `gorm:"column:settings;type:text" json:"settings_json"`
	ModelProvider  string    `gorm:"column:model_provider;size:128" json:"model_provider"`
	ModelBaseURL   string    `gorm:"column:model_base_url;size:512" json:"model_base_url"`
	ModelName      string    `gorm:"column:model_name;size:255" json:"model_name"`
	ModelAPIKeyEnc string    `gorm:"column:model_api_key_enc;type:text" json:"-"`
	ChangedBy      uint      `gorm:"column:changed_by" json:"changed_by"`
	CreatedAt      time.Time `json:"created_at"`
}

// TableName returns the table name.
func (GroupSettingRevision) TableName() string { return "group_setting_revisions" }

// SandboxTarget is an SSH sandbox target configured for an agent. Credentials
// (private key / password) are stored AES-GCM encrypted.
type SandboxTarget struct {
	ID            uint   `gorm:"primaryKey;autoIncrement" json:"id"`
	AgentID       uint   `gorm:"column:agent_id;not null;uniqueIndex:idx_sandbox_agent_name,priority:1" json:"agent_id"`
	Name          string `gorm:"column:name;size:128;not null;uniqueIndex:idx_sandbox_agent_name,priority:2" json:"name"`
	Host          string `gorm:"column:host;size:255;not null" json:"host"`
	Port          int    `gorm:"column:port;default:22" json:"port"`
	User          string `gorm:"column:user;size:128" json:"user"`
	AuthType      string `gorm:"column:auth_type;size:32" json:"auth_type"`
	PrivateKeyEnc string `gorm:"column:private_key_enc;type:text" json:"-"`
	PasswordEnc   string `gorm:"column:password_enc;type:text" json:"-"`
	WorkingDir    string `gorm:"column:working_dir;size:512" json:"working_dir"`
	// HostKeyFingerprint / KnownHostsPath are the SSH host-key verification
	// settings (not secrets). Empty means the target fails closed at connect.
	HostKeyFingerprint string    `gorm:"column:host_key_fingerprint;size:255" json:"host_key_fingerprint"`
	KnownHostsPath     string    `gorm:"column:known_hosts_path;size:512" json:"known_hosts_path"`
	AllowNetwork       bool      `gorm:"column:allow_network;default:false" json:"allow_network"`
	AllowedTools       string    `gorm:"column:allowed_tools;type:text" json:"allowed_tools_json"`
	Enabled            bool      `gorm:"column:enabled;default:true" json:"enabled"`
	CreatedBy          uint      `gorm:"column:created_by" json:"created_by"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (SandboxTarget) TableName() string { return "sandbox_targets" }

// AuditLog records security-relevant operations with sanitized detail.
type AuditLog struct {
	ID         uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	ActorID    uint      `gorm:"column:actor_id;index" json:"actor_id"`
	ActorName  string    `gorm:"column:actor_name;size:128" json:"actor"`
	AgentID    uint      `gorm:"column:agent_id;index" json:"agent_id"`
	Action     string    `gorm:"column:action;size:128;index" json:"action"`
	TargetType string    `gorm:"column:target_type;size:64" json:"target_type"`
	TargetID   string    `gorm:"column:target_id;size:128" json:"target_id"`
	Detail     string    `gorm:"column:detail;type:text" json:"detail"`
	IP         string    `gorm:"column:ip;size:64" json:"ip,omitempty"`
	CreatedAt  time.Time `gorm:"column:created_at;index" json:"created_at"`
}

// TableName returns the table name.
func (AuditLog) TableName() string { return "audit_logs" }

// OneTimeToken is a short-lived single-use token (IM login, identity linking,
// group admin verification, secret reveal, bot registration, ...). Only the
// token hash is stored.
type OneTimeToken struct {
	ID            uint       `gorm:"primaryKey;autoIncrement" json:"id"`
	TokenHash     string     `gorm:"column:token_hash;size:128;uniqueIndex;not null" json:"-"`
	Purpose       string     `gorm:"column:purpose;size:64;index;not null" json:"purpose"`
	ScopeUserID   uint       `gorm:"column:scope_user_id;index" json:"scope_user_id"`
	ScopeAgentID  uint       `gorm:"column:scope_agent_id;index" json:"scope_agent_id"`
	ScopePlatform string     `gorm:"column:scope_platform;size:64" json:"scope_platform"`
	ScopeGroupID  string     `gorm:"column:scope_group_id;size:128" json:"scope_group_id"`
	Payload       string     `gorm:"column:payload;type:text" json:"payload_json"`
	CreatedBy     uint       `gorm:"column:created_by" json:"created_by"`
	ExpiresAt     time.Time  `gorm:"column:expires_at;index" json:"expires_at"`
	UsedAt        *time.Time `gorm:"column:used_at" json:"used_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// TableName returns the table name.
func (OneTimeToken) TableName() string { return "one_time_tokens" }

// Setting is a key/value store for global policies and quotas.
type Setting struct {
	Key       string    `gorm:"column:key;size:128;primaryKey" json:"key"`
	Value     string    `gorm:"column:value;type:text" json:"value"`
	UpdatedBy uint      `gorm:"column:updated_by" json:"updated_by"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName returns the table name.
func (Setting) TableName() string { return "settings" }

// Package authz 实现 wzai 的统一权限系统。
//
// 设计目标（对应"强化权限系统"）：
//
//  1. 能力分级：工具按风险分级（open / operator / admin），
//     高风险工具（跑命令、写文件、删笔记）默认不对普通聊天开放；
//  2. 身份分级：操作员（本地控制台/配置名单）> 普通用户 > 匿名触发器；
//     子代理继承发起会话的身份，且只获得被明确授权的工具；
//  3. 内部消息防伪造：internal 平台的触发器消息必须携带
//     InternalSignature，不匹配的入站信封直接丢弃；
//  4. 审计：每次权限判定记录一条审计日志（谁、何时、请求什么、结果）。
//
// 权限模型：
//
//	Role 顺序：RoleAdmin > RoleOperator > RoleUser > RoleSystem
//	ToolLevel 顺序：LevelAdmin > LevelOperator > LevelOpen
//	判定规则：角色 >= 工具所需级别 即放行。
package authz

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// Role 是主体身份角色。
type Role int

// 角色常量，数值越大权限越高。
const (
	RoleSystem   Role = iota // 内部触发器/定时任务（无人工来源）
	RoleUser                 // 普通聊天用户
	RoleOperator             // 操作员（本地控制台、配置名单用户）
	RoleAdmin                // 管理员（WebUI token 持有者、本地操作员）
)

// ParseRole 宽容解析角色名。
func ParseRole(s string) Role {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "admin", "administrator":
		return RoleAdmin
	case "operator", "op":
		return RoleOperator
	case "system", "trigger", "internal":
		return RoleSystem
	default:
		return RoleUser
	}
}

// String 返回角色名。
func (r Role) String() string {
	switch r {
	case RoleAdmin:
		return "admin"
	case RoleOperator:
		return "operator"
	case RoleSystem:
		return "system"
	default:
		return "user"
	}
}

// ToolLevel 是工具风险级别。
type ToolLevel int

// 级别常量，数值越大风险越高。
const (
	LevelOpen     ToolLevel = iota // 开放：查询类（query_memory/note_search/列表）
	LevelOperator                  // 操作员：有副作用的写操作（note_add/note_manage/reminder_set）
	LevelAdmin                     // 管理员：系统级（run_command/write_file 等）
)

// ParseToolLevel 解析级别名。
func ParseToolLevel(s string) ToolLevel {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "admin", "system":
		return LevelAdmin
	case "operator", "op", "write":
		return LevelOperator
	default:
		return LevelOpen
	}
}

// String 返回级别名。
func (l ToolLevel) String() string {
	switch l {
	case LevelAdmin:
		return "admin"
	case LevelOperator:
		return "operator"
	default:
		return "open"
	}
}

// Principal 是发起一次工具调用的主体身份。
type Principal struct {
	Role      Role
	Platform  string // 来源平台（console/qq/internal/webui）
	UserID    string
	SessionID string
	// AgentID 是当前会话所属的控制面 Agent（0 = 旧单 Agent / 未绑定模式）。
	// 按 Agent 隔离的操作员权限仅在 principal.AgentID 匹配时生效。
	AgentID uint
	// IsLocal 表示来自本机（控制台/本地进程），可信度最高。
	IsLocal bool
	// RelayedByPlugin 表示请求经插件转发（降权依据）。
	RelayedByPlugin bool
}

// Key 返回主体唯一标识（审计用）。
func (p Principal) Key() string {
	return fmt.Sprintf("%s:%s", p.Platform, p.UserID)
}

// IsAtLeast 判断角色是否达到指定级别。
func (p Principal) IsAtLeast(role Role) bool { return p.Role >= role }

// InternalSignature 是内部消息的防伪签名（HMAC）。
var internalSignature []byte

var sigOnce sync.Once

// InternalSignature 返回（懒生成的）进程级签名密钥。
func InternalSignature() []byte {
	sigOnce.Do(func() {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			// 熵源失败时退化为固定种子（仍优于无签名）。
			key = []byte("wzai-internal-fallback-key")
		}
		internalSignature = key
	})
	return internalSignature
}

// SignInternal 为内部消息计算签名（platform+userID+unix 分钟窗口）。
func SignInternal(platform, userID string, at time.Time) string {
	mac := hmac.New(sha256.New, InternalSignature())
	window := at.Unix() / 300 // 5 分钟窗口，防重放
	fmt.Fprintf(mac, "%s|%s|%d", platform, userID, window)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyInternal 校验内部消息签名（允许当前与前一个窗口）。
func VerifyInternal(platform, userID, signature string, at time.Time) bool {
	if signature == "" {
		return false
	}
	for _, window := range []int64{at.Unix() / 300, at.Unix()/300 - 1} {
		mac := hmac.New(sha256.New, InternalSignature())
		fmt.Fprintf(mac, "%s|%s|%d", platform, userID, window)
		if hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(signature)) {
			return true
		}
	}
	return false
}

// Policy 是权限判定器。
type Policy struct {
	mu sync.RWMutex
	// toolLevels 是工具名 → 级别的覆盖表（默认按工具名内置）。
	toolLevels map[string]ToolLevel
	// baselineToolLevels 是不可变内置级别，供配置覆盖撤销后恢复。
	baselineToolLevels map[string]ToolLevel
	// configuredToolLevels 记录当前配置覆盖了哪些键，便于热重载撤销。
	configuredToolLevels map[string]ToolLevel
	// dynamicToolLevels 记录运行时动态登记的键（如 MCP 显式开放），
	// 配置撤销时这类来源不应被误删。
	dynamicToolLevels map[string]ToolLevel
	// operatorIDs 是全局操作员名单（platform:user_id，旧单 Agent / 宿主配置名单）。
	operatorIDs map[string]struct{}
	// agentOperators 是按 Agent 隔离的操作员名单：agentID -> (platform:user_id)。
	// A Agent 的管理员不会因此成为 B Agent 的操作员。
	agentOperators map[uint]map[string]struct{}
	// auditEnabled 是否记录审计日志。
	auditEnabled bool
	// warnedTools 记录已经告警过的「未登记工具名」，用于只告警一次（避免刷屏）。
	warnedTools map[string]struct{}
	log         *logger.Logger
	auditLog    []AuditEntry
}

// AuditEntry 是一条权限审计记录。
type AuditEntry struct {
	Time    time.Time `json:"time"`
	Subject string    `json:"subject"` // 主体 Key
	Role    string    `json:"role"`
	Action  string    `json:"action"` // 请求的工具/命令
	Level   string    `json:"level"`  // 工具所需级别
	Allowed bool      `json:"allowed"`
	Reason  string    `json:"reason"`
}

// 内置工具级别表：与 wzai 内置工具一一对应。
var defaultToolLevels = map[string]ToolLevel{
	// 开放（查询类）
	"query_memory":    LevelOpen,
	"note_search":     LevelOpen,
	"reminder_list":   LevelOpen,
	"show_emoji_list": LevelOpen,
	"tool_search":     LevelOpen,
	// tool_call 自身只是 deferred 调度入口；目标工具的 authz 在派发路径再次判定。
	"tool_call":            LevelOpen,
	"read_tool_result":     LevelOpen,
	"view_forward_message": LevelOpen,
	"wait":                 LevelOpen,
	"stop":                 LevelOpen,
	"list_dir":             LevelOpen,
	// 技能：读开放，写需操作员（与 Hermes 的 skill_manage 分级一致）
	"skill_list":   LevelOpen,
	"skill_view":   LevelOpen,
	"skill_create": LevelOperator,
	"skill_update": LevelOperator,
	"skill_delete": LevelOperator,
	// 操作员（有副作用）
	"note_add":           LevelOperator,
	"note_manage":        LevelOperator,
	"reminder_set":       LevelOperator,
	"reminder_remove":    LevelOperator,
	"query_image_memory": LevelOperator,
	"reply":              LevelOpen,
	"send_emoji":         LevelOpen,
	// 管理员（系统级）
	"run_command":     LevelAdmin,
	"write_file":      LevelAdmin,
	"read_file":       LevelOperator,
	"subagent":        LevelOperator,
	"subagent_status": LevelOpen,
	"subagent_stop":   LevelOperator,
	// 外接 Agent（ACP）：传话能把消息递进**外部程序** ⇒ admin 级 ✓；
	// 三个只读工具（状态 / 聊天流列表 / 历史）开放给操作员 ✓。
	//
	// ⚠️ 这些工具以前**从来没有进过模型的工具清单** ✗✗ ⇒
	// 它们也**从来没在权限表里登记** ✗ ⇒ 一旦接进工具面，
	// 「未登记 ⇒ 按开放处理」会让它们对**所有人**开放 ✗✗ ⇒ 必须先登记 ✓。
	"agent_talk":   LevelAdmin,
	"agent_status": LevelOperator,
	"agent_chats":  LevelOperator,
	"agent_recent": LevelOperator,
}

// NewPolicy 创建权限判定器。
func NewPolicy() *Policy {
	levels := make(map[string]ToolLevel, len(defaultToolLevels))
	for k, v := range defaultToolLevels {
		levels[k] = v
	}
	baselineToolLevels := make(map[string]ToolLevel, len(levels))
	for k, v := range levels {
		baselineToolLevels[k] = v
	}
	return &Policy{
		toolLevels:         levels,
		baselineToolLevels: baselineToolLevels,
		operatorIDs:        map[string]struct{}{},
		agentOperators:     map[uint]map[string]struct{}{},
		warnedTools:        map[string]struct{}{},
		dynamicToolLevels:  map[string]ToolLevel{},
		auditEnabled:       true,
		log:                logger.Get("authz"),
	}
}

// Default 是全局权限策略。
var Default = NewPolicy()

// SetToolLevel 登记运行时动态级别（例如 MCP 工具的显式开放）。
//
// 来源优先级是 configured > dynamic > baseline：如果运维已在 TOML 覆盖
// 同名工具，晚到的 MCP 初始化/重连只更新动态来源，不能降低当前配置；
// 配置撤销后，再恢复到这里记录的最新动态值。
func (p *Policy) SetToolLevel(tool string, level ToolLevel) {
	name := strings.TrimSpace(tool)
	if name == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dynamicToolLevels[name] = level
	if _, configured := p.configuredToolLevels[name]; !configured {
		p.toolLevels[name] = level
	}
}

// ApplyToolLevels 整体替换“配置驱动的工具级别覆盖”。
//
// 撤销上一轮配置时按来源回退：
//   - 内置键恢复 baseline；
//   - 动态登记键（MCP 显式开放）保留；
//   - 仅配置存在的键删除。
//
// 这能保证热重载“删一行”真的删掉覆盖，而不会误删 MCP 动态登记。
func (p *Policy) ApplyToolLevels(levels map[string]ToolLevel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.configuredToolLevels == nil {
		p.configuredToolLevels = map[string]ToolLevel{}
	}
	if p.baselineToolLevels == nil {
		p.baselineToolLevels = map[string]ToolLevel{}
	}
	for tool := range p.configuredToolLevels {
		// 与 SetToolLevel 使用同一优先级：先恢复运行时动态值，
		// 没有动态登记时才回内置 baseline。
		if dynamic, ok := p.dynamicToolLevels[tool]; ok {
			p.toolLevels[tool] = dynamic
			continue
		}
		if baseline, ok := p.baselineToolLevels[tool]; ok {
			p.toolLevels[tool] = baseline
			continue
		}
		delete(p.toolLevels, tool)
	}
	p.configuredToolLevels = map[string]ToolLevel{}
	for tool, level := range levels {
		name := strings.TrimSpace(tool)
		if name == "" {
			continue
		}
		p.configuredToolLevels[name] = level
		p.toolLevels[name] = level
	}
}

// IsToolRegistered 判断工具是否**已登记**级别（不登记时返回 false）。
//
// ⚠️ 与 `ToolLevelOf` 的区别：**未登记的工具在那里默认开放** ✓
// （内置工具的既有口径 ✓ —— 改成默认拒绝会影响现有工具的可用性 ✓），
// 但**插件工具**是**第三方代码** ✓ ⇒ 漏登记就等于把它对所有人开放 ✗
// ⇒ 插件路径用本方法做**失败关闭** ✓。
func (p *Policy) IsToolRegistered(tool string) bool {
	name := strings.TrimSpace(tool)
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.toolLevels[name]
	return ok
}

// ToolLevelOf 查询工具级别（未注册默认开放）。
//
// **未登记的工具默认开放（LevelOpen）** —— 这是既有决策，本次不改变它
// （改成默认拒绝会影响现有工具的可用性）。
//
// 但「静默开放」是危险信号：将来新增高危工具时如果忘了登记，
// 它就会对所有人开放，而且**日志里没有任何迹象**。
// 因此这里对每个未登记的工具名**只告警一次**（去重，避免每次调用都刷屏），
// 告警文案直接点名要补登记的位置（defaultToolLevels）。
func (p *Policy) ToolLevelOf(tool string) ToolLevel {
	name := strings.TrimSpace(tool)
	p.mu.RLock()
	level, ok := p.toolLevels[name]
	_, warned := p.warnedTools[name]
	p.mu.RUnlock()
	if ok {
		return level
	}
	if !warned {
		p.mu.Lock()
		if p.warnedTools == nil {
			p.warnedTools = map[string]struct{}{}
		}
		p.warnedTools[name] = struct{}{}
		p.mu.Unlock()
		if p.log != nil {
			p.log.Warnf(
				"工具 %q 未登记级别，按开放处理；请把它加进 defaultToolLevels（高危工具漏登记会对所有人开放）",
				name)
		}
	}
	return LevelOpen
}

// AddOperator 添加操作员（platform:user_id）。
func (p *Policy) AddOperator(platform, userID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.operatorIDs[normalizeKey(platform, userID)] = struct{}{}
}

// RemoveOperator 移除操作员。
func (p *Policy) RemoveOperator(platform, userID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.operatorIDs, normalizeKey(platform, userID))
}

// IsOperator 判断主体是否在操作员名单。
func (p *Policy) IsOperator(platform, userID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.operatorIDs[normalizeKey(platform, userID)]
	return ok
}

// Operators 返回全局操作员名单副本。
func (p *Policy) Operators() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.operatorIDs))
	for k := range p.operatorIDs {
		out = append(out, k)
	}
	return out
}

// AddAgentOperator 添加仅对指定 Agent 生效的操作员（platform:user_id）。
func (p *Policy) AddAgentOperator(agentID uint, platform, userID string) {
	if p == nil || agentID == 0 {
		if p != nil {
			p.AddOperator(platform, userID)
		}
		return
	}
	key := normalizeKey(platform, userID)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.agentOperators == nil {
		p.agentOperators = map[uint]map[string]struct{}{}
	}
	if p.agentOperators[agentID] == nil {
		p.agentOperators[agentID] = map[string]struct{}{}
	}
	p.agentOperators[agentID][key] = struct{}{}
}

// RemoveAgentOperator 移除指定 Agent 的操作员。
func (p *Policy) RemoveAgentOperator(agentID uint, platform, userID string) {
	if p == nil || agentID == 0 {
		return
	}
	key := normalizeKey(platform, userID)
	p.mu.Lock()
	defer p.mu.Unlock()
	if set := p.agentOperators[agentID]; set != nil {
		delete(set, key)
		if len(set) == 0 {
			delete(p.agentOperators, agentID)
		}
	}
}

// IsAgentOperator 判断主体是否在该 Agent 的操作员名单。
func (p *Policy) IsAgentOperator(agentID uint, platform, userID string) bool {
	if p == nil || agentID == 0 {
		return false
	}
	key := normalizeKey(platform, userID)
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.agentOperators[agentID][key]
	return ok
}

// SetAuditEnabled 开关审计。
func (p *Policy) SetAuditEnabled(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.auditEnabled = on
}

// ResolveRole 依据主体特征与配置解析实际角色。
//
// 规则（从高到低）：
//  1. 本机来源（控制台）→ admin；
//  2. 在操作员名单 → operator；
//  3. 经插件转发的请求降一级（防冒充）；
//  4. 其余 → user。
func (p *Policy) ResolveRole(principal Principal) Role {
	if principal.IsLocal {
		return RoleAdmin
	}
	if p.IsOperator(principal.Platform, principal.UserID) {
		return RoleOperator
	}
	// 按 Agent 隔离的操作员：只有匹配的 Agent 会话才生效。
	if principal.AgentID != 0 && p.IsAgentOperator(principal.AgentID, principal.Platform, principal.UserID) {
		return RoleOperator
	}
	role := principal.Role
	if principal.RelayedByPlugin && role > RoleUser {
		role = RoleUser // 插件转发一律降为普通用户
	}
	return role
}

// Check 判定主体能否调用指定工具；拒绝时返回原因。
func (p *Policy) Check(principal Principal, tool string) error {
	tool = strings.TrimSpace(tool)
	level := p.ToolLevelOf(tool)
	role := p.ResolveRole(principal)

	var allowed bool
	var reason string
	switch {
	case level == LevelOpen:
		allowed, reason = true, "open tool"
	case level == LevelOperator:
		allowed = role >= RoleOperator
		if allowed {
			reason = "operator tool, sufficient role"
		} else {
			reason = fmt.Sprintf("tool %s requires operator role, principal is %s", tool, role)
		}
	case level == LevelAdmin:
		allowed = role >= RoleAdmin
		if allowed {
			reason = "admin tool, sufficient role"
		} else {
			reason = fmt.Sprintf("tool %s requires admin role, principal is %s", tool, role)
		}
	}

	p.recordAudit(principal, tool, level, role, allowed, reason)
	if !allowed {
		return fmt.Errorf("权限不足：%s", reason)
	}
	return nil
}

// recordAudit 记录审计（保留最近 500 条）。
//
// role 是**实际用于判定**的角色（ResolveRole 的结果），不是 principal 里
// 声明的那个原始角色 —— 否则插件转发的降权请求在审计里会显示成
// 「admin 调用被拒」，与真实的判定依据对不上，排障时会被带偏。
func (p *Policy) recordAudit(principal Principal, tool string, level ToolLevel, role Role, allowed bool, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.auditEnabled {
		return
	}
	p.auditLog = append(p.auditLog, AuditEntry{
		Time: time.Now(), Subject: principal.Key(), Role: role.String(),
		Action: tool, Level: level.String(), Allowed: allowed, Reason: reason,
	})
	if len(p.auditLog) > 500 {
		p.auditLog = p.auditLog[len(p.auditLog)-500:]
	}
	if !allowed {
		p.log.Warnf("权限拒绝: %s(%s) 调用 %s [%s] — %s",
			principal.Key(), role, tool, level, reason)
	} else {
		p.log.Debugf("权限放行: %s(%s) 调用 %s [%s]", principal.Key(), role, tool, level)
	}
}

// AuditSnapshot 返回审计日志副本（WebUI 用）。
func (p *Policy) AuditSnapshot() []AuditEntry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]AuditEntry, len(p.auditLog))
	copy(out, p.auditLog)
	return out
}

func normalizeKey(platform, userID string) string {
	return strings.ToLower(strings.TrimSpace(platform)) + ":" + strings.TrimSpace(userID)
}

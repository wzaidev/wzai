// Package agent 是 aperson（wzai 的 Go 移植）的嵌入式公共 API。
//
// 用途：把 aperson 作为 agent 内核嵌入其他宿主框架（例如 wzai），
// 由宿主负责协议端（OneBot/QQ 等）与进程生命周期，aperson 负责：
// 聊天流水线、心流、长期记忆、笔记、技能、审批门、子代理、触发器。
//
// 最小用法：
//
//	rt, err := agent.Start(ctx, agent.Options{InstanceDir: "./wzai", Sender: mySender})
//	...
//	rt.Inject(ctx, agent.InboundMessage{Adapter: "onebotv11", BotID: "123", ...})
//	...
//	rt.Stop(ctx)
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/app"
	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/notes"
	"github.com/maibot/maibot/internal/paths"
	"github.com/maibot/maibot/internal/platformio"
	"github.com/maibot/maibot/internal/skills"
)

// Target 是一条出站消息的投递目标。
type Target struct {
	// Adapter 是平台名（与入站消息的 Adapter 一致，例如 onebotv11）。
	Adapter string
	// BotID 是机器人账号 ID（为空表示该适配器下任意在线 bot）。
	BotID string
	// GroupID 非空表示群聊，否则按 UserID 私聊。
	GroupID string
	UserID  string
}

// OutboundMessage 是一条待发送的消息。
type OutboundMessage struct {
	Text      string
	ImageData []byte
	Mime      string
	// ReplyTo 是平台侧被回复的消息 ID（为空表示不引用）。
	ReplyTo string
}

// Sender 由宿主实现：把 agent 的回复投递到真实平台。
type Sender interface {
	Send(ctx context.Context, target Target, msg OutboundMessage) (platformMessageID string, err error)
}

// Image 是入站消息中的一张图片。
type Image struct {
	Data []byte
	Mime string
	Name string
}

// InboundMessage 是宿主交给 agent 的一条规范化入站消息。
type InboundMessage struct {
	// Adapter 是平台名（必填，例如 onebotv11）。
	Adapter string
	// BotID 是收到消息的机器人账号。
	BotID string

	UserID   string
	UserName string
	CardName string

	GroupID   string
	GroupName string

	MessageID string
	Text      string
	// At 是被 @ 的用户 ID 列表（群聊）。
	At []string
	// ReplyTo 是被引用消息的平台 ID。
	ReplyTo string
	// Mentioned 表示消息是否 @ 了机器人。
	Mentioned bool
	Images    []Image
	Timestamp time.Time
	// AgentID is the control-plane agent this message is routed to (0 means
	// the legacy single-agent / no control-plane mode). Sessions are namespaced
	// by agent id when non-zero so different agents never share state.
	AgentID uint
	// CanonicalUserID is the canonical wzai account key for merged IM identities
	// (empty when unbound). Private sessions of the same canonical user share one
	// conversation identity within each agent (per-agent isolation).
	CanonicalUserID string
	// ModelOverride optionally overrides the model/provider/key for this message
	// only (group-scoped model in the control plane).
	ModelOverride *ModelOverride
	// GroupPersonality / GroupReplyStyle / GroupMemoryEnabled are group-scoped
	// overrides read from the control plane for this message.
	GroupPersonality   string
	GroupReplyStyle    string
	GroupMemoryEnabled *bool
}

// ModelOverride is a per-request model/provider override injected by the host.
type ModelOverride struct {
	Provider string
	BaseURL  string
	Model    string
	APIKey   string
}

// Options 控制嵌入式内核。
type Options struct {
	// InstanceDir 是 aperson 实例目录（config/、data/、logs/ 的根）。
	//
	// 优先级：环境变量 **优先于**本字段 ——
	// 已经设置过时本字段会被忽略（并打一条告警）。
	// 环境变量本身也有优先顺序：新名 WZAI_INSTANCE_DIR > 旧名 MAIBOT_INSTANCE_DIR
	// （旧名是弃用别名，命中时会打一次弃用告警，见 env_compat.go）。
	// 为空且环境变量也为空时，使用进程工作目录。
	//
	// 注意：必须在进程内第一次访问 paths 之前设置，否则不生效
	//（paths 的根目录只解析一次）。
	InstanceDir string
	// ResourceDir 是只读资源目录（prompts/locales 等）。
	// 优先级同上：环境变量 WZAI_RESOURCE_DIR（旧名 MAIBOT_RESOURCE_DIR 仍作弃用别名）优先。
	ResourceDir string
	// DisableWebUI 为真时不启动 aperson 自带 WebUI（默认启动，端口 8010）。
	DisableWebUI bool
	// AgentID is the default control-plane agent bound to this runtime (0 means
	// the legacy single-agent / no control-plane mode). Messages carry their
	// own InboundMessage.AgentID; sessions are isolated per agent.
	AgentID uint
	// Sender 是必需的出站投递实现。
	Sender Sender
}

// Runtime 是一个运行中的嵌入式 agent 内核。
type Runtime struct {
	sys       *app.System
	sender    Sender
	startedAt time.Time

	mu      sync.Mutex
	drivers map[string]*bridgeDriver // key: adapter + "\x00" + botID
	stopped bool
}

// 生命周期相关的哨兵错误。
//
// 宿主（例如 wzai 的 human 插件）需要区分两种失败：
// 「内核压根没起来」与「内核已经关停」——处置方式不同，
// 但两者都必须**报错**，不能返回一个看起来像正常结果的空值。
var (
	// ErrRuntimeNotStarted 表示内核尚未启动（Runtime 为空或 sys 为空）。
	ErrRuntimeNotStarted = errors.New("agent: 内核未启动")
	// ErrRuntimeStopped 表示内核已关停，不应再接受调用。
	ErrRuntimeStopped = errors.New("agent: 内核已停止")
)

// checkAlive 校验内核当前是否可用：必须已启动且尚未关停。
//
// 关停之后 r.sys 指针依然有效，但数据库已关闭、审批门已失效，
// 此时继续调用只会得到「database is closed」这类难以定位的底层错误，
// 严重时还会读到半关闭的资源。因此所有公开方法都要先过这一关。
func (r *Runtime) checkAlive() error {
	if r == nil || r.sys == nil {
		return ErrRuntimeNotStarted
	}
	r.mu.Lock()
	stopped := r.stopped
	r.mu.Unlock()
	if stopped {
		return ErrRuntimeStopped
	}
	return nil
}

// alive 是 checkAlive 的布尔版本，供没有 error 返回值的方法使用。
func (r *Runtime) alive() bool {
	return r.checkAlive() == nil
}

// nonNilCtx 把 nil context 归一化为 Background。
//
// 公开 API 的调用方可能传入 nil context（老代码迁移、错误处理分支等），
// 而内核内部普遍会把它交给 context.WithCancel / context.WithTimeout ——
// 传 nil 会直接 panic（"cannot create context from nil parent"）。
// 门面层统一兜底，宿主就不会因为一个 nil ctx 把整个进程带崩。
func nonNilCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Start 初始化并启动嵌入式 agent 内核。
func Start(ctx context.Context, opts Options) (*Runtime, error) {
	if opts.Sender == nil {
		return nil, fmt.Errorf("agent: Sender 不能为空")
	}
	// nil ctx 会让内核的 context.WithCancel 直接 panic（cannot create context
	// from nil parent），宿主一个笔误就能把整个进程带走 —— 门面层兜底。
	ctx = nonNilCtx(ctx)
	if err := prepareInstanceDir(opts.InstanceDir); err != nil {
		return nil, err
	}
	if err := prepareResourceDir(opts.ResourceDir); err != nil {
		return nil, err
	}

	sys := app.New()
	embed := app.EmbedOptions{
		DisableConsole:      true,
		DisableWebUI:        opts.DisableWebUI,
		DisableLegacyServer: true,
		AgentID:             opts.AgentID,
	}
	if err := sys.StartEmbedded(ctx, embed); err != nil {
		return nil, fmt.Errorf("agent: 初始化失败: %w", err)
	}

	return &Runtime{
		sys:       sys,
		sender:    opts.Sender,
		startedAt: time.Now(),
		drivers:   map[string]*bridgeDriver{},
	}, nil
}

// Stop 优雅关停内核（数据库、记忆、触发器、WebUI 等）。
func (r *Runtime) Stop(ctx context.Context) error {
	if r == nil || r.sys == nil {
		return nil
	}
	// nil ctx 会让内核的 context.WithTimeout 直接 panic —— 兜底成 Background。
	ctx = nonNilCtx(ctx)
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return nil
	}
	r.stopped = true
	r.mu.Unlock()
	return r.sys.Shutdown(ctx)
}

// Inject 把一条入站消息送入聊天流水线与心流。
//
// 首次见到某个 (adapter, botID) 时会自动注册对应的平台驱动，
// 使 agent 的回复能路由回宿主。
func (r *Runtime) Inject(ctx context.Context, msg InboundMessage) error {
	if err := r.checkAlive(); err != nil {
		return err
	}
	// nil ctx 会一路传到内核的 goroutine 里，直接 panic —— 兜底成 Background。
	ctx = nonNilCtx(ctx)
	adapter := strings.ToLower(strings.TrimSpace(msg.Adapter))
	if adapter == "" {
		return fmt.Errorf("agent: Adapter 不能为空")
	}
	if strings.TrimSpace(msg.UserID) == "" && strings.TrimSpace(msg.GroupID) == "" {
		return fmt.Errorf("agent: UserID 或 GroupID 必须提供一个")
	}

	driver, err := r.ensureDriver(ctx, adapter, msg.BotID)
	if err != nil {
		return err
	}
	session, err := toSessionMessage(msg, adapter)
	if err != nil {
		return err
	}
	driver.rememberTarget(session.SessionID, Target{
		Adapter: adapter,
		BotID:   msg.BotID,
		GroupID: msg.GroupID,
		UserID:  msg.UserID,
	})
	return r.sys.InjectMessage(ctx, session)
}

// AddOperator 把宿主平台的用户登记为 aperson 操作员。
//
// 操作员可以使用 subagent / 电脑工具等 LevelOperator 能力；
// 普通成员仍受工具级别限制。宿主应在启动时或识别到主人消息时调用。
func (r *Runtime) AddOperator(platform, userID string) {
	if !r.alive() {
		return
	}
	r.sys.AddOperator(strings.ToLower(strings.TrimSpace(platform)), strings.TrimSpace(userID))
}

// AddAgentOperator grants operator permission scoped to one control-plane
// agent. An administrator of agent A does not become an operator on agent B.
func (r *Runtime) AddAgentOperator(agentID uint, platform, userID string) {
	if agentID == 0 {
		// Legacy callers without an agent scope keep the global behavior.
		r.AddOperator(platform, userID)
		return
	}
	if !r.alive() {
		return
	}
	r.sys.AddAgentOperator(agentID, strings.ToLower(strings.TrimSpace(platform)), strings.TrimSpace(userID))
}

// Notes 返回笔记服务（内部类型，仅供本模块测试/内部使用）。
func (r *Runtime) notesService() *notes.Service {
	if r == nil || r.sys == nil {
		return nil
	}
	return r.sys.Notes()
}

// Skills 返回技能服务（内部类型，仅供本模块内部使用）。
func (r *Runtime) skillsService() *skills.Service {
	if r == nil || r.sys == nil {
		return nil
	}
	return r.sys.Skills()
}

// Triggers 返回触发器服务（内部类型，仅供本模块内部使用）。
func (r *Runtime) triggersService() *app.TriggerService {
	if r == nil || r.sys == nil {
		return nil
	}
	return r.sys.Triggers()
}

// Approval 返回命令审批门（内部类型，仅供本模块内部使用）。
func (r *Runtime) approvalGate() *authz.Gate {
	if r == nil || r.sys == nil {
		return nil
	}
	return r.sys.Approval()
}

// MemoryHit 是一条长期记忆命中（面向上层的公开 DTO）。
type MemoryHit struct {
	Content   string  `json:"content"`
	Score     float64 `json:"score"`
	SessionID string  `json:"session_id,omitempty"`
	// Scope 是这条记忆的可见域（public/session/private）。
	//
	// 守嘴机制：召回时 agent 心里**知道**（不失忆），但能不能**说出口**
	// 取决于当前发言场合 —— 群里引用别人的私聊记忆是典型事故。
	// 调用方（尤其是把命中内容原样打印出来的命令）必须看这个字段。
	Scope string `json:"scope,omitempty"`
	// Quotable 表示这条内容在当前场合能否直接说出来。
	//
	// false = agent 知道，但必须用不泄露的方式回应（不能复述原文）。
	Quotable bool `json:"quotable"`
}

// MemorySearch 检索长期对话记忆（未启用记忆内核时返回空）。
func (r *Runtime) MemorySearch(ctx context.Context, query string, limit int) ([]MemoryHit, error) {
	if err := r.checkAlive(); err != nil {
		// 与门面里的其它方法保持一致：内核没起来/已关停就**报错**，
		// 而不是静默返回空结果（调用方会把「没搜到」和「内核没跑」搞混）。
		return nil, err
	}
	ctx = nonNilCtx(ctx)
	hits, err := r.sys.MemorySearch(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("agent: 检索记忆失败: %w", err)
	}
	out := make([]MemoryHit, 0, len(hits))
	for _, h := range hits {
		// Scope / Quotable 必须透传给调用方 ——
		// 少了它们，调用方无法区分「可以直接说」和「心里知道但不能说」，
		// 于是只能把命中内容原样打印出去（群聊里就是泄密）。
		out = append(out, MemoryHit{
			Content:   h.Content,
			Score:     h.Score,
			SessionID: h.SessionID,
			Scope:     h.Scope,
			Quotable:  h.Quotable,
		})
	}
	return out, nil
}

// RunTask 派一个任务给子代理执行并返回结论（同步，最长 10 分钟）。
func (r *Runtime) RunTask(ctx context.Context, task string) (string, error) {
	if err := r.checkAlive(); err != nil {
		return "", err
	}
	ctx = nonNilCtx(ctx)
	result, err := r.sys.RunTask(ctx, task, nil)
	if err != nil {
		return "", fmt.Errorf("agent: 派发任务失败: %w", err)
	}
	return result, nil
}

// RunTaskWithTools 与 RunTask 相同，但指定可用工具。
func (r *Runtime) RunTaskWithTools(ctx context.Context, task string, tools []string) (string, error) {
	if err := r.checkAlive(); err != nil {
		return "", err
	}
	ctx = nonNilCtx(ctx)
	result, err := r.sys.RunTask(ctx, task, tools)
	if err != nil {
		return "", fmt.Errorf("agent: 派发任务失败: %w", err)
	}
	return result, nil
}

// Review 对当前会话发起一次复盘（独立审查子代理复核最近的工作）。
//
// 对应 Hermes 的 /review。返回给调用方的是派发提示；审查结论稍后
// 通过延迟队列回到会话（作为新的一轮上下文）。
//
// sessionID 用 pkg/agent.SessionID(InboundMessage) 解析。
func (r *Runtime) Review(ctx context.Context, sessionID, focus string) (string, error) {
	if err := r.checkAlive(); err != nil {
		return "", err
	}
	ctx = nonNilCtx(ctx)
	result, err := r.sys.Review(ctx, sessionID, focus)
	if err != nil {
		return "", fmt.Errorf("agent: 发起复盘失败: %w", err)
	}
	return result, nil
}

// ReloadModelConfig 重新读取 model_config.toml 并热重载 LLM 管理器。
func (r *Runtime) ReloadModelConfig() error {
	if err := r.checkAlive(); err != nil {
		return err
	}
	return r.sys.ReloadModelConfig()
}

// Status 返回内核运行状态。
func (r *Runtime) Status() Status {
	if r == nil {
		return Status{}
	}
	r.mu.Lock()
	stopped := r.stopped
	drivers := len(r.drivers)
	startedAt := r.startedAt
	r.mu.Unlock()
	// 未启动（sys == nil）的 Runtime 必须报「没在跑」：
	// 否则宿主会把一个从未 Start 过的零值 Runtime 当成正常运行中的内核，
	// Uptime 也会变成 time.Since(零值时间) 的天文数字。
	if r.sys == nil {
		return Status{Running: false, Drivers: drivers, Instance: paths.InstanceRoot()}
	}
	var uptime time.Duration
	if !startedAt.IsZero() {
		uptime = time.Since(startedAt)
	}
	return Status{
		Running:  !stopped,
		Uptime:   uptime,
		Drivers:  drivers,
		Instance: paths.InstanceRoot(),
	}
}

// Status 是内核状态快照。
type Status struct {
	Running  bool
	Uptime   time.Duration
	Drivers  int
	Instance string
}

// ensureDriver 取得（必要时创建并注册）某个 adapter+bot 的桥接驱动。
func (r *Runtime) ensureDriver(ctx context.Context, adapter, botID string) (*bridgeDriver, error) {
	key := adapter + "\x00" + botID
	r.mu.Lock()
	if d, ok := r.drivers[key]; ok {
		r.mu.Unlock()
		return d, nil
	}
	// 零值 Runtime（drivers 为 nil）写入 map 会 panic：
	// "assignment to entry in nil map"。这里按需初始化。
	if r.drivers == nil {
		r.drivers = map[string]*bridgeDriver{}
	}
	d := newBridgeDriver(adapter, botID, r.sender)
	r.drivers[key] = d
	r.mu.Unlock()

	if err := r.sys.RegisterDriver(ctx, d); err != nil {
		r.mu.Lock()
		delete(r.drivers, key)
		r.mu.Unlock()
		return nil, fmt.Errorf("agent: 注册驱动失败: %w", err)
	}
	return d, nil
}

// prepareInstanceDir 在 paths 首次初始化前设置实例目录。
func prepareInstanceDir(dir string) error {
	return prepareDirEnv(EnvInstanceDir, legacyEnvInstanceDir, paths.InstanceDirectoryEnv, dir)
}

// prepareResourceDir 在 paths 首次初始化前设置资源目录。
func prepareResourceDir(dir string) error {
	return prepareDirEnv(EnvResourceDir, legacyEnvResourceDir, paths.ResourceDirectoryEnv, dir)
}

// prepareDirEnv 解析并设置目录类环境变量。
//
// 目录来源按三级优先解析（见 env_compat.go）：
//
//	WZAI_*（新名） > MAIBOT_*（旧名，弃用别名） > 调用方传入的选项
//
// 解析完成后，必须保证 **paths 实际读取的那个变量**拿到生效目录 ——
// paths 读的是 paths.InstanceDirectoryEnv / paths.ResourceDirectoryEnv，
// 它们在改名过渡期可能仍指向旧名。无论解析结果来自哪一级，
// 都要把它同步到 paths 真正读的那个变量上，否则 paths 会用错根目录
// （数据库落到别处、日志写到别处，而且没有任何报错）。
//
// 注意：paths 包的根目录在进程内**只解析一次**，所以这个函数必须在
// 第一次访问 paths 之前调用；否则环境变量改了也不生效。
//
// 调用方显式传了目录、却因为环境变量已存在而被忽略时，会**告警** ——
// 静默忽略一个配置项是最难排查的那类问题。
func prepareDirEnv(newName, legacyName, pathsEnv, optionsDir string) error {
	dir, source := resolveDir(newName, legacyName, optionsDir)
	if dir == "" {
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("agent: 解析目录 %q 失败: %w", dir, err)
	}

	// 调用方的选项被环境变量盖掉时要说一声（否则调用方会以为自己传的值生效了）。
	if source != sourceOptions && strings.TrimSpace(optionsDir) != "" {
		logger.Get("pkg.agent").Warnf(
			"实例/资源目录选项被忽略：环境变量已设置（来源=%s，优先级更高）", source)
	}

	// 1) 新名：解析结果不是来自新名时，把新名补上，
	//    这样用户下次只需要认新名一个。
	if strings.TrimSpace(os.Getenv(newName)) == "" {
		if err := os.Setenv(newName, abs); err != nil {
			return fmt.Errorf("agent: 设置 %s 失败: %w", newName, err)
		}
	}

	// 2) paths 真正读的那个变量：必须等于生效目录。
	//    pathsEnv 可能就是新名（改名完成后），也可能是旧名（过渡期）。
	if pathsEnv != newName {
		if cur := strings.TrimSpace(os.Getenv(pathsEnv)); cur != abs {
			if err := os.Setenv(pathsEnv, abs); err != nil {
				return fmt.Errorf("agent: 设置 %s 失败: %w", pathsEnv, err)
			}
			// 这是本包自己写进去的（不是用户设置的旧变量），标记一下，
			// 免得后续读取把它当成「用户还在用旧变量」再报一次弃用告警。
			markInternalWrite(pathsEnv, abs)
		}
	}
	return nil
}

// 编译期断言：桥接驱动实现平台 IO 接口。
var _ platformio.Driver = (*bridgeDriver)(nil)

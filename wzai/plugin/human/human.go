// Package human 是 wzai 的「人性化 agent」插件。
//
// 设计定位（深度合并）：
//
//	协议端 / 插件体系 / 命令与权限  →  wzai（宿主）
//	聊天人格 / 记忆 / 技能 / 审批 / 子代理 / 触发器  →  aperson（agent 内核）
//
// 相比只做消息桥接的早期版本，本插件还把 aperson 的长期能力
// 提升为 wzai 原生命令，并复用 wzai 的角色阶梯做二次鉴权：
//
//	.human            查看人格与能力状态
//	.human task <事>  把事交给子代理（独立上下文，不阻塞聊天）
//	.human notes      列出笔记 / .human note <内容> 记一条
//	.human skills     列出技能 / .human skill <名>  查看技能全文
//	.human memory <词> 检索长期记忆
//	.human remind ... 设置触发器（once/interval/daily）
//	.human triggers   列出触发器 / .human forget <id> 删除
//	.human approvals  待审批命令 / .human approve|deny <id>
//	.human yolo on|off 切换当前会话审批模式
//	.group manage     群主/管理员申请群配置管理链接（群聊，需绑定 wzai 账号）
//	.stop             只停当前回合（保留会话历史；.clear 会连历史一起清掉）
//
// 配置（wzai.yaml）：
//
//	plugin_configs:
//	  human:
//	    enabled: true
//	    instance_dir: "."          # agent 实例目录（config/data/logs）
//	    resource_dir: ""           # aperson 只读资源（prompts/locales）
//	    disable_webui: false       # aperson WebUI 默认 :8010
//	    ignore_self: true
//	    fetch_images: true
//	    max_image_bytes: 8388608
//	    operators: ["onebotv11:123456789"]
package human

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/internal/accounts"
	"github.com/wzai/wzai/internal/computer"
	humanagent "github.com/wzai/wzai/pkg/agent"
	servicewebui "github.com/wzai/wzai/service/webui"
)

const pluginName = "human"

// humanAgentStart 抽成变量便于测试生命周期 context 的取消行为。
var humanAgentStart = humanagent.Start

// Plugin 是 wzai 插件入口。
var Plugin = wzai.DefinePlugin(wzai.Plugin{
	Name:        pluginName,
	Version:     "2.0.0",
	Priority:    90, // 先于 chat（100）：由 human 接管消息
	Description: "人性化 agent 内核（人格/记忆/技能/审批/子代理/触发器）",
	Manifest: &wzai.PluginManifest{
		Help: &wzai.PluginHelp{
			Title: "人性化 agent",
			Commands: []wzai.HelpCommand{
				{Cmd: "human", Desc: "查看人格与能力状态", Usage: "human"},
				{Cmd: "human task", Desc: "把任务交给子代理执行", Usage: "human task <任务描述>"},
				{Cmd: "human note", Desc: "记一条长期笔记", Usage: "human note <内容>"},
				{Cmd: "human notes", Desc: "列出笔记", Usage: "human notes [关键词]"},
				{Cmd: "human skill", Desc: "查看技能全文", Usage: "human skill <名称>"},
				{Cmd: "human skills", Desc: "列出技能", Usage: "human skills [关键词]"},
				{Cmd: "human memory", Desc: "检索长期记忆", Usage: "human memory <关键词>"},
				{Cmd: "human remind", Desc: "设置触发器", Usage: "human remind <once|interval|daily> <参数> <内容>"},
				{Cmd: "human triggers", Desc: "列出触发器", Usage: "human triggers"},
				{Cmd: "human forget", Desc: "删除触发器", Usage: "human forget <id>"},
				{Cmd: "human approvals", Desc: "查看待审批命令", Usage: "human approvals"},
				{Cmd: "human approve", Desc: "批准命令（可 --remember）", Usage: "human approve <id>"},
				{Cmd: "human deny", Desc: "拒绝命令", Usage: "human deny <id>"},
				{Cmd: "human yolo", Desc: "切换本会话自动放行", Usage: "human yolo on|off"},
				{Cmd: "group manage", Desc: "群主/管理员申请群配置管理链接", Usage: "group manage"},
				{Cmd: "stop", Desc: "只停当前回合（保留会话历史，与 .clear 不同）", Usage: "stop"},
			},
		},
	},
	Setup: setup,
})

// config 是插件配置。
type config struct {
	Enabled bool
	// AllowHeadless 是显式逃生口：仅当 enabled=false 且 allow_headless=true 时
	// 才允许跳过 human 内核启动（默认不允许，见 parseConfig）。
	AllowHeadless bool
	InstanceDir   string
	ResourceDir   string
	DisableWebUI  bool
	IgnoreSelf    bool
	FetchImages   bool
	MaxImageBytes int64
	// Operators 是显式操作员名单（"platform:user_id"），可调用 subagent/电脑工具。
	Operators []string
	// Nicknames 是触发词（昵称/别名），文本包含即视为在叫机器人。
	Nicknames []string
	// BlacklistGroups 优先于白名单。
	BlacklistGroups []string
	// WhitelistGroups 非空时只有白名单群生效。
	WhitelistGroups []string
	// MaxTriggersPerWindow 是每用户在窗口内最多触发次数（<=0 关闭）。
	MaxTriggersPerWindow int
	// TriggerWindowSeconds 是限流窗口（秒）。
	TriggerWindowSeconds int
	// DedupWindowSeconds 内相同内容不重复触发（<=0 关闭）。
	DedupWindowSeconds int
	// GroupCooldownSeconds 是同一群两次回复的最小间隔（<=0 关闭）。
	GroupCooldownSeconds int
	// DynamicDelayEnabled 为真时群越热闹开口越慢。
	DynamicDelayEnabled bool
	// PokeCooldownSeconds 是同一群戳一戳的最小间隔。
	PokeCooldownSeconds int
}

// defaultConfig 返回默认配置。
func defaultConfig() config {
	return config{
		Enabled:              true,
		InstanceDir:          ".",
		IgnoreSelf:           true,
		FetchImages:          true,
		MaxImageBytes:        8 << 20, // 8 MiB
		MaxTriggersPerWindow: 5,
		TriggerWindowSeconds: 60,
		DedupWindowSeconds:   30,
		GroupCooldownSeconds: 1,
		DynamicDelayEnabled:  true,
		PokeCooldownSeconds:  600,
	}
}

// humanizeConfigFromConfig 把插件配置转为门控器参数。
func humanizeConfigFromConfig(c config) humanizeConfig {
	hc := defaultHumanizeConfig()
	hc.Nicknames = c.Nicknames
	hc.BlacklistGroups = c.BlacklistGroups
	hc.WhitelistGroups = c.WhitelistGroups
	if c.MaxTriggersPerWindow > 0 {
		hc.MaxTriggersPerWindow = c.MaxTriggersPerWindow
	}
	if c.TriggerWindowSeconds > 0 {
		hc.TriggerWindow = time.Duration(c.TriggerWindowSeconds) * time.Second
	}
	if c.DedupWindowSeconds > 0 {
		hc.DedupWindow = time.Duration(c.DedupWindowSeconds) * time.Second
	}
	if c.GroupCooldownSeconds > 0 {
		hc.GroupCooldown = time.Duration(c.GroupCooldownSeconds) * time.Second
	}
	hc.DynamicDelay.Enabled = c.DynamicDelayEnabled
	if c.PokeCooldownSeconds > 0 {
		hc.PokeCooldown = time.Duration(c.PokeCooldownSeconds) * time.Second
	}
	return hc
}

// parseConfig 宽容解析 plugin_configs.human。
//
// human 是 wzai 的常驻核心插件：enabled=false 不再静默跳过，而是返回明确错误。
// 确需无 human 启动宿主时必须显式设置 allow_headless: true（逃生口，默认关闭）。
func parseConfig(raw any) (config, error) {
	cfg := defaultConfig()
	m, ok := raw.(map[string]any)
	if !ok {
		return cfg, nil
	}
	if v, ok := m["enabled"].(bool); ok {
		cfg.Enabled = v
	}
	if v, ok := m["allow_headless"].(bool); ok {
		cfg.AllowHeadless = v
	}
	if !cfg.Enabled && !cfg.AllowHeadless {
		return cfg, fmt.Errorf("human 是 wzai 核心常驻插件，不能通过 plugin_configs.human.enabled=false 禁用；纯核心模式请使用 `wzai core run`，如确需无 human 启动宿主请显式设置 allow_headless: true")
	}
	if v, ok := m["instance_dir"].(string); ok && strings.TrimSpace(v) != "" {
		cfg.InstanceDir = strings.TrimSpace(v)
	}
	if v, ok := m["resource_dir"].(string); ok && strings.TrimSpace(v) != "" {
		cfg.ResourceDir = strings.TrimSpace(v)
	}
	if v, ok := m["disable_webui"].(bool); ok {
		cfg.DisableWebUI = v
	}
	if v, ok := m["ignore_self"].(bool); ok {
		cfg.IgnoreSelf = v
	}
	if v, ok := m["fetch_images"].(bool); ok {
		cfg.FetchImages = v
	}
	if v, ok := configInt64(m["max_image_bytes"]); ok && v > 0 {
		cfg.MaxImageBytes = v
	}
	cfg.Operators = parseStringList(m["operators"])
	cfg.Nicknames = parseStringList(m["nicknames"])
	cfg.BlacklistGroups = parseStringList(m["blacklist_groups"])
	cfg.WhitelistGroups = parseStringList(m["whitelist_groups"])
	if v, ok := configInt(m["max_triggers_per_window"]); ok {
		cfg.MaxTriggersPerWindow = v
	}
	if v, ok := configInt(m["trigger_window_seconds"]); ok {
		cfg.TriggerWindowSeconds = v
	}
	if v, ok := configInt(m["dedup_window_seconds"]); ok {
		cfg.DedupWindowSeconds = v
	}
	if v, ok := configInt(m["group_cooldown_seconds"]); ok {
		cfg.GroupCooldownSeconds = v
	}
	if v, ok := m["dynamic_delay_enabled"].(bool); ok {
		cfg.DynamicDelayEnabled = v
	}
	if v, ok := configInt(m["poke_cooldown_seconds"]); ok {
		cfg.PokeCooldownSeconds = v
	}
	return cfg, nil
}

// configInt64 统一处理 YAML/JSON 解码后的数值类型（int/int64/uint64/float64 等）。
func configInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int:
		return int64(v), true
	case int8:
		return int64(v), true
	case int16:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case uint:
		return int64(v), true
	case uint8:
		return int64(v), true
	case uint16:
		return int64(v), true
	case uint32:
		return int64(v), true
	case uint64:
		return int64(v), true
	case float64:
		return int64(v), true
	case float32:
		return int64(v), true
	}
	return 0, false
}

// configInt 统一解析整数配置项。
func configInt(raw any) (int, bool) {
	v, ok := configInt64(raw)
	if !ok {
		return 0, false
	}
	return int(v), true
}

// parseStringList 宽容解析字符串列表。
func parseStringList(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		if strings.TrimSpace(v) != "" {
			return []string{strings.TrimSpace(v)}
		}
	}
	return nil
}

// plugin 是运行中的插件状态。
type plugin struct {
	ctx *wzai.Context
	cfg config
	rt  *humanagent.Runtime
	log *slog.Logger
	// owners 是 wzai 配置里的主人名单（自动映射为 aperson 操作员）。
	owners map[string]struct{}
	// control 是多 Agent 控制面适配（路由/群级覆盖/群级模型/身份合并）。
	control *controlPlane
	// gate 是拟人化门控器（昵称触发/群黑白名单/限流/延迟）。
	gate *humanize
	// done 在插件卸载时关闭，用于打断动态延迟的等待。
	done chan struct{}
	// stopOnce 保证 done 只关闭一次。
	stopOnce sync.Once
}

// setup 启动 agent 内核并订阅消息。
func setup(ctx *wzai.Context) (func(), error) {
	log := ctx.Logger()
	cfg, err := parseConfig(ctx.Config().PluginConfigs[pluginName])
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		// 只有显式 allow_headless: true 才会走到这里。
		log.Info("human 插件已按 allow_headless 显式跳过启动（无 human 内核）")
		return nil, nil
	}

	// WebUI 页面（配置项可在此编辑）。
	_ = ctx.RegisterWebUIPage(webuiPage())

	lifecycleCtx, cancelLifecycle := context.WithCancel(context.Background())
	instanceDir := cfg.InstanceDir
	// 宿主可能在插件启动前已按同一个 instance_dir 设置 WZAI_INSTANCE_DIR；
	// 此时传空避免 prepareDirEnv 误报“选项被环境变量忽略”。
	if envDir := strings.TrimSpace(os.Getenv("WZAI_INSTANCE_DIR")); envDir != "" {
		if abs, absErr := filepath.Abs(instanceDir); absErr == nil && filepath.Clean(abs) == filepath.Clean(envDir) {
			instanceDir = ""
		}
	}
	ctrl := newControlPlane(ctx, log)
	rt, err := humanAgentStart(lifecycleCtx, humanagent.Options{
		InstanceDir:  instanceDir,
		ResourceDir:  cfg.ResourceDir,
		DisableWebUI: cfg.DisableWebUI,
		AgentID:      ctrl.activeAgentID,
		Sender:       &humanSender{ctx: ctx, log: log},
	})
	if err != nil {
		cancelLifecycle()
		return nil, fmt.Errorf("human: 启动 agent 内核失败: %w", err)
	}

	p := &plugin{
		ctx: ctx, cfg: cfg, rt: rt, log: log,
		owners:  ownerSet(ctx.Config().Owners),
		control: ctrl,
		gate:    newHumanize(humanizeConfigFromConfig(cfg)),
		done:    make(chan struct{}),
	}
	// 显式操作员：允许其调用子代理 / 电脑工具。
	for _, op := range cfg.Operators {
		if idx := strings.Index(op, ":"); idx > 0 {
			rt.AddOperator(op[:idx], op[idx+1:])
		}
	}

	unsubs := []func(){
		ctx.Handle("message", p.onMessage),
		ctx.Handle("notice.group.poke", p.onPoke),
		p.registerCommands(),
	}
	// WebUI /api/agents 等管理接口可查看各 Agent 的在线/路由状态。
	if svc, ok := ctx.GetService("webui"); ok {
		if web, ok := svc.(*servicewebui.Service); ok && web != nil {
			web.SetAgentRuntimeStatusProvider(p.agentRuntimeStatus)
		}
	}
	// 暴露给其他插件（可选）。
	_ = ctx.AddService(pluginName, &Service{
		Runtime:       rt,
		DisableWebUI:  cfg.DisableWebUI,
		AgentsSummary: p.agentsStatusSummary,
		AgentStatus:   p.agentRuntimeStatus,
	}, false)

	status := rt.Status()
	log.Info("human agent 已启动",
		"instance", status.Instance,
		"webui", !cfg.DisableWebUI,
		"model_config", "编辑 <instance_dir>/config/model_config.toml 填入模型 API Key")
	return func() {
		for _, unsub := range unsubs {
			if unsub != nil {
				unsub()
			}
		}
		p.stopOnce.Do(func() { close(p.done) })
		cancelLifecycle()
		stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := rt.Stop(stopCtx); err != nil {
			log.Warn("human agent 关停异常", "err", err)
		}
	}, nil
}

// onMessage 把 wzai 消息事件转交给 agent。
//
// 拟人化门控（原 chat 插件能力）：
//   - 群黑白名单过滤；
//   - 只有被叫到（@ / 私聊 / 昵称命中）才接话；
//   - 每用户限流 + 内容去重 + 群冷却；
//   - 群越热闹，开口延迟越长（期间继续收集，不丢消息）。
func (p *plugin) onMessage(e *core.Event) {
	if e == nil || e.Kind != core.KindMessage {
		return
	}
	botID := e.BotID
	if botID == "" && e.Bot != nil {
		botID = e.Bot.ID
	}
	userID := e.UserID
	if userID == "" {
		userID = e.Sender.UserID
	}
	if p.cfg.IgnoreSelf && botID != "" && userID == botID {
		return
	}
	// 多 Agent 路由：显式 bot 绑定优先，默认/唯一 Agent 回退，歧义拒绝。
	agentID, ok := p.resolveEventAgent(e)
	if !ok {
		return
	}
	// wzai 主人 / 控制面 canonical 管理员自动获得操作员权限。
	p.ensureOperator(agentID, e, userID)

	isGroup := e.MessageType == "group"
	groupID := ""
	var groupOverride *accounts.EffectiveGroupSetting
	if isGroup {
		groupID = e.GroupID
		groupOverride = p.groupOverrideFor(agentID, e)
		if !p.groupAllowedWithOverride(groupID, groupOverride) {
			return
		}
	}

	msg := inboundFromEvent(e, p.cfg)
	if msg.Adapter == "" {
		return
	}
	msg = p.applyGroupSettings(msg, e, groupOverride, agentID)
	sandboxTarget := groupOverrideSandboxTarget(groupOverride)
	text := strings.TrimSpace(msg.Text)

	// 是否在叫机器人（@ / 私聊 / 昵称 / 群级关键词与概率）。
	if !p.shouldTriggerWithOverride(msg, isGroup, botID, groupOverride) {
		// 群里被忽略的消息只记热度（用于动态延迟），不触发推理。
		if isGroup {
			p.gate.recordInteraction(groupID)
		}
		return
	}

	userKey := msg.Adapter + ":" + userID
	if !p.gate.allow(userKey, groupID, text) {
		return
	}
	if !p.replyFrequencyAllowed(groupOverride) {
		return
	}

	// 动态延迟：群越热闹，越晚开口（延迟期间继续接收，不阻塞事件总线）。
	if delay := p.gate.delayFor(groupID); delay > 0 {
		if !p.gate.allowAfterDelay(userKey, groupID, text) {
			return
		}
		go func(m humanagent.InboundMessage, target string) {
			select {
			case <-time.After(delay):
			case <-p.done:
				return
			}
			p.dispatchWithSandboxTarget(m, target)
		}(msg, sandboxTarget)
		return
	}

	p.dispatchWithSandboxTarget(msg, sandboxTarget)
}

// dispatch 保留旧入口（无群级沙盒覆盖），内部委托给带 target 的版本。
func (p *plugin) dispatch(msg humanagent.InboundMessage) {
	p.dispatchWithSandboxTarget(msg, "")
}

// dispatchWithSandboxTarget 记录限流状态并把消息交给 agent（不阻塞事件总线）。
// 群级 sandbox_target 通过本次请求的 context 传递（不进入进程全局状态），
// 由 app 层绑定到对应会话/运行时，不泄漏到其他会话或 goroutine。
func (p *plugin) dispatchWithSandboxTarget(msg humanagent.InboundMessage, sandboxTarget string) {
	userKey := msg.Adapter + ":" + msg.UserID
	p.gate.record(userKey, msg.GroupID, strings.TrimSpace(msg.Text))
	ctx := computer.WithGroupTarget(context.Background(), sandboxTarget)
	go func() {
		if err := p.rt.Inject(ctx, msg); err != nil {
			p.log.Warn("human 处理消息失败",
				"err", err, "adapter", msg.Adapter, "group", msg.GroupID, "user", msg.UserID)
		}
	}()
}

// onPoke 处理群戳一戳（带冷却，原 chat 插件的被动回应）。
func (p *plugin) onPoke(e *core.Event) {
	if e == nil {
		return
	}
	targetID := ""
	if len(e.At) > 0 {
		targetID = e.At[0]
	}
	if raw, ok := e.Raw.(map[string]any); ok && targetID == "" {
		if t, ok := raw["target_id"]; ok {
			targetID = strings.TrimSpace(fmt.Sprint(t))
		}
	}
	botID := e.BotID
	if botID == "" && e.Bot != nil {
		botID = e.Bot.ID
	}
	if targetID == "" || botID == "" || targetID != botID {
		return
	}
	agentID, ok := p.resolveEventAgent(e)
	if !ok {
		return
	}
	userID := e.UserID
	if userID == "" {
		userID = e.Sender.UserID
	}
	p.ensureOperator(agentID, e, userID)
	groupID := e.GroupID
	groupOverride := p.groupOverrideFor(agentID, e)
	if groupID == "" || !p.groupAllowedWithOverride(groupID, groupOverride) {
		return
	}
	if !p.gate.pokeAllowed(groupID) {
		return
	}

	msg := p.applyGroupSettings(inboundFromEvent(e, p.cfg), e, groupOverride, agentID)
	msg.Text = "[有人戳了戳你]"
	msg.Images = nil
	if msg.UserID == "" {
		return
	}
	p.gate.record(msg.Adapter+":"+msg.UserID, groupID, msg.Text)
	ctx := computer.WithGroupTarget(context.Background(), groupOverrideSandboxTarget(groupOverride))
	go func() {
		if err := p.rt.Inject(ctx, msg); err != nil {
			p.log.Warn("human 处理戳一戳失败", "err", err)
		}
	}()
}

// groupOverrideSandboxTarget 读取群级 sandbox_target 覆盖（空 = 不覆盖）。
func groupOverrideSandboxTarget(ov *accounts.EffectiveGroupSetting) string {
	if ov == nil {
		return ""
	}
	return ov.SandboxTargetSetting()
}

// ownerSet 把 wzai owners（string/number 混排）转成字符串集合。
func ownerSet(owners []any) map[string]struct{} {
	out := make(map[string]struct{}, len(owners))
	for _, v := range owners {
		id := ownerIDString(v)
		if id != "" {
			out[id] = struct{}{}
		}
	}
	return out
}

// ownerIDString 规范化 owner ID（避免 float64 科学计数法）。
func ownerIDString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

// inboundFromEvent 把 wzai 事件转成 agent 入站消息。
func inboundFromEvent(e *core.Event, cfg config) humanagent.InboundMessage {
	botID := e.BotID
	if botID == "" && e.Bot != nil {
		botID = e.Bot.ID
	}
	userID := e.UserID
	if userID == "" {
		userID = e.Sender.UserID
	}

	msg := humanagent.InboundMessage{
		Adapter:   strings.ToLower(strings.TrimSpace(e.Adapter)),
		BotID:     botID,
		UserID:    userID,
		UserName:  e.SenderName(),
		CardName:  e.Sender.Card,
		GroupID:   e.GroupID,
		GroupName: e.GroupName,
		MessageID: e.MessageID,
		At:        e.At,
		Mentioned: e.IsToMe,
	}
	if msg.UserName == "" {
		msg.UserName = userID
	}
	if e.Time > 0 {
		msg.Timestamp = time.Unix(e.Time, 0)
	}

	if e.Message != nil {
		msg.Text = e.Message.Text()
		if len(msg.At) == 0 {
			msg.At = e.Message.AtOf()
		}
		msg.ReplyTo = e.QuoteID
		if msg.ReplyTo == "" {
			msg.ReplyTo = e.Message.QuoteID()
		}
		if cfg.FetchImages {
			for _, seg := range e.Message.FilterByType("image") {
				if img, ok := fetchImage(seg, cfg.MaxImageBytes); ok {
					msg.Images = append(msg.Images, img)
				}
			}
		}
	}
	if msg.Text == "" && len(msg.Images) == 0 {
		msg.Text = e.RawMessage
	}
	if !msg.Mentioned && botID != "" {
		for _, at := range msg.At {
			if at == botID {
				msg.Mentioned = true
				break
			}
		}
	}
	return msg
}

// fetchImage 取图片二进制：优先附件数据，其次 HTTP(S) URL。
func fetchImage(seg core.Segment, maxBytes int64) (humanagent.Image, bool) {
	img := humanagent.Image{Name: "image"}
	if seg.Attach != nil {
		if seg.Attach.Mime != "" {
			img.Mime = seg.Attach.Mime
		}
		if seg.Attach.Name != "" {
			img.Name = seg.Attach.Name
		}
		if len(seg.Attach.Data) > 0 {
			img.Data = seg.Attach.Data
			return img, true
		}
		if url := strings.TrimSpace(seg.Attach.URL); url != "" {
			if data, mime, ok := download(url, maxBytes); ok {
				img.Data, img.Mime = data, mime
				return img, true
			}
		}
	}
	url := strings.TrimSpace(seg.Data["url"])
	if url == "" {
		url = strings.TrimSpace(seg.Data["file"])
	}
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return humanagent.Image{}, false
	}
	data, mime, ok := download(url, maxBytes)
	if !ok {
		return humanagent.Image{}, false
	}
	img.Data, img.Mime = data, mime
	return img, true
}

// download 下载图片（5 秒超时 + 大小上限）。
func download(url string, maxBytes int64) ([]byte, string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", false
	}
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil || len(data) == 0 {
		return nil, "", false
	}
	return data, resp.Header.Get("Content-Type"), true
}

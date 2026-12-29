package human

// 本文件把 aperson 的长期能力提升为 wzai 原生命令（深度合并的核心）。
//
// 鉴权分层（两层互不替代）：
//   - wzai 角色阶梯：只读查询 → RoleMember；写入与执行 → RoleAdmin
//   - aperson 工具级鉴权（authz.Policy）+ 命令审批门（approval gate）
//
// 宿主只依赖 pkg/agent 的公开门面，不触碰 aperson 的 internal 包。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/internal/computer"
	"github.com/wzai/wzai/internal/visibility"
	humanagent "github.com/wzai/wzai/pkg/agent"
)

// registerCommands 注册 human 命令组，返回解绑函数。
func (p *plugin) registerCommands() func() {
	unregHuman := p.ctx.Command(&core.Command{
		Name:        "human",
		Aliases:     []string{"人格", "伙伴"},
		Description: "人性化 agent：状态、任务、笔记、技能、记忆、提醒、审批",
		Usage:       "human [task|note|notes|skill|skills|memory|remind|triggers|forget|approvals|approve|deny|yolo]",
		Permission:  core.RoleMember,
		Handler:     p.handleHuman,
	})
	// `.stop` / `.中断`：**只停当前回合**，**保留会话历史** ✓。
	//
	// ⚠️ 与 `.clear`（/clear）的区别必须说清（模型和用户都会混 ✗）：
	//   - `.stop`：置位「回合级中断位」⇒ 推理引擎在安全点收尾当前回合 ⇒
	//     **会话历史原样保留** ✓；
	//   - `.clear`：销毁会话运行时 ⇒ **连历史一起清掉** ✗。
	unregStop := p.ctx.Command(&core.Command{
		Name:        "stop",
		Aliases:     []string{"中断", "停"},
		Description: "只停当前回合，保留会话历史（与 .clear 不同：.clear 会连历史一起清掉）",
		Usage:       "stop",
		Permission:  core.RoleMember,
		Handler:     p.handleStop,
	})
	unregGroup := p.ctx.Command(&core.Command{
		Name:        "group",
		Aliases:     []string{"群", "群配置"},
		Description: "群聊管理入口：群主/管理员申请群配置管理链接",
		Usage:       "group manage|config",
		Permission:  core.RoleMember,
		Handler:     p.handleGroup,
	})
	return func() {
		if unregHuman != nil {
			unregHuman()
		}
		if unregStop != nil {
			unregStop()
		}
		if unregGroup != nil {
			unregGroup()
		}
	}
}

// handleStop 处理 `.stop` / `.中断`：置位当前会话的回合级中断位。
//
// 关键点：
//   - **只影响当前会话** ✓（别的会话照常跑）；
//   - **不清历史** ✓（这是它与 `.clear` 的根本区别）；
//   - 中断原因用**用户可见的安全措辞**，不复述用户原文 ✓。
func (p *plugin) handleStop(c *core.CommandContext) {
	session := p.sessionID(c.Event)
	if session == "" {
		_, _ = c.Reply("没能定位到当前会话，打断未生效。", false)
		return
	}
	// 空闲时没有「当前回合」可停。此时如果照旧置位中断位，下一条普通消息
	// 会在安全点②被这个陈旧中断位直接吞掉（既不调模型也不回复）。
	if !p.rt.IsTurnActive(session) {
		_, _ = c.Reply("当前没有进行中的回合，无需打断。", false)
		return
	}
	if !p.rt.InterruptTurn(session, "用户请求中断当前回合") {
		_, _ = c.Reply("打断未生效：agent 内核未就绪。", false)
		return
	}
	_, _ = c.Reply("已请求打断当前回合（会话历史保留；如需清历史请用 .clear）。", false)
}

// handleHuman 分发 human 子命令。
func (p *plugin) handleHuman(c *core.CommandContext) {
	sub := strings.ToLower(c.Arg(0))
	switch sub {
	case "", "status", "状态":
		p.cmdStatus(c)
	case "task", "任务":
		p.cmdTask(c)
	case "note", "记":
		p.cmdNoteAdd(c)
	case "notes", "笔记":
		p.cmdNotes(c)
	case "skill", "技能":
		p.cmdSkill(c)
	case "skills":
		p.cmdSkills(c)
	case "consolidate":
		p.cmdSkillsConsolidate(c)
	case "memory", "记忆":
		p.cmdMemory(c)
	case "review", "复盘", "审查":
		p.cmdReview(c)
	case "remind", "提醒":
		p.cmdRemind(c)
	case "triggers", "定时":
		p.cmdTriggers(c)
	case "forget", "忘了":
		p.cmdForget(c)
	case "approvals", "审批":
		p.cmdApprovals(c)
	case "approve", "允许":
		p.cmdResolve(c, true)
	case "deny", "拒绝":
		p.cmdResolve(c, false)
	case "yolo":
		p.cmdYolo(c)
	default:
		p.replyHelp(c)
	}
}

// replyHelp 输出 human 命令用法。
func (p *plugin) replyHelp(c *core.CommandContext) {
	lines := []string{
		"人性化 agent 命令：",
		"· human                    查看状态",
		"· human task <任务>        交给子代理执行",
		"· human note <内容>        记一条笔记",
		"· human notes [关键词]     列出/检索笔记",
		"· human skills [关键词]    列出/检索技能",
		"· human skill <名称>       查看技能全文",
		"· human memory <关键词>    检索长期记忆",
		"· human review [重点]         复盘：独立审查子代理复核最近的工作",
		"· human remind once <HH:MM 或 YYYY-MM-DD HH:MM> <内容>",
		"· human remind interval <分钟> <内容>",
		"· human remind daily <HH:MM> <内容>",
		"· human triggers           列出触发器",
		"· human forget <id>        删除触发器",
		"· human approvals          查看待审批命令",
		"· human approve|deny <id> [--remember]",
		"· human yolo on|off        本会话自动放行非硬线命令",
		"· group manage             群主/管理员申请群配置管理链接（群聊）",
		"· stop（.中断）            只停当前回合，**会话历史保留** ✓",
		"· clear（/clear）           连**历史一起**清掉 ✗（两者别混）",
	}
	_, _ = c.Reply(strings.Join(lines, "\n"), false)
}

// cmdStatus 输出状态。
func (p *plugin) cmdStatus(c *core.CommandContext) {
	st := p.rt.Status()
	lines := []string{fmt.Sprintf("人格内核：%s", runningText(st.Running))}
	lines = append(lines, fmt.Sprintf("实例目录：%s", st.Instance))
	lines = append(lines, fmt.Sprintf("在线时长：%s", st.Uptime.Round(time.Second)))
	lines = append(lines, fmt.Sprintf("平台驱动：%d", st.Drivers))
	lines = append(lines, fmt.Sprintf("已装技能：%d", len(p.rt.ListSkills("", 500))))

	ctx := context.Background()
	if n, err := p.rt.CountNotes(ctx); err == nil {
		lines = append(lines, fmt.Sprintf("长期笔记：%d 条", n))
	}
	if p.rt.ApprovalEnabled() {
		lines = append(lines, fmt.Sprintf("命令审批：待审 %d 条，模式 %s",
			len(p.rt.ListPendingApprovals()), p.rt.ApprovalMode()))
	} else {
		lines = append(lines, "命令审批：未启用")
	}
	_, _ = c.Reply(strings.Join(lines, "\n"), false)
}

// cmdTask 把任务交给子代理。
func (p *plugin) cmdTask(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	task := strings.TrimSpace(c.Rest(1))
	if task == "" {
		_, _ = c.Reply("用法：human task <任务描述>", false)
		return
	}
	_, _ = c.Reply("收到，交给子代理去办了，完成后我告诉你。", false)

	event := c.Event
	agentID, _ := p.resolveEventAgent(event)
	go func() {
		base := context.Background()
		if agentID != 0 {
			base = computer.WithAgentID(base, agentID)
		}
		ctx, cancel := context.WithTimeout(base, 10*time.Minute)
		defer cancel()
		conclusion, err := p.rt.RunTask(ctx, task)
		if err != nil {
			p.replyToEvent(event, "任务失败："+err.Error())
			return
		}
		p.replyToEvent(event, "任务完成：\n"+truncate(conclusion, 1200))
	}()
}

// cmdNoteAdd 记一条笔记。
func (p *plugin) cmdNoteAdd(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	content := strings.TrimSpace(c.Rest(1))
	if content == "" {
		_, _ = c.Reply("用法：human note <要记住的内容>", false)
		return
	}
	id, err := p.rt.AddNote(context.Background(), "fact", content, p.sessionID(c.Event), "wzai")
	if err != nil {
		_, _ = c.Reply("记笔记失败："+err.Error(), false)
		return
	}
	_, _ = c.Reply(fmt.Sprintf("记住了（#%d）。", id), false)
}

// cmdNotes 列出/检索笔记。
//
// 鉴权：笔记内容可能包含私聊信息，普通成员不得读取，因此要求管理员权限。
//
// 场合可见性：即使管理员，在**群聊**里也只能看到「当前场合可直接说出来」的笔记
// （enforceQuotable=true），否则会把别人的私聊原文直接打到群里 —— 这正是
// 守嘴（两轴模型）要堵的事故。私聊场合则不做这层过滤。
func (p *plugin) cmdNotes(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	query := strings.TrimSpace(c.Rest(1))
	aud := p.audienceOf(c)
	items, err := p.rt.ListNotesForAudience(context.Background(), query, 20, aud, aud.IsGroup)
	if err != nil {
		_, _ = c.Reply("读取笔记失败："+err.Error(), false)
		return
	}
	if len(items) == 0 {
		if aud.IsGroup {
			// 不透露「存在但不能说」的笔记，避免侧信道泄露隐私存在性。
			_, _ = c.Reply("没有可以在群里说的笔记。", false)
			return
		}
		_, _ = c.Reply("没有相关笔记。", false)
		return
	}
	lines := make([]string, 0, len(items)+1)
	lines = append(lines, fmt.Sprintf("笔记（%d 条）：", len(items)))
	for _, n := range items {
		lines = append(lines, fmt.Sprintf("#%d [%s] %s", n.ID, n.Kind, truncate(n.Content, 120)))
	}
	_, _ = c.Reply(strings.Join(lines, "\n"), false)
}

// audienceOf 依据当前事件构造发言场合（用于可见性过滤）。
func (p *plugin) audienceOf(c *core.CommandContext) visibility.Audience {
	aud := visibility.Audience{}
	if c == nil || c.Event == nil {
		return aud
	}
	aud.IsGroup = c.Event.MessageType == "group"
	aud.SessionID = p.sessionID(c.Event)
	aud.UserID = c.Event.UserID
	if aud.UserID == "" {
		aud.UserID = c.Event.Sender.UserID
	}
	return aud
}

// cmdSkills 列出/检索技能。
// cmdSkillsConsolidate 整合重叠的技能。
//
// 对应 Hermes agent/curator.py：技能库长了一会儿会出现重叠技能，
// 这里把它们合并成一本类别级伞形技能。
//
// 参数：--dry-run 只报告不改动；--max=N 限制单次合并数。
//
// 鉴权：技能整合会**改写技能库**（合并正文、删除源技能），
// 因此与写入类命令（note / remind / forget）一样要求管理员权限，
// 普通成员不得触发库变更。
func (p *plugin) cmdSkillsConsolidate(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	args := strings.ToLower(c.Rest(1))
	dryRun := strings.Contains(args, "dry-run") || strings.Contains(args, "dry_run")
	maxMerges := 0
	if idx := strings.Index(args, "--max="); idx >= 0 {
		rest := args[idx+len("--max="):]
		if space := strings.IndexAny(rest, " \t"); space >= 0 {
			rest = rest[:space]
		}
		if n, err := strconv.Atoi(rest); err == nil && n > 0 {
			maxMerges = n
		}
	}

	summary, err := p.rt.ConsolidateSkills(dryRun, maxMerges)
	if err != nil {
		_, _ = c.Reply("技能整合失败："+err.Error(), false)
		return
	}
	if dryRun {
		summary = "【试算】" + summary
	}
	_, _ = c.Reply(summary, false)
}

func (p *plugin) cmdSkills(c *core.CommandContext) {
	query := strings.TrimSpace(c.Rest(1))
	items := p.rt.ListSkills(query, 30)
	if len(items) == 0 {
		if query != "" {
			_, _ = c.Reply("没有匹配的技能。", false)
		} else {
			_, _ = c.Reply("还没有技能。让我学会一个流程后会自动写入。", false)
		}
		return
	}
	title := "技能"
	if query != "" {
		title = "技能检索"
	}
	lines := make([]string, 0, len(items)+1)
	lines = append(lines, fmt.Sprintf("%s（%d 个）：", title, len(items)))
	for _, e := range items {
		if e.Category != "" {
			lines = append(lines, fmt.Sprintf("· [%s] %s — %s", e.Category, e.Name, truncate(e.Description, 100)))
		} else {
			lines = append(lines, fmt.Sprintf("· %s — %s", e.Name, truncate(e.Description, 100)))
		}
	}
	_, _ = c.Reply(strings.Join(lines, "\n"), false)
}

// cmdSkill 查看技能全文。
func (p *plugin) cmdSkill(c *core.CommandContext) {
	name := strings.TrimSpace(c.Arg(1))
	if name == "" {
		_, _ = c.Reply("用法：human skill <名称>", false)
		return
	}
	skill, err := p.rt.GetSkill(name)
	if err != nil {
		_, _ = c.Reply("找不到技能："+err.Error(), false)
		return
	}
	_, _ = c.Reply(fmt.Sprintf("【%s】%s\n\n%s", skill.Name, skill.Description, truncate(skill.Body, 2500)), false)
}

// cmdMemory 检索长期记忆。
//
// 鉴权：记忆库是 bot 的内部记忆，普通成员不得读取，因此要求管理员权限
// （与写入类命令 cmdNoteAdd 保持一致）。
//
// 场合可见性：**群里不做记忆检索**。
//
// 记忆召回是「知道 ≠ 能说」的典型场景：agent 心里知道某条记忆，但那条记忆
// 可能来自别人的私聊、在当前场合**根本不能说**。而本命令的输出是**原样打印**
// 命中内容 —— 在群里执行等于把私密记忆直接打到群里。
//
// 私聊场合则可以打印：管理员就是运维本人，私聊是安全的出口。
func (p *plugin) cmdMemory(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	query := strings.TrimSpace(c.Rest(1))
	if query == "" {
		_, _ = c.Reply("用法：human memory <关键词>", false)
		return
	}
	aud := p.audienceOf(c)
	if aud.IsGroup {
		// 不在群里检索记忆：命令输出是原样打印命中内容，
		// 而记忆里的私密片段在群里不能说。宁可不答，也不泄露。
		_, _ = c.Reply("记忆检索只在私聊里进行（群聊里检索会把私密记忆打到群里）。", false)
		return
	}
	// 把当前场合带进上下文：记忆内核据此判断每条命中「能不能说」。
	ctx := visibility.WithAudience(context.Background(), aud)
	hits, err := p.rt.MemorySearch(ctx, query, 8)
	if err != nil {
		_, _ = c.Reply("检索记忆失败："+err.Error(), false)
		return
	}
	if len(hits) == 0 {
		_, _ = c.Reply("没想起相关的事。", false)
		return
	}
	lines := make([]string, 0, len(hits)+1)
	lines = append(lines, fmt.Sprintf("想起 %d 条：", len(hits)))
	for _, h := range hits {
		lines = append(lines, "· "+truncate(h.Content, 160))
	}
	_, _ = c.Reply(strings.Join(lines, "\n"), false)
}

// cmdReview 发起一次复盘（独立审查子代理复核最近的工作）。
//
// 对应 Hermes 的 /review：审查者在独立上下文里运行，结论会回到当前会话。
//
// 鉴权：独立复盘子代理拥有完整工具集（含电脑沙盒，可读代码、跑测试），
// 且每次触发都是一次完整的 LLM agent 运行（成本敞口）。
// 因此要求管理员权限，普通成员不得触发。
func (p *plugin) cmdReview(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	focus := strings.TrimSpace(c.Rest(1))
	sessionID := p.sessionID(c.Event)
	if sessionID == "" {
		_, _ = c.Reply("无法确定当前会话，复盘失败", false)
		return
	}
	note, err := p.rt.Review(context.Background(), sessionID, focus)
	if err != nil {
		_, _ = c.Reply("复盘失败："+err.Error(), false)
		return
	}
	_, _ = c.Reply(note, false)
}

// cmdRemind 设置触发器。
func (p *plugin) cmdRemind(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	kind := strings.ToLower(strings.TrimSpace(c.Arg(1)))
	sessionID := p.sessionID(c.Event)
	ctx := context.Background()

	var (
		id  uint
		err error
	)
	switch kind {
	case "once", "一次":
		spec := strings.TrimSpace(c.Arg(2))
		instruction := strings.TrimSpace(c.Rest(3))
		if spec == "" || instruction == "" {
			_, _ = c.Reply("用法：human remind once <HH:MM 或 YYYY-MM-DD HH:MM> <内容>", false)
			return
		}
		runAt, perr := parseWhen(spec)
		if perr != nil {
			_, _ = c.Reply("时间格式不对："+perr.Error(), false)
			return
		}
		id, err = p.rt.AddTrigger(ctx, "once", instruction, sessionID, instruction, &runAt, 0, "")
	case "interval", "间隔":
		minutes, perr := strconv.Atoi(strings.TrimSpace(c.Arg(2)))
		instruction := strings.TrimSpace(c.Rest(3))
		if perr != nil || minutes < 1 || instruction == "" {
			_, _ = c.Reply("用法：human remind interval <分钟> <内容>（分钟 >= 1）", false)
			return
		}
		id, err = p.rt.AddTrigger(ctx, "interval", instruction, sessionID, instruction, nil, minutes*60, "")
	case "daily", "每天":
		hhmm := strings.TrimSpace(c.Arg(2))
		instruction := strings.TrimSpace(c.Rest(3))
		if hhmm == "" || instruction == "" {
			_, _ = c.Reply("用法：human remind daily <HH:MM> <内容>", false)
			return
		}
		id, err = p.rt.AddTrigger(ctx, "daily", instruction, sessionID, instruction, nil, 0, hhmm)
	default:
		_, _ = c.Reply("用法：human remind <once|interval|daily> ...", false)
		return
	}
	if err != nil {
		_, _ = c.Reply("设置提醒失败："+err.Error(), false)
		return
	}
	_, _ = c.Reply(fmt.Sprintf("好，记下了（id=%d），到点我会主动来找你。", id), false)
}

// cmdTriggers 列出触发器。
func (p *plugin) cmdTriggers(c *core.CommandContext) {
	items, err := p.rt.ListTriggers(context.Background(), p.sessionID(c.Event))
	if err != nil {
		_, _ = c.Reply("读取触发器失败："+err.Error(), false)
		return
	}
	if len(items) == 0 {
		_, _ = c.Reply("当前没有定时任务。", false)
		return
	}
	lines := make([]string, 0, len(items)+1)
	lines = append(lines, fmt.Sprintf("定时任务（%d 条）：", len(items)))
	for _, t := range items {
		next := t.NextRunAt
		if next == "" {
			next = "-"
		}
		lines = append(lines, fmt.Sprintf("#%d [%s] %s（下次 %s）", t.ID, t.Kind, truncate(t.Instruction, 80), next))
	}
	_, _ = c.Reply(strings.Join(lines, "\n"), false)
}

// cmdForget 删除触发器。
func (p *plugin) cmdForget(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	id, err := strconv.ParseUint(strings.TrimSpace(c.Arg(1)), 10, 64)
	if err != nil {
		_, _ = c.Reply("用法：human forget <id>", false)
		return
	}
	ok, err := p.rt.RemoveTrigger(context.Background(), uint(id))
	if err != nil || !ok {
		_, _ = c.Reply("删除失败或不存在。", false)
		return
	}
	_, _ = c.Reply(fmt.Sprintf("已删除触发器 #%d。", id), false)
}

// cmdApprovals 查看待审批命令。
func (p *plugin) cmdApprovals(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	pending := p.rt.ListPendingApprovals()
	if len(pending) == 0 {
		_, _ = c.Reply("没有待审批的命令。", false)
		return
	}
	lines := make([]string, 0, len(pending)+2)
	lines = append(lines, fmt.Sprintf("待审批（%d 条）：", len(pending)))
	for _, req := range pending {
		lines = append(lines, fmt.Sprintf("· %s [%s] %s", req.ID, req.Risk, truncate(req.Command, 140)))
	}
	lines = append(lines, "回复 human approve <id> 或 human deny <id>")
	_, _ = c.Reply(strings.Join(lines, "\n"), false)
}

// cmdResolve 批准/拒绝一条审批请求。
func (p *plugin) cmdResolve(c *core.CommandContext, approved bool) {
	if !p.requireAdmin(c) {
		return
	}
	id := strings.TrimSpace(c.Arg(1))
	if id == "" {
		_, _ = c.Reply("用法：human approve|deny <id> [--remember]", false)
		return
	}
	remember := false
	for _, arg := range c.Args {
		if arg == "--remember" || arg == "-r" {
			remember = true
		}
	}
	if !p.rt.ResolveApproval(id, approved, remember) {
		_, _ = c.Reply("审批请求不存在或已处理。", false)
		return
	}
	if approved {
		_, _ = c.Reply("已批准。", false)
	} else {
		_, _ = c.Reply("已拒绝。", false)
	}
}

// cmdYolo 切换当前会话的自动放行。
func (p *plugin) cmdYolo(c *core.CommandContext) {
	if !p.requireAdmin(c) {
		return
	}
	session := p.sessionID(c.Event)
	switch strings.ToLower(strings.TrimSpace(c.Arg(1))) {
	case "on", "开", "true":
		p.rt.SetSessionYolo(session, true)
		_, _ = c.Reply("已开启自动放行（硬线命令仍会被拒绝）。", false)
	case "off", "关", "false":
		p.rt.SetSessionYolo(session, false)
		_, _ = c.Reply("已关闭自动放行。", false)
	default:
		_, _ = c.Reply(fmt.Sprintf("当前自动放行：%v。用法：human yolo on|off",
			p.rt.SessionYolo(session)), false)
	}
}

// requireAdmin 校验管理员权限，失败时回复提示。
func (p *plugin) requireAdmin(c *core.CommandContext) bool {
	if c.Event != nil && p.roleOf(c.Event).Allows(core.RoleAdmin) {
		return true
	}
	_, _ = c.Reply("这个操作需要管理员权限。", false)
	return false
}

// roleOf 计算事件发起者的 wzai 角色（含 owners/admins/群角色 + 控制面
// canonical 身份对应的 Agent 角色，跨平台 IM 身份合并后权限一致）。
func (p *plugin) roleOf(e *core.Event) core.Role {
	if e == nil {
		return core.RoleMember
	}
	role := core.RoleMember
	if p.ctx != nil {
		role = p.ctx.Role(e)
	}
	if p.control != nil && p.control.accounts != nil {
		agentID, ok := p.resolveEventAgent(e)
		if !ok {
			return core.RoleMember
		}
		userID := e.UserID
		if userID == "" {
			userID = e.Sender.UserID
		}
		if r := p.control.effectiveRole(agentID, e.Adapter, userID); r.Level() > role.Level() {
			role = r
		}
	}
	return role
}

// sessionID 计算事件对应的 aperson 会话 ID。
func (p *plugin) sessionID(e *core.Event) string {
	if e == nil {
		return ""
	}
	msg := p.inboundForEvent(e)
	id, err := humanagent.SessionID(msg)
	if err != nil {
		return ""
	}
	return id
}

// replyToEvent 直接把文本回复到事件来源（绕过 agent 推理）。
func (p *plugin) replyToEvent(e *core.Event, text string) {
	if e == nil || strings.TrimSpace(text) == "" {
		return
	}
	_, _ = e.Reply(text, false)
}

// parseWhen 解析一次性时间："HH:MM" 或 "YYYY-MM-DD HH:MM"。
func parseWhen(spec string) (time.Time, error) {
	spec = strings.TrimSpace(spec)
	now := time.Now()
	if len(spec) == 5 && spec[2] == ':' {
		t, err := time.ParseInLocation("15:04", spec, time.Local)
		if err != nil {
			return time.Time{}, err
		}
		candidate := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, time.Local)
		if !candidate.After(now) {
			candidate = candidate.Add(24 * time.Hour)
		}
		return candidate, nil
	}
	for _, layout := range []string{"2006-01-02 15:04", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, spec, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("无法识别 %q", spec)
}

// truncate 按 rune 截断。
func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// runningText 把运行状态转为中文。
func runningText(running bool) string {
	if running {
		return "在线"
	}
	return "已停止"
}

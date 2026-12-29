package app

// 本文件组装平台 IO、插件运行时、心流与聊天流水线
// （对应 Python src/main.py MainSystem._init_components 的接线部分）。

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/accounts"
	"github.com/maibot/maibot/internal/agent"
	"github.com/maibot/maibot/internal/authz"
	"github.com/maibot/maibot/internal/chat/chatutils"
	"github.com/maibot/maibot/internal/chat/heartflow"
	"github.com/maibot/maibot/internal/chat/imagesystem"
	"github.com/maibot/maibot/internal/chat/messagereceive"
	"github.com/maibot/maibot/internal/common/async"
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/computer"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/core"
	"github.com/maibot/maibot/internal/emoji"
	"github.com/maibot/maibot/internal/files"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/mcp"
	"github.com/maibot/maibot/internal/memory"
	memprovider "github.com/maibot/maibot/internal/memory/provider"
	"github.com/maibot/maibot/internal/notes"
	"github.com/maibot/maibot/internal/paths"
	"github.com/maibot/maibot/internal/platformio"
	"github.com/maibot/maibot/internal/platformio/drivers"
	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
	"github.com/maibot/maibot/internal/prompt"
	"github.com/maibot/maibot/internal/services/botaccount"
	"github.com/maibot/maibot/internal/services/memoryflow"
	"github.com/maibot/maibot/internal/services/messageservice"
	"github.com/maibot/maibot/internal/services/ratelimit"
	sendservice "github.com/maibot/maibot/internal/services/send"
	"github.com/maibot/maibot/internal/skills"
	"github.com/maibot/maibot/internal/visibility"
	"github.com/maibot/maibot/internal/websearch"
	"github.com/maibot/maibot/internal/wzai"
	"github.com/maibot/maibot/internal/wzai/tools"
)

// wiring 是组装后的运行时依赖集合。
type wiring struct {
	cfg        *config.Manager
	llm        *llm.Manager
	platform   *platformio.Manager
	plugins    *pluginruntime.PluginRuntimeManager
	heartflow  *heartflow.HeartflowManager
	bot        *messagereceive.ChatManager
	chat       *messagereceive.ChatBot
	receiver   *heartflow.HeartFCMessageReceiver
	sendSvc    *sendservice.Service
	webSearch  *websearch.Service
	memorySvc  *memory.Service
	memoryFlow *memoryflow.MemoryAutomationService
	mcpSvc     *mcp.Service
	// mcpTrustGate 是 MCP 工具的信任闸门（缺注解 = fail closed 需授权）。
	//
	// MCP 服务器是**第三方进程**，它们声明的工具可能写文件、发请求、删数据。
	// 闸门按会话记录授权：只读工具直通，破坏性/缺注解的工具需要授权，
	// 授权随会话结束失效（见 internal/wzai/mcp_bridge.go）。
	mcpTrustGate *mcp.TrustGate
	prompts      *prompt.Manager
	imageMgr     *imagesystem.ImageManager
	filesSvc     *files.Service
	noteSvc      *notes.Service
	skillSvc     *skills.Service
	computerSvc  *computer.Service
	// sandboxMgr 把当前 Agent 的 SSH sandbox_targets 接入电脑工具执行器。
	sandboxMgr *computer.SandboxManager
	// accountsSvc 是控制面服务（可 nil：非数据库/旧模式）。
	accountsSvc *accounts.Service
	// activeAgentID 是默认/主 Agent（多 Agent 并发时用于旧 AgentID==0 上下文）。
	activeAgentID uint
	// modelOverrides / sessionCanonical 保存 per-session 群级模型覆盖与
	// canonical 用户键，供新建 Runtime 时注入。
	modelOverrides   sync.Map // sessionID -> llm.ModelOverride
	sessionCanonical sync.Map // sessionID -> string
	sessionGroupCtx  sync.Map // sessionID -> groupContextOverride
	sandboxTargets   sync.Map // sessionID -> string (群级 sandbox_target 覆盖)
	sessionAgents    sync.Map // sessionID -> uint (控制面 Agent 隔离)
	// agentSvc 是**外接 Agent**（ACP）服务。
	//
	// ⚠️ 以前它只在 `app.go` 里被 new 出来并 Start ✓，
	// 但**工具从来没进过模型的工具清单** ✗✗ ⇒
	// 外接 Agent 对模型而言完全不存在 ✗。
	// ⇒ 现在 wiring 持有它 ✓，会话创建时把它的工具注入 runtime ✓。
	agentSvc   *agent.Service
	triggerSvc *TriggerService
	policy     *authz.Policy
	// approvalGate 是命令审批门（对应 Hermes approval gate）：
	// Policy 判“工具可用性”，Gate 判“命令内容安全性”。
	approvalGate *authz.Gate
	// memoryProviders 是可插拔记忆提供方注册表（Hermes MemoryProvider 移植）。
	memoryProviders *memprovider.Registry
	// memoryProvider 是内置默认 provider（registry 的激活项）。
	memoryProvider memprovider.Provider
	// skillCurator 记录工具序列并提示沉淀技能（技能自改进闭环，跨会话共享）。
	skillCurator *skills.Curator
	// discretionGuard 是发言前守嘴检查器（跨会话共享：私密片段登记表）。
	discretionGuard *wzai.DiscretionGuard
	// secretRegistry 记录私密可见域写下的原文（守嘴第二道防线）。
	secretRegistry *visibility.SecretRegistry
	// liveRuntimes 记录 sessionID -> *wzai.Runtime（权限主体更新用）。
	liveRuntimes sync.Map
	// subagentRunner 是宿主直接派活用的子代理执行器（无会话绑定的前台调用）。
	subagentRunnerOnce sync.Once
	subagentRunner     tools.SubAgentRunner
	gdb                *gorm.DB
	log                *logger.Logger

	// serverDriver 是 maim_message 旧链 WebSocket 服务端驱动（可为 nil）。
	serverDriver *drivers.LegacyServerDriver

	// sessionRoutes 记录 session_id → "platform[:account[:scope]]"，
	// 供 platformio.Manager 反查出站路由（MD5 会话 ID 不可逆）。
	sessionRoutes sync.Map
}

// buildWiring 创建并连接各组件。
func buildWiring(ctx context.Context, cfgMgr *config.Manager, gdb *gorm.DB,
	emojiMgr *emoji.Manager, memorySvc *memory.Service, llmMgr *llm.Manager, fileSvc *files.Service,
	activeAgentID uint) (*wiring, error) {
	cfg := cfgMgr.Config()
	log := logger.Get("main.wiring")
	w := &wiring{cfg: cfgMgr, llm: llmMgr, memorySvc: memorySvc, filesSvc: fileSvc, gdb: gdb, log: log}

	// 0.0 辅助任务档位（省钱配置）：把 [auxiliary] 的任务→档位映射注入 LLM 管理器。
	//     辅助活（压缩摘要、记忆整理、审批分类、复盘、自我复盘、标题生成）
	//     默认落在便宜的档位上，而不是主对话的贵模型。
	applyAuxiliarySlots(llmMgr, cfg)

	// 0. 笔记服务（长期笔记：note_* 工具 + 推理注入）。
	w.noteSvc = notes.New(gdb)

	// 0.0.1 记忆提供方注册表 + 内置默认 provider（kernel + notes）。
	// 对应 Hermes plugins/memory 的"按名激活"：builtin 是当前唯一内置项。
	w.buildDefaultMemoryProvider()

	// 0.0 技能服务（skill_* 工具 + 提示词技能索引）。
	w.skillSvc = skills.NewDefault()
	// 技能自改进闭环：候选表落在 data/skill_candidates.json，跨会话共享。
	w.skillCurator = skills.NewCurator(filepath.Join(paths.Data(), "skill_candidates.json"))
	// 守嘴机制：私密片段登记表 + 发言前检查器（跨会话共享）。
	w.secretRegistry = visibility.NewSecretRegistry()
	w.discretionGuard = wzai.NewDiscretionGuard(w.secretRegistry, func(reason string) {
		log.Warnf("守嘴守卫拦截: %s", reason)
	})

	// 0.0.9 控制面（可多 Agent 数据隔离）：初始化账号服务并确保默认 Agent。
	// 失败时保持单 Agent 旧行为，不影响启动。
	if gdb != nil {
		if accSvc, aerr := accounts.New(gdb, paths.Data()); aerr != nil {
			log.Warnf("初始化账号控制面失败（继续单 Agent 模式）: %v", aerr)
		} else {
			w.accountsSvc = accSvc
			if w.activeAgentID == 0 {
				w.activeAgentID = activeAgentID
			}
			if w.activeAgentID == 0 {
				if def, derr := accSvc.EnsureDefaultAgent(); derr != nil {
					log.Warnf("解析默认 Agent 失败: %v", derr)
				} else if def != nil {
					w.activeAgentID = def.ID
				}
			}
		}
	} else if activeAgentID != 0 {
		w.activeAgentID = activeAgentID
	}

	// 0.1 电脑沙盒（run_command 等干活工具）。
	w.computerSvc = computer.New(cfg.Computer)
	// 受保护路径清单：内置 + 用户追加 − 用户移除 ✓。
	if w.computerSvc != nil {
		w.computerSvc.ProtectedPaths = cfg.Computer.ProtectedPaths
		w.computerSvc.UnprotectedPaths = cfg.Computer.UnprotectedPaths
	}
	if err := w.computerSvc.Start(ctx); err != nil {
		log.Warnf("电脑沙盒启动失败: %v", err)
		w.computerSvc = nil
	}
	// 0.1.1 SSH 沙盒目标接线（无目标时 MultiExecutor 完全回退到本地执行器）。
	// 管理器会按 Agent 加载全部控制面 Agent 的目标表，主 Agent 仅用于
	// AgentID==0 的兼容上下文。
	if w.computerSvc != nil && w.accountsSvc != nil {
		local := computer.NewLocalExecutor(w.computerSvc)
		mgr := computer.NewSandboxManager(w.accountsSvc, w.activeAgentID, local, cfg.Computer, log)
		baseEnabled := cfg.Computer.Enabled
		mgr.SetOnTargetsChanged(func(hasTargets bool) {
			if w.computerSvc != nil {
				w.computerSvc.SetEnabled(baseEnabled || hasTargets)
			}
		})
		if err := mgr.Refresh(ctx); err != nil {
			log.Warnf("加载 Agent SSH 沙盒目标失败: %v", err)
		}
		w.sandboxMgr = mgr
		w.computerSvc.SetExecutor(mgr.Multi())
		w.computerSvc.SetEnabled(baseEnabled || mgr.HasTargets())
	}

	// 0.2 主动触发器服务（AI 自主定任务）。
	w.triggerSvc = NewTriggerService(gdb)
	w.triggerSvc.SetFireCallback(w.InjectTriggerEvent)
	w.triggerSvc.Start(ctx)

	// 0.2.1 外接 Agent（ACP）。
	//
	// ⚠️ 以前这个服务在 `app.go` 里被 new 出来并 Start ✓，
	// 但**它的工具从来没进过模型的工具清单** ✗✗ ⇒
	// 外接 Agent 对模型而言**完全不存在** ✗（子进程起来了没人能说话 ✗）。
	// ⇒ 现在 wiring 持有它 ✓，会话创建时把工具注入 runtime ✓。
	//
	// ⚠️ 只有 `enabled = true` 时才创建 ✓ —— 默认关闭 ✓（行为不变 ✓）。
	if cfg.Agent.Enabled {
		w.agentSvc = agent.New(cfg.Agent)
		// 注入聊天流目录 ⇒ `agent_chats` / `agent_recent` 才有真实数据 ✓。
		//
		// ⚠️ 以前**没有实现**这个接口 ✓ ⇒ 那个 `SetSessionDirectory` 注入口是死的 ✓
		// ⇒ 两个工具**永远**返回「未配置聊天流目录」✗。
		w.agentSvc.Provider().SetSessionDirectory(newChatSessionDirectory(gdb))
	}

	// 0.3 统一权限系统（工具级别 + 操作员名单 + 审计）。
	w.policy = authz.NewPolicy()
	// MCP 工具按「**显式开放**」登记进权限表 ✓ ——
	// ①「未登记 ⇒ 开放 + 告警」的**噪音消失** ✓ ⇒
	// ②「**显式开放**」与「**漏登记**」从此**可区分** ✓ ✓。
	// ⚠️ 登记用**完整名**（`server__tool` ✓）⇒ 与内置工具**分属不同名字空间** ✓ ⇒
	// 「一个叫 `reply` 的 MCP 工具」**不会**继承内置 `reply` 的权限级别 ✗ ✓。
	mcp.SetToolAuthzRegistrar(func(authzKey string) {
		w.policy.SetToolLevel(authzKey, authz.LevelOpen)
	})
	// 配置驱动的工具级别覆盖：既覆盖内置工具，也覆盖 MCP 完整名。
	applyToolLevelConfig(w.policy, cfg.Security.ToolLevels)
	w.policy.AddOperator("console", "operator") // 本地控制台操作员
	for _, acct := range cfg.Bot.Platforms {
		// bot 自身账号视为操作员（platform:account 格式）。
		if idx := strings.Index(acct, ":"); idx > 0 {
			w.policy.AddOperator(acct[:idx], acct[idx+1:])
		}
	}

	// 0.4 命令审批门（对应 Hermes tools/approval*.py）。
	// 与上面的 Policy 互补：Policy 判“能不能用这个工具”，
	// Gate 判“这条具体命令是否安全”（规则分级 + 可选守卫模型 + 人工审批）。
	w.approvalGate = authz.NewGate(approvalOptionsFromConfig(cfg.Approval), w.policy)
	if cfg.Approval.Smart.Enabled {
		taskName := cfg.Approval.Smart.TaskName
		if taskName == "" {
			// 省钱默认：审批风险分类只是判个危险等级，用便宜的 fast_model 档位，
			// 而不是主对话的贵模型。可通过 [auxiliary] approval 覆盖。
			taskName = llmMgr.AuxiliaryTaskSlot(config.AuxiliaryApproval, "fast_model")
		}
		if judge := authz.NewLLMSmartJudge(llmMgr, taskName); judge != nil {
			w.approvalGate.SetSmartJudge(judge)
		}
	}

	// 1. 平台 IO 管理器 + 适配器策略（对应 get_platform_io_manager）。
	w.platform = platformio.NewManager()
	w.platform.Policy().ApplyConfig(cfg)

	// 2. 提示词模板（对应 prompt_manager.load_prompts）。
	w.prompts = prompt.NewManager()
	if err := w.prompts.LoadPrompts(); err != nil {
		log.Warnf("加载提示词模板失败: %v", err)
	}

	// 3. 插件运行时（对应 get_plugin_runtime_manager；尽早拉起）。
	w.plugins = pluginruntime.NewPluginRuntimeManager(paths.InstanceRoot())
	w.plugins.SetConfigProvider(func() *config.Config { return cfgMgr.Config() })
	if err := w.plugins.LoadState(); err != nil {
		log.Warnf("加载插件状态失败: %v", err)
	}
	if cfg.PluginRuntime.Enabled {
		if err := w.plugins.LoadAll(ctx); err != nil {
			log.Warnf("加载插件失败: %v", err)
		}
	}

	// 4. 事件总线桥接：core 事件 -> 插件运行时（对应 event_bus._bridge_to_ipc_runtime）。
	core.Default.SetIPCBridge(&pluginEventBridge{mgr: w.plugins})

	// 5. MCP 服务（对应 get_mcp_service）。
	w.mcpSvc = mcp.NewService()
	// 信任闸门与 MCP 服务同生命周期：第三方 MCP 工具一律先过闸门。
	w.mcpTrustGate = mcp.NewTrustGate()
	if cfg.MCP.Enable {
		if err := w.mcpSvc.EnsureInitialized(ctx, cfg.MCP, nil); err != nil {
			log.Warnf("MCP 初始化失败: %v", err)
		}
	}

	// 6. 发送服务（对应 send_service：限速、打字延迟、分条、引用）。
	limiter := ratelimit.NewLimiter(10, 1)
	w.sendSvc = sendservice.NewService(&platformIOSender{m: w.platform}, limiter, cfg.ResponsePostProcess.TypingSpeed)

	// 7. 聊天会话管理器（对应 chat_manager.initialize）。
	w.bot = messagereceive.NewChatManager(nil)
	if err := w.bot.Initialize(ctx); err != nil {
		log.Warnf("聊天管理器初始化失败: %v", err)
	}

	// 8. wzai 运行时工厂 + 心流管理器（对应 heartflow_manager）。
	factory := func(sessionID string) (heartflow.Runtime, error) {
		session, ok := w.bot.GetSessionBySessionID(sessionID)
		if !ok {
			return nil, fmt.Errorf("找不到会话 %s", sessionID)
		}
		var agentID uint
		if v, ok := w.sessionAgents.Load(sessionID); ok {
			if id, ok := v.(uint); ok {
				agentID = id
			}
		}
		opts := wzai.RuntimeOptions{
			SessionID:      sessionID,
			AgentID:        agentID,
			Platform:       session.Platform,
			IsGroupChat:    session.IsGroupSession(),
			MaxContextSize: cfg.Chat.MaxContextSize,
			BotNickname:    cfg.Bot.Nickname,
			// 上下文压缩摘要长度上限（对齐 Hermes 的结构化摘要 + 长度封顶）。
			CompactionSummaryMaxChars: cfg.Chat.ContextCompactionSummaryMaxChars,
			// 上下文窗口与输出预留：用于按 token 占用触发压缩（Hermes 对齐）。
			// 没配置 context_length 时为 0，会回退到按消息条数触发。
			ContextLength:   llmMgr.ContextLengthForTask("planner"),
			MaxOutputTokens: llmMgr.MaxOutputTokensForTask("planner"),
			DeferTools:      cfg.Tools.ToolSearch.Defer,
			ToolSearch: &tools.ToolSearchOptions{
				Enabled:            cfg.Tools.ToolSearch.Enabled != "off",
				SearchDefaultLimit: cfg.Tools.ToolSearch.SearchDefaultLimit,
				MaxSearchLimit:     cfg.Tools.ToolSearch.MaxSearchLimit,
				Listing:            cfg.Tools.ToolSearch.Listing,
				ListingMaxTokens:   cfg.Tools.ToolSearch.ListingMaxTokens,
				ThresholdPct:       cfg.Tools.ToolSearch.ThresholdPct,
			},
		}
		rt := wzai.NewRuntime(opts)
		// 注入 per-session 群级模型覆盖与 canonical 身份键。
		if ov, ok := w.modelOverrides.Load(sessionID); ok {
			if o, ok := ov.(llm.ModelOverride); ok {
				cp := o
				rt.SetModelOverride(&cp)
			}
		}
		if canon, ok := w.sessionCanonical.Load(sessionID); ok {
			if s, ok := canon.(string); ok {
				rt.SetCanonicalUserID(s)
			}
		}
		if gc, ok := w.sessionGroupCtx.Load(sessionID); ok {
			if v, ok := gc.(groupContextOverride); ok {
				mem := v.memoryEnabled
				rt.SetGroupContext(v.personality, v.replyStyle, mem)
			}
		}
		if st, ok := w.sandboxTargets.Load(sessionID); ok {
			if target, ok := st.(string); ok {
				rt.SetSandboxTarget(target)
			}
		}
		// 注入 Agent 配置：planner_enabled + planner_sessions 命中时 Planner 请求走外接 ACP Planner。
		rt.SetAgentConfig(cfg.Agent)
		// 转发消息原始组件：先查 Runtime 历史，再按当前 session_id 回查消息库。
		rt.SetForwardMessageLookup(func(ctx context.Context, sessionID, messageID string) (*datamodel.MessageSequence, error) {
			return messageservice.GetRawMessageByID(ctx, messageID, sessionID)
		})
		rt.SetSender(&contractsSender{svc: w.sendSvc})
		if memorySvc != nil {
			rt.SetMemory(memorySvc.Kernel())
		}
		rt.SetLLM(llmMgr)
		// 注入长期记忆召回、笔记与子代理执行器。
		w.applyRuntimeDependencies(rt)
		// 注入权限判定器。
		rt.SetAuthzPolicy(w.policy)
		// 注入命令审批门（命令内容安全判定）。
		if w.approvalGate != nil {
			rt.SetApprover(w.approvalGate)
		}
		// 登记运行时（权限主体更新按 sessionID 查找）。
		w.liveRuntimes.Store(sessionID, rt)
		// 注入电脑沙盒工具（帮我干活的执行端）。
		if w.computerSvc != nil {
			rt.SetComputerTools(w.computerToolMapRaw())
			// 上下文压缩后重置沙盒的「读去重」记账 ✓ ——
			// 压缩会把先前读到的正文挤出上下文 ✓，
			// 此时若还回「文件没变 ⇒ 只需回摘要」，
			// 模型会去引用**它已经看不到**的内容 ✗。
			rt.SetReadTrackingReset(w.computerSvc.ResetReadTracking)
		}
		// 注入外接 Agent 工具（agent_talk / agent_status / agent_chats /
		// agent_recent）。
		//
		// ⚠️ 以前**没有这一步** ✗✗ ⇒ 外接 Agent 的工具对模型完全不可见 ✗
		// （`internal/agent` 的 `RegisterTools` 只在测试里被调用 ✓）。
		if w.agentSvc != nil {
			rt.SetAgentTools(w.agentToolMapRaw())
		}
		// 注入主动触发器（AI 自主定任务）。
		rt.SetTriggerTools(w.triggerSvc, sessionID)
		// 注入 MCP 工具桥接（第三方 MCP 服务器提供的工具）。
		//
		// 在会话创建时注入一次：工具清单是会话级快照，每轮重建会击穿
		// prompt 缓存（见 internal/wzai/mcp_bridge.go）。
		if w.mcpSvc != nil {
			bridge := wzai.NewMCPBridge(
				mcp.NewProvider(w.mcpSvc),
				w.mcpTrustGate,
				sessionID,
			)
			// 把**命令审批门**接成 MCP 工具的人工授权入口 ——
			// 复用同一条通道，操作员在已经在用的 WebUI 审批页里就能批 ✓。
			// 不接的话，破坏性 MCP 工具会被**永久拒绝**（fail closed 但没人能开门）。
			if w.approvalGate != nil {
				bridge.SetApprover(w.approvalGate)
			}
			rt.SetMCPBridge(bridge)
		}
		return &wzaiRuntimeAdapter{rt: rt}, nil
	}
	w.heartflow = heartflow.NewHeartflowManager(factory, allowAllPolicy{})

	// 9. 记忆自动化（对应 memory_automation_service.start）。
	if memorySvc != nil {
		mf := memoryflow.NewMemoryAutomation(&memoryFlowKernel{kernel: memorySvc.Kernel()})
		// 聊天摘要不再是空触发：读取触发窗口、渲染增量提示词并用 memory 档位生成正文。
		mf.SetSummaryGenerator(newChatSummaryGenerator(w.llm, w.prompts, cfg.Bot.Nickname))
		mf.Start(ctx)
		w.memoryFlow = mf
	}

	// 10. 过滤词检查器（对应 message_receive.ban_words/ban_msgs_regex）。
	banFilter, err := chatutils.NewBanFilter(cfg.MessageReceive)
	if err != nil {
		return nil, fmt.Errorf("构建过滤词检查器失败: %w", err)
	}

	// 11. 机器人自身识别（对应 botaccount）。
	botAccount := botaccount.NewService(cfg)

	// 12. 图片管理器（对应 image_manager；VLM 描述走 vlm 任务）。
	vlmPrompt := ""
	if p, err := w.prompts.GetPrompt("image_description"); err == nil && p != nil {
		if rendered, rerr := w.prompts.Render(p); rerr == nil {
			vlmPrompt = rendered
		}
	}
	w.imageMgr = imagesystem.NewImageManager(newVLMClient(llmMgr), newVLMConfigProvider(llmMgr), vlmPrompt)

	// 13. 聊天机器人流水线（对应 chat_bot）。
	w.receiver = heartflow.NewHeartFCMessageReceiver(w.heartflow)
	chatBot := messagereceive.NewChatBot(messagereceive.ChatBotDeps{
		ChatManager: w.bot,
		MessageProcessor: messagereceive.NewMessageProcessor(
			&imageDescProvider{mgr: w.imageMgr},
			&emojiDescProvider{mgr: emojiMgr},
			nil,
			&dbReplyResolver{gdb: gdb},
			botAccount.IsBotSelf,
			cfg.Bot.Nickname,
		),
		MessageStore:    &dbMessageStore{gdb: gdb},
		MemoryFlow:      &memoryFlowHook{flow: w.memoryFlow},
		FileIngest:      &fileIngestHook{svc: w.filesSvc},
		PersonRegistry:  &personRegistrar{},
		CommandExecutor: &pluginCommandExecutor{mgr: w.plugins},
		ClearContext:    &clearContextHandler{hm: w.heartflow},
		RouteResolver:   messagereceive.DefaultRouteResolver{},
		BanChecker:      banFilter.Check,
		EventBus:        core.Default,
	})

	w.chat = chatBot

	// 14. 平台入站 -> 聊天机器人 -> 心流（对应 app.register_message_handler(chat_bot.message_process)）。
	w.platform.SetInboundHandler(func(ctx context.Context, msg *datamodel.SessionMessage) {
		w.dispatchInbound(ctx, msg)
	})

	// 15. 联网搜索服务。
	w.webSearch = websearch.NewService(websearch.RuntimeConfig{
		Enabled:      true,
		Search:       "duckduckgo",
		Fetch:        "duckduckgo",
		PreviewChars: 800,
		Services: map[string]websearch.ServiceConfig{
			"duckduckgo": {Adapter: "duckduckgo"},
		},
	})

	return w, nil
}

// updateRuntimePrincipal 刷新指定会话运行时的主体身份（含 Agent 作用域）。
func (w *wiring) updateRuntimePrincipal(sessionID, platform, userID string, isLocal bool, agentID uint) {
	if v, ok := w.liveRuntimes.Load(sessionID); ok {
		if rt, ok := v.(*wzai.Runtime); ok && rt != nil {
			if agentID == 0 {
				rt.UpdatePrincipal(platform, userID, sessionID, isLocal)
			} else {
				rt.UpdatePrincipalForAgent(platform, userID, sessionID, isLocal, agentID)
			}
		}
	}
}

// applyToolLevelConfig 把 TOML 的 security.tool_levels 应用到权限策略。
//
// 放在 app 层是因为键值是 TOML string，工具级别类型在 authz 包；
// Policy.ApplyToolLevels 负责撤销上一轮配置覆盖。
func applyToolLevelConfig(policy *authz.Policy, levels map[string]string) {
	if policy == nil {
		return
	}
	parsed := make(map[string]authz.ToolLevel, len(levels))
	for tool, raw := range levels {
		tool = strings.TrimSpace(tool)
		if tool == "" {
			continue
		}
		parsed[tool] = authz.ParseToolLevel(raw)
	}
	policy.ApplyToolLevels(parsed)
}

// computerToolMapRaw 返回电脑沙盒工具表，元素类型为 contracts.Tool。
func (w *wiring) computerToolMapRaw() map[string]contracts.Tool {
	if w.computerSvc == nil {
		return nil
	}
	reg := &simpleToolRegistry{}
	if err := w.computerSvc.RegisterTools(reg); err != nil {
		w.log.Warnf("注册电脑工具失败: %v", err)
		return nil
	}
	out := make(map[string]contracts.Tool, len(reg.tools))
	for name, tool := range reg.tools {
		out[name] = tool
	}
	return out
}

// agentToolMapRaw 返回外接 Agent 工具表，元素类型为 contracts.Tool。
//
// ⚠️ 这条路径以前**不存在** ✗✗ ⇒ 外接 Agent 的工具对模型完全不可见 ✗。
func (w *wiring) agentToolMapRaw() map[string]contracts.Tool {
	if w.agentSvc == nil {
		return nil
	}
	reg := &simpleToolRegistry{}
	if err := w.agentSvc.Provider().RegisterTools(reg); err != nil {
		w.log.Warnf("注册外接 Agent 工具失败: %v", err)
		return nil
	}
	out := make(map[string]contracts.Tool, len(reg.tools))
	for name, tool := range reg.tools {
		out[name] = tool
	}
	return out
}

// contractsTool 是工具最小接口（与 wzai.contractsTool 等价）。
type contractsTool = contracts.Tool

// simpleToolRegistry 是 contracts.ToolRegistry 的最小实现。
type simpleToolRegistry struct {
	mu    sync.Mutex
	tools map[string]contracts.Tool
}

// Register 注册工具。
//
// ⚠️ **同名即拒绝**（对应 Hermes `tools/registry.py:764-799` 的影子拒绝 ✓）：
// 原实现是 `r.tools[tool.Name()] = tool` —— **静默覆盖** ✗，
// 而我们的授权是**按名字**判的（`authz.Policy.ToolLevelOf(name)`）⇒
// 静默覆盖 = **把 A 的权限级别套到 B 的实现上** ✗
// （一个叫 `reply` 的插件工具会继承内置 `reply` 的开放级别 = 越权 ✗），
// 而且模型只认名字、宿主却以为调的是另一个实现，**日志上一声不吭** ✗。
//
// 要覆盖请**显式**做：先 `Unregister` 再 `Register` ✓。
func (r *simpleToolRegistry) Register(tool contracts.Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = map[string]contracts.Tool{}
	}
	name := tool.Name()
	if _, exists := r.tools[name]; exists {
		return fmt.Errorf("工具 %s 已注册：拒绝同名覆盖（请先 Unregister 再注册）", name)
	}
	r.tools[name] = tool
	return nil
}

// Unregister 移除工具。
func (r *simpleToolRegistry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
}

// Get 查找工具。
func (r *simpleToolRegistry) Get(name string) (contracts.Tool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tools[name]
	return t, ok
}

// List 列出全部工具。
func (r *simpleToolRegistry) List() []contracts.Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]contracts.Tool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	return out
}

var _ contracts.ToolRegistry = (*simpleToolRegistry)(nil)

// pluginsStop / heartflowStop / platformStop 是生命周期入口。
func (w *wiring) pluginsStop(ctx context.Context) error   { return w.plugins.StopAll(ctx) }
func (w *wiring) heartflowStop(ctx context.Context) error { return w.heartflow.Shutdown(ctx) }
func (w *wiring) platformStop(ctx context.Context) error  { return w.platform.Stop(ctx) }
func (w *wiring) mcpStop(ctx context.Context) error       { return w.mcpSvc.Close() }

// attachLegacyServer 按 bot_config 的 [maim_message] 挂载 WebSocket 服务端驱动，
// 让外部适配器反向连接 Bot。
//
// 对应 Python：src/common/message_server/api.get_global_api()（MessageServer 以
// ws_server_host / ws_server_port / auth_token 建服务）+ main.py 的
// _register_message_handlers；入站分发复用 platformio.Manager.SetInboundHandler，
// message_id_echo 复用 ChatBot.EchoMessageProcess（Python register_custom_message_handler）。
//
// 返回已启动的驱动（cfg.Enabled 为 false 时返回 nil，Python 侧同样跳过旧链服务）。
func (w *wiring) attachLegacyServer(ctx context.Context, cfg *config.Config) (*drivers.LegacyServerDriver, error) {
	if cfg == nil || !cfg.MaimMessage.Enabled {
		w.log.Info("maim_message 已关闭，跳过旧版 WS 服务端启动")
		return nil, nil
	}

	platform := firstConfigPlatform(cfg)
	if platform == "" {
		return nil, errors.New("maim_message.enabled 为真但 bot.platform 为空，无法确定服务端路由平台")
	}

	driver := drivers.NewLegacyServerDriver(drivers.LegacyServerConfig{
		Host:      cfg.MaimMessage.WSServerHost,
		Port:      cfg.MaimMessage.WSServerPort,
		Tokens:    cfg.MaimMessage.AuthToken,
		Platform:  platform,
		AccountID: cfg.Bot.QQAccount,
	})

	// 入站信封 → platformio.Manager.AcceptInbound（去重 + 分发）。
	driver.OnEnvelope = func(ctx context.Context, envelope *platformio.InboundMessageEnvelope) {
		w.platform.AcceptInbound(ctx, envelope)
	}
	driver.OnEcho = func(ctx context.Context, payload map[string]any) {
		if w.chat != nil {
			w.chat.EchoMessageProcess(ctx, payload)
		}
	}
	// 出站按会话所属平台选择连接（session_id 不可逆，用接线层的映射）。
	driver.PlatformResolver = func(sessionID string) string {
		platform, _, _ := w.routeForSession(sessionID)
		return platform
	}
	// 一个 WS 服务可以同时接多个平台的适配器：连接建立时按平台补绑发送路由，
	// 否则非 bot.platform 的会话找不到出站驱动（RouteKey.ResolutionOrder
	// 会从“平台+账号”回退到“仅平台”，因此这里绑最宽的平台键）。
	// 对应 Python：uni_message_sender 按 platform 直接查 platform_websockets。
	driverID := driver.Descriptor().DriverID
	driver.OnConnect = func(_, platform string) {
		if platform == "" {
			return
		}
		key := platformio.MustRouteKey(platform, "", "")
		w.platform.SendRoutes().Bind(platformio.RouteBinding{
			RouteKey: key, DriverID: driverID, DriverKind: platformio.DriverKindLegacy,
		})
		w.platform.ReceiveRoutes().Bind(platformio.RouteBinding{
			RouteKey: key, DriverID: driverID, DriverKind: platformio.DriverKindLegacy,
		})
	}

	if err := w.platform.RegisterDriver(ctx, driver); err != nil {
		return nil, fmt.Errorf("注册适配器服务端驱动失败: %w", err)
	}
	// Manager 只有在 Start 之后才会拉起新注册驱动，这里显式启动（幂等）。
	if err := driver.Start(ctx); err != nil {
		w.platform.UnregisterDriver(ctx, driver.Descriptor().DriverID)
		return nil, err
	}
	w.log.Infof("适配器服务端已接管 %s 平台 (platform=%s)", driver.Addr(), platform)
	return driver, nil
}

// firstConfigPlatform 取 bot_config 里声明的第一个平台名（旧链只有单一 WS 服务，
// 平台名用于路由与默认归属）。
func firstConfigPlatform(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	if name := strings.ToLower(strings.TrimSpace(cfg.Bot.Platform)); name != "" {
		return name
	}
	for _, name := range cfg.Bot.Platforms {
		if trimmed := strings.ToLower(strings.TrimSpace(name)); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// scheduleTasks 注册周期任务（对应 MainSystem.schedule_tasks 的清理类任务）。
func (w *wiring) scheduleTasks(ctx context.Context, mgr *async.Manager, cfg *config.Config) {
	// 图片缓存清理（对应 periodic_image_cache_cleanup）。
	if cfg.Visual.ImageCacheCleanup.Enabled {
		interval := time.Duration(cfg.Visual.ImageCacheCleanup.CheckIntervalHours * float64(time.Hour))
		mgr.Add(ctx, async.FuncTask{
			TaskName: "image_cache_cleanup",
			Every:    interval,
			Fn: func(ctx context.Context) error {
				result := imagesystem.RunImageCacheCleanup(ctx, cfg.Visual.ImageCacheCleanup)
				if result.Changed() {
					w.log.Infof("图片缓存清理完成: %+v", result)
				}
				return nil
			},
		})
	}
	// 表情缓存清理（对应 periodic_emoji_cache_cleanup）。
	if cfg.Emoji.CacheCleanup.Enabled {
		interval := time.Duration(cfg.Emoji.CacheCleanup.CheckIntervalHours * float64(time.Hour))
		mgr.Add(ctx, async.FuncTask{
			TaskName: "emoji_cache_cleanup",
			Every:    interval,
			Fn: func(ctx context.Context) error {
				_, err := emoji.RunCacheCleanup(ctx, cfg.Emoji.CacheCleanup, paths.Data("emojis"))
				return err
			},
		})
	}
	// 文件清理（对应 periodic_file_cleanup）。
	mgr.Add(ctx, async.FuncTask{
		TaskName: "file_cleanup",
		Every:    time.Hour,
		Fn: func(ctx context.Context) error {
			_, err := w.filesSvc.Cleanup(ctx, false)
			return err
		},
	})
}

// approvalOptionsFromConfig 把 [approval] 配置转换为审批门参数。
func approvalOptionsFromConfig(cfg config.ApprovalConfig) authz.ApprovalOptions {
	opts := authz.DefaultApprovalOptions()
	opts.Mode = authz.ParseApprovalMode(cfg.Mode)
	opts.BreakerThreshold = cfg.BreakerThreshold
	if cfg.BreakerCooldownSeconds > 0 {
		opts.BreakerCooldown = time.Duration(cfg.BreakerCooldownSeconds) * time.Second
	}
	opts.AutoApproveSafe = cfg.AutoApproveSafe
	opts.AskWait = time.Duration(cfg.AskWaitSeconds) * time.Second
	// 用户级「永禁」规则（对应 Hermes approvals.deny）。
	// 为空（默认）= 行为完全不变 ✓。
	if len(cfg.Deny) > 0 {
		opts.DenyRules = append([]string(nil), cfg.Deny...)
	}
	return opts
}

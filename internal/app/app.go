// Package app 组装 wzai 全部子系统并管理生命周期。
//
// 对应 Python：src/main.py（MainSystem）与 src/runtime.py（启动/优雅关停）。
// 初始化顺序遵循 src/main.py MainSystem._init_components：
//
//	配置 → 日志 → 数据库 → LLM → 表情 → 文件 → 插件运行时 → 记忆内核
//	→ 平台 IO + 聊天流水线 + 心流 → 电脑/Agent/桌宠 → WebUI → 遥测
//	→ ON_START 事件 → 周期任务
//
// 关停顺序遵循 src/runtime.py graceful_shutdown：先 ON_STOP，
// 再按依赖逆序停止（心流 → 聊天 → 插件 → 记忆 → 服务 → 数据库）。
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/agent"
	"github.com/maibot/maibot/internal/common/async"
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/computer"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/core"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/desktoppet"
	"github.com/maibot/maibot/internal/emoji"
	"github.com/maibot/maibot/internal/files"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/memory"
	"github.com/maibot/maibot/internal/paths"
	"github.com/maibot/maibot/internal/services/imagemaintenance"
	"github.com/maibot/maibot/internal/services/llmservice"
	"github.com/maibot/maibot/internal/services/statistics"
	"github.com/maibot/maibot/internal/services/toolcleanup"
	"github.com/maibot/maibot/internal/telemetry"
	"github.com/maibot/maibot/internal/webui"
)

// Version 是当前 Go 版本号，与 Python 版主版本对齐。
const Version = "1.3.19-go"

// ErrRestartRequested 表示收到重启请求（对应 Python 版退出码 42）。
var ErrRestartRequested = errors.New("restart requested")

// System 是组装后的 wzai 主系统。
type System struct {
	mu        sync.Mutex
	cfg       *config.Manager
	log       *logger.Logger
	startTime time.Time
	restart   bool

	periodics *async.Manager
	services  []namedService
	cancel    context.CancelFunc
	ctx       context.Context

	// console / consoleOverrides 允许测试注入终端读写端（对应 ConsoleDeps.In/Out）。
	console          *Console
	consoleOverrides *ConsoleOverrides
	// embedOpts 是嵌入模式选项（由 pkg/agent 使用；零值保持 CLI 行为）。
	embedOpts EmbedOptions
	// stdinProbe 覆盖终端可交互判定（测试用）。
	stdinProbe func() bool

	// 组件句柄（供 WebUI / 测试 / cmd 访问）。
	DB        *gorm.DB
	LLM       *llm.Manager
	Stats     *statistics.Service
	MemorySvc *memory.Service
	EmojiMgr  *emoji.Manager
	Files     *files.Service
	Computer  *computer.Service
	Agent     *agent.Service
	Pet       *desktoppet.Service
	WebUI     *webui.Server
	Wiring    *wiring
	Console   *Console
	EventBus  *core.EventBus

	// startupMaintenance 与 imageMaintenance 可由测试注入；nil 时使用生产实现。
	startupMaintenance func(ctx context.Context) error
	imageMaintenance   func(ctx context.Context) error
}

// ConsoleOverrides 是终端控制台的读写端与钩子注入（测试或嵌入场景使用，
// 对应 Python 版把 BotConsole 直接跑在真终端上的形态）。
type ConsoleOverrides struct {
	// In 覆盖 stdin（nil 时使用 os.Stdin）。
	In io.Reader
	// Out 覆盖 stdout（nil 时使用 os.Stdout）。
	Out io.Writer
	// ErrOut 覆盖 stderr（nil 时使用 Out）。
	ErrOut io.Writer
	// SkipBanner 为真时不打印横幅。
	SkipBanner bool
	// Dispatch 覆盖指令链（测试注入；nil 时使用 wiring.consoleDispatch）。
	Dispatch func(ctx context.Context, msg *datamodel.SessionMessage) error
	// Deliver 覆盖消息链（测试注入；nil 时使用 wiring.consoleDeliver）。
	Deliver func(ctx context.Context, msg *datamodel.SessionMessage) error
}

// SetConsoleOverrides 注入终端读写端，必须在 Initialize 之前调用。
func (s *System) SetConsoleOverrides(overrides *ConsoleOverrides) {
	s.mu.Lock()
	s.consoleOverrides = overrides
	s.mu.Unlock()
}

// ConsoleInstance 返回已启动的控制台（未启用时为 nil）。
func (s *System) ConsoleInstance() *Console {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.console
}

// namedService 是带名字的生命周期组件。
type namedService interface {
	Name() string
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

type namedAdapter struct {
	name  string
	start func(ctx context.Context) error
	stop  func(ctx context.Context) error
}

func (n namedAdapter) Name() string                    { return n.name }
func (n namedAdapter) Start(ctx context.Context) error { return n.start(ctx) }
func (n namedAdapter) Stop(ctx context.Context) error  { return n.stop(ctx) }

// New 创建主系统（不启动）。
func New() *System {
	return &System{
		log:       logger.Get("main"),
		startTime: time.Now(),
		periodics: async.NewManager(),
		EventBus:  core.Default,
	}
}

func (s *System) register(name string, start, stop func(ctx context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.services = append(s.services, namedAdapter{name: name, start: start, stop: stop})
}

// startServices 按注册顺序启动已注册的服务。
//
// 失败时逆序回滚已经启动的服务，避免留下半启动状态
// （半启动的系统比启动失败更糟：驱动连着、数据库开着，却没人管）。
func (s *System) startServices(ctx context.Context) error {
	s.mu.Lock()
	svcs := make([]namedService, len(s.services))
	copy(svcs, s.services)
	s.mu.Unlock()

	started := make([]namedService, 0, len(svcs))
	for _, svc := range svcs {
		if err := svc.Start(ctx); err != nil {
			for i := len(started) - 1; i >= 0; i-- {
				stepCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				_ = started[i].Stop(stepCtx)
				cancel()
			}
			return fmt.Errorf("启动 %s 失败: %w", svc.Name(), err)
		}
		started = append(started, svc)
	}
	return nil
}

// Initialize 执行初始化链路。
func (s *System) Initialize(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.ctx = runCtx

	// 1. 配置。
	cfgMgr := config.NewManager()
	cfg, err := cfgMgr.Load()
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}
	s.cfg = cfgMgr

	// 2. 日志级别来自配置。
	if err := logger.Initialize(logger.Options{
		ConsoleLevel: logger.ParseLevel(cfg.Log.ConsoleLogLevel),
		FileLevel:    logger.ParseLevel(cfg.Log.FileLogLevel),
		MaxBytes:     cfg.Log.LogFileMaxBytes,
		BackupCount:  cfg.Log.MaxLogFiles,
		Color:        cfg.Log.ColorText != "none",
	}); err != nil {
		return fmt.Errorf("初始化日志失败: %w", err)
	}
	s.log.Infof("wzai %s 启动中 (实例目录: %s)", Version, paths.InstanceRoot())

	// 3. 数据库（对应 initialize_database）。
	// 配置已在前面加载完毕，这里按 [database] 段选择 SQLite / PostgreSQL。
	if err := db.Configure(db.OptionsFromConfig(cfg.Database)); err != nil {
		return fmt.Errorf("初始化数据库配置失败: %w", err)
	}
	gdb, err := db.Open()
	if err != nil {
		return fmt.Errorf("初始化数据库失败: %w", err)
	}
	s.DB = gdb

	// 3.0 数据库启动维护（对应 main.py initialize 的 startup.database_maintenance）。
	//
	// VACUUM 是组件启动前的数据库收尾；失败说明库还没收尾干净，
	// 不能继续带着半完成维护状态进入聊天链路。该函数幂等且可取消。
	if err := s.runStartupMaintenance(runCtx); err != nil {
		return fmt.Errorf("启动数据库维护失败: %w", err)
	}

	// 4. LLM 管理器与用量记录。
	modelCfg := cfgMgr.ModelConfig()
	if modelCfg == nil {
		return errors.New("模型配置未加载")
	}
	s.LLM = llm.NewManager(modelCfg)
	llmservice.RegisterUsageRecorder(s.LLM)

	// 5. 统计服务。
	s.Stats = statistics.NewService()

	// 6. 表情管理器。
	s.EmojiMgr = emoji.NewManager(&cfg.Emoji, paths.Data("emojis"))
	if err := s.EmojiMgr.LoadFromDB(runCtx); err != nil {
		s.log.Warnf("表情加载失败（继续启动）: %v", err)
	}

	// 7. 文件服务。
	fileSvc, err := files.New(cfg.Files)
	if err != nil {
		return fmt.Errorf("初始化文件服务失败: %w", err)
	}
	s.Files = fileSvc
	s.register("files", func(ctx context.Context) error { fileSvc.Start(ctx); return nil },
		func(ctx context.Context) error { fileSvc.Stop(ctx); return nil })

	// 8. 记忆内核（A_Memorix）。
	if cfg.AMemorix.Plugin.Enabled {
		kernel, err := memory.Open(cfg.AMemorix, s.LLM)
		if err != nil {
			return fmt.Errorf("初始化记忆内核失败: %w", err)
		}
		s.MemorySvc = memory.NewService(kernel, cfg.AMemorix)
		s.register("memory", s.MemorySvc.Start, s.MemorySvc.Stop)
	} else {
		s.log.Info("A_Memorix 插件已禁用，跳过记忆内核初始化")
	}

	// 9. 平台 IO + 插件运行时 + 心流 + 聊天流水线。
	w, err := buildWiring(runCtx, cfgMgr, gdb, s.EmojiMgr, s.MemorySvc, s.LLM, fileSvc, s.embedOpts.AgentID)
	if err != nil {
		return fmt.Errorf("组装消息链路失败: %w", err)
	}
	s.Wiring = w

	// 9.0 嵌入模式注入的外部驱动（wzai 等宿主框架的协议端）。
	// 在平台 IO 启动前注册，使其收发路由与原生驱动一致。
	for _, driver := range s.embedOpts.Drivers {
		if driver == nil {
			continue
		}
		if err := w.platform.RegisterDriver(runCtx, driver); err != nil {
			s.log.Warnf("注册外部驱动 %s 失败: %v", driver.Descriptor().DriverID, err)
		}
	}
	// session_id 是 MD5 摘要不可逆，由接线层提供反查（对应 Python 直接携带 route_key）。
	w.platform.SetSessionRouteResolver(w.routeForSession)
	s.register("plugins", noopStart, w.pluginsStop)
	s.register("heartflow", noopStart, w.heartflowStop)
	s.register("platformio", w.platform.Start, w.platform.Stop)
	s.register("mcp", noopStart, w.mcpStop)

	// 9.1 maim_message 旧链 WebSocket 服务端（Bot 托管，适配器反向连接）。
	// 对应 Python：main.py schedule_tasks 的 self.app.run() + self.server.run()。
	// 嵌入模式下由宿主框架负责协议端，默认跳过，避免端口冲突。
	if !s.embedOpts.DisableLegacyServer {
		serverDriver, err := w.attachLegacyServer(runCtx, cfg)
		if err != nil {
			s.log.Warnf("适配器服务端启动失败: %v", err)
		}
		if serverDriver != nil {
			s.register("legacy_server", noopStart, func(ctx context.Context) error {
				return serverDriver.Stop(ctx)
			})
		}
	}

	// 10. 电脑沙盒 / 外接 Agent / 桌宠。
	//
	// ⚠️ **不要再 new 一个沙盒** ✗ —— 沙盒实例由 wiring 创建并**已经在用**
	// （工具注册走的是 `w.computerSvc` ✓），这里另建一个会造成两个问题：
	// ①**起两个沙盒** ✗（两个进程盯同一个工作目录 + 两份状态文件 ✗）；
	// ②关停时 Stop 的是**那个没人用的副本** ⇒
	// **真正在用的那个永远不会被关停** ✗（进程 / 监听器留在后台 ✗）。
	// ⇒ 这里只**接管引用** ✓（关停路径就能停到真正在用的那个 ✓）。
	s.Computer = w.computerSvc
	if s.Computer != nil {
		s.Computer.ProtectedPaths = cfg.Computer.ProtectedPaths
		s.Computer.UnprotectedPaths = cfg.Computer.UnprotectedPaths
	}
	// ⚠️ **不要**再 Start —— wiring 里已经 Start 过了 ✓（重复 Start 会起第二个进程 ✗）。
	//
	// ⚠️ 外接 Agent（ACP）服务**由 wiring 创建并持有** ✓ ——
	// 以前这里 `agent.New(cfg.Agent)` **另建了一个** ✗：
	// ①wiring 拿不到它 ⇒ **它的工具没法注入模型的工具清单** ✗✗
	//   （`internal/agent` 的 `RegisterTools` 只在测试里被调用 ⇒
	//   外接 Agent 对模型而言完全不存在 ✗）；
	// ②关停时 Stop 的是**这个副本** ⇒ wiring 持有的那个永远不被关停 ✗。
	// ⇒ 这里只**接管引用** ✓（与电脑沙盒同一处理 ✓）。
	s.Agent = w.agentSvc
	if s.Agent != nil {
		// ACP 外部客户端的权限请求走**同一套**命令审批门（不另造通道 ✓）。
		// 无人应答 ⇒ **失败关闭** ✓ —— 不给外部程序默认放行 ✓。
		// （连接侧是运行期解析闸门 ✓ ⇒ 这行放在 Start 前后都生效 ✓。）
		if gate := s.Approval(); gate != nil {
			s.Agent.SetPermissionApprover(gate)
		}
		if err := s.Agent.Start(runCtx); err != nil {
			s.log.Warnf("外接 Agent 启动失败: %v", err)
		}
	}
	s.Pet = desktoppet.New(cfg.DesktopPet)
	if s.Pet.Enabled() {
		if err := s.Pet.Start(runCtx); err != nil {
			s.log.Warnf("桌宠服务启动失败: %v", err)
		}
	}

	// 11. WebUI。
	if cfg.WebUI.Enabled && !s.embedOpts.DisableWebUI {
		s.WebUI = w.newWebUIServer(s.startTime, s.MemorySvc, s.EmojiMgr)
		// Server.Start 会阻塞到 ctx 取消：独立运行时阻塞到退出没问题；
		// 嵌入宿主（wzai Bot / human 插件）里必须后台运行，否则 Initialize 永不返回，
		// human 插件无法完成注册与启动。
		if s.embedOpts.DisableConsole {
			go func() {
				if err := s.WebUI.Start(runCtx); err != nil && runCtx.Err() == nil {
					s.log.Warnf("WebUI 运行异常: %v", err)
				}
			}()
		} else if err := s.WebUI.Start(runCtx); err != nil {
			return fmt.Errorf("启动 WebUI 失败: %w", err)
		}
		s.register("webui", noopStart, s.WebUI.Stop)
	}

	// 12. 遥测（可选）。
	if cfg.Telemetry.Enable {
		tel := telemetry.New(cfg.Telemetry, telemetry.Deps{
			MessageCounter: func() int64 { return countRows(gdb, "mai_messages") },
			SessionCounter: func() int64 { return countRows(gdb, "chat_sessions") },
			Version:        Version,
		})
		s.register("telemetry", func(ctx context.Context) error { tel.Start(ctx); return nil },
			func(ctx context.Context) error { tel.Stop(ctx); return nil })
	}

	// 13. 启动已注册的服务。
	//
	// register() 记录了每个服务的 start/stop 回调，但**启动回调以前从来没有被调用过**。
	// 后果是连锁的：
	//   - 平台 IO 从未启动 → 注册进来的驱动**一个都没跑**；
	//   - 记忆服务从未启动 → 自动保存 / WAL checkpoint 后台协程从未运行；
	//   - 记忆服务 Stop 时因为「没运行过」直接早退 → SQLite 句柄**永远不关**
	//     （Windows 上文件被占用，实例目录删不掉，WAL 也不会 checkpoint）。
	//
	// 这里按注册顺序启动；任一服务启动失败则回滚已启动的服务并返回错误。
	if err := s.startServices(runCtx); err != nil {
		return err
	}

	// 14. ON_START 事件。
	if _, _, err := s.EventBus.Emit(runCtx, core.EventOnStart, nil); err != nil {
		s.log.Warnf("ON_START 事件执行异常: %v", err)
	}

	// 15. 配置热重载回调（对应 config_manager 回调注册）。
	cfgMgr.OnReload(func(newCfg *config.Config) {
		w.platform.Policy().ApplyConfig(newCfg)
		w.plugins.HandleMainConfigReload(pluginruntimeScopeBot)
		// 权限级别热重载：上一轮配置覆盖整体撤销，再应用新配置。
		applyToolLevelConfig(w.policy, newCfg.Security.ToolLevels)
	})
	cfgMgr.OnModelReload(func(newModelCfg *config.ModelConfig) {
		if s.LLM != nil && newModelCfg != nil {
			s.LLM.Reload(newModelCfg)
		}
	})

	// 15. 配置文件监视（对应 config_manager.start_file_watcher）。
	if err := cfgMgr.Watch(runCtx); err != nil {
		s.log.Warnf("配置文件监视器启动失败: %v", err)
	}

	// 16. 终端管理控制台（对应 debug.enable_console_input + sys.stdin.isatty()）。
	// 嵌入模式下宿主框架拥有 stdin，默认不启动控制台。
	if !s.embedOpts.DisableConsole {
		s.mu.Lock()
		overrides := s.consoleOverrides
		s.mu.Unlock()
		s.startConsole(runCtx, cfg, w, overrides)
	}

	s.log.Infof("初始化完成，耗时 %s", time.Since(s.startTime))
	return nil
}

// ReloadModelConfig 重新读取 model_config.toml 并热重载 LLM 管理器。
func (s *System) ReloadModelConfig() error {
	if s == nil || s.cfg == nil {
		return errors.New("配置管理器未就绪")
	}
	modelCfg, err := s.cfg.ReloadModelConfig()
	if err != nil {
		return err
	}
	if s.LLM != nil && modelCfg != nil {
		s.LLM.Reload(modelCfg)
	}
	return nil
}

// runStartupMaintenance 执行启动早期的数据库维护，测试可注入。
func (s *System) runStartupMaintenance(ctx context.Context) error {
	runner := s.startupMaintenance
	if runner == nil {
		runner = func(ctx context.Context) error {
			_, err := toolcleanup.RunStartupVacuumIfNeeded(ctx)
			return err
		}
	}
	if err := runner(ctx); err != nil {
		return fmt.Errorf("startup maintenance failed: %w", err)
	}
	return nil
}

// runImageMaintenance 执行图片路径规整的一次性后台任务，测试可注入。
func (s *System) runImageMaintenance(ctx context.Context) error {
	runner := s.imageMaintenance
	if runner == nil {
		runner = imagemaintenance.RunIfNeeded
	}
	if err := runner(ctx); err != nil {
		// async.Manager 会记录该错误；这里不再吞掉或改成 nil。
		return fmt.Errorf("image path maintenance failed: %w", err)
	}
	return nil
}

// ScheduleTasks 启动周期任务（对应 MainSystem.schedule_tasks）。
func (s *System) ScheduleTasks(ctx context.Context) {
	cfg := s.cfg.Config()

	// 在线时长记录（对应 OnlineTimeRecordTask）。
	s.periodics.Add(ctx, async.FuncTask{
		TaskName: "online_time_record",
		Every:    time.Minute,
		Fn:       func(ctx context.Context) error { return recordOnlineTime(ctx, s.DB, time.Minute) },
	})

	// 会话兜底保存（对应 regularly_save_sessions）。
	s.periodics.Add(ctx, async.FuncTask{
		TaskName: "chat_session_save",
		Every:    10 * time.Minute,
		Fn:       func(ctx context.Context) error { return saveChatSessions(ctx, s.DB) },
	})

	// 统计小时聚合（对应 StatisticsAggregationTask）。
	s.periodics.Add(ctx, async.FuncTask{
		TaskName: "statistics_aggregation",
		Every:    5 * time.Minute,
		Fn: func(ctx context.Context) error {
			return statistics.NewAggregationService().Refresh(ctx)
		},
	})

	// 图片路径规整是批量后台任务（对应 Python schedule_tasks 的
	// run_image_path_maintenance_background）：不阻塞聊天启动，
	// 但失败会进入任务日志，不静默；批量循环响应 ctx 取消。
	s.periodics.Add(ctx, async.FuncTask{
		TaskName: "image_storage_path_normalization",
		Fn:       s.runImageMaintenance,
	})

	// 清理类任务由 wiring 统一注册。
	if s.Wiring != nil {
		s.Wiring.scheduleTasks(ctx, s.periodics, cfg)
		// 智能学习循环（表达方式 + 黑话）。
		// 启动表达方式 + 黑话学习循环。
		loop := newLearningLoop(s.DB, s.LLM, s.Wiring.prompts, s.cfg)
		loop.accounts = s.Wiring.accountsSvc
		loop.agentID = s.Wiring.activeAgentID
		loop.ScheduleLearning(ctx, s.periodics)
	}
}

// Run 阻塞运行直到收到退出信号。
func (s *System) Run(ctx context.Context) error {
	if err := s.Initialize(ctx); err != nil {
		return err
	}
	s.ScheduleTasks(s.ctx)

	quit := make(chan os.Signal, 2)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	select {
	case <-s.ctx.Done():
	case sig := <-quit:
		s.log.Infof("收到信号 %s，开始优雅关停", sig)
	}

	shutdownErr := s.Shutdown(context.Background())
	if s.RestartRequested() {
		return ErrRestartRequested
	}
	if shutdownErr != nil {
		return shutdownErr
	}
	return nil
}

// RequestRestart 请求重启（对应退出码 42）。
func (s *System) RequestRestart() {
	s.mu.Lock()
	s.restart = true
	s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

// RestartRequested 返回是否请求了重启。
func (s *System) RestartRequested() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restart
}

// Shutdown 按依赖逆序优雅关停。
func (s *System) Shutdown(ctx context.Context) error {
	s.log.Info("开始优雅关停")
	failed := false

	// ON_STOP 事件。
	if s.EventBus != nil {
		if _, _, err := s.EventBus.Emit(ctx, core.EventOnStop, nil); err != nil {
			s.log.Warnf("ON_STOP 事件执行异常: %v", err)
		}
		s.EventBus.Wait()
	}

	if s.Pet != nil && s.Pet.Enabled() {
		_ = s.Pet.Stop(ctx)
	}
	if s.Agent != nil {
		_ = s.Agent.Stop(ctx)
	}
	if s.Computer != nil {
		_ = s.Computer.Stop(ctx)
	}

	// 逆序停止已注册服务。
	s.mu.Lock()
	svcs := s.services
	s.services = nil
	s.mu.Unlock()
	for i := len(svcs) - 1; i >= 0; i-- {
		svc := svcs[i]
		stepCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		if err := svc.Stop(stepCtx); err != nil {
			s.log.Warnf("停止 %s 失败: %v", svc.Name(), err)
			failed = true
		} else {
			s.log.Infof("已停止 %s", svc.Name())
		}
		cancel()
	}

	s.periodics.StopAll()

	if err := db.Close(); err != nil {
		s.log.Warnf("关闭数据库失败: %v", err)
		failed = true
	}
	logger.Flush()

	if failed {
		s.log.Error("优雅关停未全部完成")
		logger.Shutdown()
		return errors.New("shutdown incomplete")
	}
	s.log.Info("关停完成")
	// 关闭日志文件句柄。
	//
	// 只 Flush 的话，日志文件仍被进程占着：Windows 上文件被占用后
	// 无法删除或改名，实例目录就清不掉（部署替换目录会直接失败）。
	logger.Shutdown()
	return nil
}

// GoVersion 返回 Go 运行时版本。
func GoVersion() string { return runtime.Version() }

// Uptime 返回运行时长。
func (s *System) Uptime() time.Duration { return time.Since(s.startTime) }

func noopStart(ctx context.Context) error { return nil }

package wzai_test

// 配置热重载与运行时读取之间的**数据竞争**回归测试。
//
// 背景：`reloadFrameworkConfig` 在 `r.mu` 下改写 `r.cfg` 的
// prefix / owners / admins / log_level / dedup 五个字段，
// 而读取方（命令前缀闭包、去重开关、状态输出）原先都是**无锁读**。
// 任何一次写配置文件的动作（例如 ConfigureAdapter → SaveConfig）触发
// fsnotify 热重载时，都会与命令派发并发读写同一字段 —— `-race` 直接报
// WARNING: DATA RACE。
//
// `UpdateConfig` 是第二个写者，而且它**原地修改** r.cfg，冲突面更大。
//
// 本测试的失败形态是 `-race` 报错（而不是断言失败）—— 这正是它要钉住的东西。

import (
	"sync"
	"testing"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
)

// TestConfigReloadRacesWithDispatch 验证热重载与派发并发时不产生数据竞争。
func TestConfigReloadRacesWithDispatch(t *testing.T) {
	dir := t.TempDir()
	rt, err := wzai.Start(wzai.Options{CWD: dir})
	if err != nil {
		t.Fatalf("启动运行时失败: %v", err)
	}
	defer rt.Stop("test")

	bot := &core.Bot{
		ID: "bot1", Adapter: "probe", Online: true,
		SendMessage: func(core.MessageTarget, *core.Message) (*core.SentMessage, error) {
			return &core.SentMessage{MessageID: "1"}, nil
		},
		SendAPI: func(string, map[string]any, any) error { return nil },
	}
	actx := core.NewAdapterContext("probe", rt.Bus(), rt.Caps(), &core.RuntimeHooks{})
	unreg := actx.RegisterBot(bot)
	defer unreg()

	event := func() *core.Event {
		return &core.Event{
			Kind: core.KindMessage, Type: "message.group",
			Routes:  core.BuildRoutes("probe", "message", "group"),
			Adapter: "probe", BotID: "bot1", Bot: bot,
			MessageType: "group", GroupID: "1", UserID: "2",
			RawMessage: ".probe hi", Message: core.AsMessage(".probe hi"),
		}
	}

	var wg sync.WaitGroup

	// 写者：同步热重载（直接改写 r.cfg 的那批字段）。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			rt.ConfigReload()
		}
	}()

	// 写者二：原地修改配置的第二个入口（UpdateConfig）。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = rt.UpdateConfig(func(c *core.Config) {
				c.Dedup = i%2 == 0
			})
		}
	}()

	// 读者：派发事件会读去重开关与命令前缀（两条无锁读路径）。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			actx.Dispatch(event())
		}
	}()

	wg.Wait()
}

// TestUpdateConfigPersistsAndTakesEffect 验证 UpdateConfig 落盘且立即生效。
func TestUpdateConfigPersistsAndTakesEffect(t *testing.T) {
	dir := t.TempDir()
	rt, err := wzai.Start(wzai.Options{CWD: dir})
	if err != nil {
		t.Fatalf("启动运行时失败: %v", err)
	}
	defer rt.Stop("test")

	if err := rt.UpdateConfig(func(c *core.Config) {
		c.LogLevel = "debug"
	}); err != nil {
		t.Fatalf("UpdateConfig 失败: %v", err)
	}

	// 再读回配置，确认真的落盘了（而不是只改了内存）。
	cfg, err := wzai.LoadConfig(dir)
	if err != nil {
		t.Fatalf("读取配置失败: %v", err)
	}
	if cfg.LogLevel != "debug" {
		t.Fatalf("日志级别未落盘: %q", cfg.LogLevel)
	}
}

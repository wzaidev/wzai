package app

// 本文件把组装好的组件适配到 WebUI 的依赖接口。

import (
	"context"
	"time"

	"github.com/maibot/maibot/internal/emoji"
	"github.com/maibot/maibot/internal/memory"
	"github.com/maibot/maibot/internal/webui"
)

// emojiManagerWebUI 适配 emoji.Manager 到 WebUI 的 EmojiManager 接口。
type emojiManagerWebUI struct {
	mgr *emoji.Manager
}

// LoadFromDB 重新加载表情索引。
func (e emojiManagerWebUI) LoadFromDB(ctx context.Context) error { return e.mgr.LoadFromDB(ctx) }

// GetByHash 按哈希查找表情记录。
func (e emojiManagerWebUI) GetByHash(hash string) *emoji.EmojiRecord { return e.mgr.GetByHash(hash) }

// newWebUIServer 构造 WebUI Server（对应 Python start_webui + mount 子应用）。
func (w *wiring) newWebUIServer(startTime time.Time, memorySvc *memory.Service, emojiMgr *emoji.Manager) *webui.Server {
	deps := webui.Deps{
		Config:    w.cfg,
		DB:        w.gdb,
		LLM:       w.llm,
		Chat:      &webuiChatSender{svc: w.sendSvc},
		WebSearch: w.webSearch,
		StartTime: startTime,
	}
	if memorySvc != nil {
		deps.Memory = memorySvc.Kernel()
	}
	if w.plugins != nil {
		deps.Plugins = w.plugins
	}
	if w.mcpSvc != nil {
		deps.MCP = w.mcpSvc
	}
	if emojiMgr != nil {
		deps.Emoji = emojiManagerWebUI{mgr: emojiMgr}
	}
	// 投递账本：把「结果不确定、可能已送达」的投递**变成可见** ✓
	//（平台侧没有「查投递状态」的接口 ✓ ⇒ 账本是我们这边的证据链 ✓）。
	if w.sendSvc != nil {
		deps.Delivery = w.sendSvc.Ledger()
		// 人工续传入口（**只有人点了才会发** ✓ —— 注入它**不会**触发任何自动重发 ✓）。
		deps.DeliveryResume = w.sendSvc
	}
	if w.filesSvc != nil {
		deps.Files = w.filesSvc
	}
	if w.skillSvc != nil {
		deps.Skills = w.skillSvc
	}
	if w.approvalGate != nil {
		deps.Approval = w.approvalGate
	}
	return webui.New(deps)
}

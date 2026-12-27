// Package memory 是 A_Memorix 记忆子系统的公开门面。
//
// 对应 Python 版 A_memorix 插件入口：
//
//	k, err := memory.Open(cfg.AMemorixConfig, llmManager)
//	defer k.Close()
//
// 内核实现 contracts.MemoryStore，并提供管理方法。
package memory

import (
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/memory/kernel"
	"github.com/maibot/maibot/internal/memory/service"
)

// Kernel 是记忆内核的公开类型别名。
type Kernel = kernel.Kernel

// Service 是记忆宿主服务的公开类型别名。
type Service = service.Service

// Open 打开或创建记忆内核。
//
// 对应 Python 版 A_memorix 的运行时初始化。cfg.Storage.DataDir 指定独立
// SQLite 数据库所在目录（默认 data/a-memorix）。
func Open(cfg config.AMemorixConfig, llmMgr *llm.Manager) (*Kernel, error) {
	return kernel.Open(cfg, llmMgr)
}

// NewService 创建记忆宿主服务。
func NewService(k *Kernel, cfg config.AMemorixConfig) *Service {
	return service.New(k, cfg)
}

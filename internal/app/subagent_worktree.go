package app

// 子代理的可选 Git worktree 隔离。
//
// 这不是“给模型一句提示”的软隔离：开启后，子代理拿到的电脑工具由独立的
// computer.Service 提供，其 Workspace 精确指向本次 worktree。文件与命令工具
// 因此天然只作用于隔离目录。
//
// 语义：
//   - 默认关闭；
//   - 不在 Git 仓库或 unborn HEAD 时显式降级并记录原因；
//   - 子代理改动不自动合并：提交留在专用分支，未提交改动生成补丁；
//   - 检测失败保留现场，绝不按“没有工作”清理。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/computer"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/paths"
	subagentworktree "github.com/maibot/maibot/internal/subagentworktree"
)

// subagentWorktreeIsolation 是一次子代理隔离的装配器。
type subagentWorktreeIsolation struct {
	enabled         bool
	computerConfig  config.ComputerConfig
	parentWorkspace string
	storeRoot       string
	log             *logger.Logger
}

// newSubagentWorktreeIsolation 默认返回 nil（= 退回主工作区）。
func newSubagentWorktreeIsolation(
	cfg config.ComputerConfig,
	parentWorkspace string,
	enabled bool,
	log *logger.Logger,
) *subagentWorktreeIsolation {
	if !enabled || log == nil {
		return nil
	}
	return &subagentWorktreeIsolation{
		enabled:         true,
		computerConfig:  cfg,
		parentWorkspace: parentWorkspace,
		storeRoot:       paths.Data("subagent-worktrees"),
		log:             log,
	}
}

// subagentWorktreeSession 是一个已就绪的隔离会话。
type subagentWorktreeSession struct {
	isolation *subagentWorktreeIsolation
	info      *subagentworktree.Info
	tools     map[string]contracts.Tool
	svc       *computer.Service
	finished  bool
}

// prepare 创建 worktree 与独立的电脑工具服务。
//
// ErrNotRepository / ErrUnbornRepository 属于显式降级；调用方继续共享主工作区。
// 其他创建失败返回错误：开启隔离却无法建立隔离时，不能假装隔离生效。
func (i *subagentWorktreeIsolation) prepare(ctx context.Context, taskID string) (*subagentWorktreeSession, error) {
	if i == nil {
		return nil, nil
	}
	info, err := subagentworktree.Create(ctx, i.parentWorkspace, i.storeRoot, taskID)
	if err != nil {
		if errors.Is(err, subagentworktree.ErrNotRepository) {
			i.log.Warnf("子代理 worktree 隔离降级：主工作区不在 Git 仓库中（task=%s）", taskID)
			return nil, nil
		}
		if errors.Is(err, subagentworktree.ErrUnbornRepository) {
			i.log.Warnf("子代理 worktree 隔离降级：仓库还没有初始提交（task=%s）", taskID)
			return nil, nil
		}
		return nil, fmt.Errorf("创建子代理 worktree 隔离失败: %w", err)
	}

	svcCfg := i.computerConfig
	// 电脑沙盒约定 Workspace=WorkDir/workspace；这里让该 workspace 精确等于 worktree。
	svcCfg.Enabled = true
	svcCfg.SaveState = false
	svcCfg.WorkDir = info.ServiceRoot
	svc := computer.New(svcCfg)
	if err := svc.Start(ctx); err != nil {
		_, _ = subagentworktree.Finalize(context.Background(), *info)
		return nil, fmt.Errorf("启动隔离工作区电脑服务失败: %w", err)
	}

	registry := &simpleToolRegistry{}
	if err := svc.RegisterTools(registry); err != nil {
		_ = svc.Stop(ctx)
		_, _ = subagentworktree.Finalize(context.Background(), *info)
		return nil, fmt.Errorf("注册隔离工作区电脑工具失败: %w", err)
	}
	tools := make(map[string]contracts.Tool, len(registry.tools))
	for name, tool := range registry.tools {
		tools[name] = tool
	}
	if len(tools) == 0 {
		_ = svc.Stop(ctx)
		_, _ = subagentworktree.Finalize(context.Background(), *info)
		return nil, errors.New("隔离工作区没有可用的电脑工具")
	}

	return &subagentWorktreeSession{
		isolation: i,
		info:      info,
		tools:     tools,
		svc:       svc,
	}, nil
}

// finish 停止工具服务并检查 worktree；返回需要追加给父代理/模型的说明。
//
// 检查使用独立上下文：subagent 可能因为被打断而取消 ctx，但已花掉的工作
// 必须仍然被检测与保留，不能因取消就当作没有工作。
func (s *subagentWorktreeSession) finish() (string, error) {
	if s == nil || s.finished {
		return "", nil
	}
	s.finished = true
	if err := s.svc.Stop(context.Background()); err != nil {
		s.isolation.log.Warnf("停止隔离工作区电脑服务失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	result, err := subagentworktree.Finalize(ctx, *s.info)
	if err != nil {
		return "", fmt.Errorf("检查子代理 worktree 失败: %w", err)
	}
	if result.Pruned {
		return "", nil
	}
	return result.Note, nil
}

// appendWorktreeNote 把隔离结果作为工具说明追加到子代理结论。
func appendWorktreeNote(conclusion, note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return strings.TrimSpace(conclusion)
	}
	if conclusion == "" {
		return note
	}
	return strings.TrimSpace(conclusion) + "\n\n" + note
}

// subagentWorktreeIsolationForWiring 从当前配置构造隔离器；未启用返回 nil。
func (w *wiring) subagentWorktreeIsolation() *subagentWorktreeIsolation {
	if w.cfg == nil || w.computerSvc == nil || w.log == nil {
		return nil
	}
	cfg := w.cfg.Config()
	if cfg == nil || !cfg.Capabilities.SubAgentWorktreeIsolation {
		return nil
	}
	return newSubagentWorktreeIsolation(
		cfg.Computer,
		w.computerSvc.Workspace(),
		cfg.Capabilities.SubAgentWorktreeIsolation,
		w.log,
	)
}

package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 的 initialize 中连接选择部分：
//   - dsh_desktop：读取 Desktop manifest 并建立 TCP 令牌握手连接；
//   - dsh：自动使用 --profile acp，忽略自定义 acp_args；
//   - custom：使用 acp_args 并仅替换已知的 {mcp_port} 占位符；
//   - 其余通过 stdio 启动 ACP 子进程。

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/paths"
)

// ACPConfigTimeout 返回 ACP 连接/握手/关停超时；非法值回退 60s。
func ACPConfigTimeout(cfg config.AgentConfig) time.Duration {
	raw := cfg.ACPTimeout
	if math.IsNaN(raw) || math.IsInf(raw, 0) || raw <= 0 {
		raw = DefaultACPTimeoutSeconds
	}
	return time.Duration(raw * float64(time.Second))
}

// ResolveACPLaunchArgs 按 connection 模式决定传给 ACP 程序的参数，并替换
// {mcp_port} 占位符（只替换已知占位符，保留其他 JSON/shell 花括号）。
//
// dsh 预设固定使用 --profile acp，忽略 acp_args；dsh_desktop 不使用参数。
func ResolveACPLaunchArgs(cfg config.AgentConfig, mcpPort *int) ([]string, error) {
	var args []string
	switch cfg.Connection {
	case AgentConnectionDSH:
		args = []string{"--profile", "acp"}
	case AgentConnectionDSHDesktop:
		args = []string{}
	default:
		args = append([]string{}, cfg.ACPArgs...)
	}
	hasPlaceholder := false
	for _, arg := range args {
		if strings.Contains(arg, "{mcp_port}") {
			hasPlaceholder = true
			break
		}
	}
	if hasPlaceholder {
		if mcpPort == nil {
			return nil, errors.New("ACP 启动参数使用了 {mcp_port}，但工具服务尚未启动")
		}
		portText := strconv.Itoa(*mcpPort)
		for i, arg := range args {
			args[i] = strings.ReplaceAll(arg, "{mcp_port}", portText)
		}
	}
	return args, nil
}

// resolveLocalACPCwd 计算本机 ACP 启动工作目录（对应 acp_agent 的
// Path(config.acp_cwd).expanduser().resolve() 或 history.root/workspace）。
func resolveLocalACPCwd(cfg config.AgentConfig, cwd string) (string, error) {
	target := strings.TrimSpace(cwd)
	if target == "" {
		target = strings.TrimSpace(cfg.ACPCwd)
	}
	if target == "" {
		return filepath.Join(paths.Data("agent"), "workspace"), nil
	}
	expanded, err := expandUserHome(target, "")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(expanded) {
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return "", fmt.Errorf("解析 ACP 工作目录失败: %w", err)
		}
		expanded = abs
	}
	return expanded, nil
}

// OpenACPTransport 根据配置建立 ACP 传输：Desktop 桥接或启动 stdio 子进程。
//
// cwd 为空时依次回退 cfg.ACPCwd、data/agent/workspace（Desktop 模式忽略）。
// mcpPort 仅在 custom 参数含 {mcp_port} 占位符时必填。
func OpenACPTransport(ctx context.Context, cfg config.AgentConfig, cwd string, mcpPort *int) (Transport, error) {
	cfg = NormalizeAgentConfig(cfg)
	timeout := ACPConfigTimeout(cfg)
	if cfg.Connection == AgentConnectionDSHDesktop {
		manifestPath, err := DesktopManifestPath(cfg)
		if err != nil {
			return nil, err
		}
		return ConnectDesktopTransport(ctx, manifestPath, timeout)
	}
	args, err := ResolveACPLaunchArgs(cfg, mcpPort)
	if err != nil {
		return nil, err
	}
	command := strings.TrimSpace(cfg.ACPCommand)
	if command == "" {
		return nil, errors.New("未配置 ACP 启动程序（agent.acp_command）")
	}
	localCwd, err := resolveLocalACPCwd(cfg, cwd)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(localCwd, 0o755); err != nil {
		return nil, fmt.Errorf("创建 ACP 工作目录失败: %w", err)
	}
	return startACPProcess(command, args, localCwd, cfg.ACPEnv)
}

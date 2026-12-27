package agent

// 本文件对应 MaiBot v1.5.0 src/agent/config.py 与 acp.py 中的配置消费逻辑。
//
// Go 侧配置结构体必须放在 internal/config 以避免 agent -> config 的循环依赖；
// 这里提供 Agent 运行时使用的归一化 / 校验入口与会话相关的派生规则，
// 语义与 Python 版 AgentConfig + acp_agent / acp 辅助函数保持一致。

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/maibot/maibot/internal/config"
)

// 与 Python 版对齐的配置枚举常量（便于 ACP 主链路引用）。
const (
	AgentSessionScopePerChat = config.AgentSessionScopePerChat
	AgentSessionScopeShared  = config.AgentSessionScopeShared

	AgentConnectionDSH        = config.AgentConnectionDSH
	AgentConnectionDSHDesktop = config.AgentConnectionDSHDesktop
	AgentConnectionCustom     = config.AgentConnectionCustom

	DefaultMaxChatSessions     = 8
	DefaultMaxConcurrentTurns  = 1
	DefaultACPTimeoutSeconds   = 60.0
	DefaultACPTurnTimeoutSecs  = 600.0
	DefaultACPIdleTimeoutSecs  = 0.0
	DefaultACPApprovalSeconds  = 1800.0
	DefaultDesktopManifestName = "maibot-desktop.json"
)

// NormalizeAgentConfig 补齐默认值、映射旧版字段并归一化权限策略别名。
func NormalizeAgentConfig(cfg config.AgentConfig) config.AgentConfig {
	return config.NormalizeAgentConfig(cfg)
}

// NormalizeAgentPermissionPolicy 归一化 acp_permission_policy 旧别名（trim + 小写）。
func NormalizeAgentPermissionPolicy(value string) string {
	return config.NormalizeAgentPermissionPolicy(value)
}

// ValidateAgentConfig 校验 Agent 配置字段约束（要求已归一化权限策略）。
func ValidateAgentConfig(cfg config.AgentConfig) error {
	return cfg.Validate()
}

// UsesPerChatSessions 判断是否按聊天流独立维护外部 ACP 会话。
//
// dsh_desktop 始终使用桌面单会话（shared），其余连接方式由 session_scope 决定。
func UsesPerChatSessions(cfg config.AgentConfig) bool {
	return cfg.Connection != AgentConnectionDSHDesktop &&
		cfg.SessionScope == AgentSessionScopePerChat
}

// EffectiveSessionScope 返回实际生效的会话隔离粒度。
func EffectiveSessionScope(cfg config.AgentConfig) string {
	if UsesPerChatSessions(cfg) {
		return AgentSessionScopePerChat
	}
	return AgentSessionScopeShared
}

// EffectiveMaxConcurrentTurns 返回实际允许的不同聊天流并发回合上限。
//
// 仅 per_chat 模式允许多个聊天流并发；共享单会话（含 dsh_desktop）恒为 1。
// 并发上限不能超过 max_chat_sessions（每个执行中的回合都要占用一个外部会话）。
func EffectiveMaxConcurrentTurns(cfg config.AgentConfig) int {
	if !UsesPerChatSessions(cfg) {
		return 1
	}
	turns := cfg.MaxConcurrentTurns
	if turns < 1 {
		turns = 1
	}
	sessions := cfg.MaxChatSessions
	if sessions < 1 {
		sessions = 1
	}
	if turns > sessions {
		turns = sessions
	}
	return turns
}

// SessionCwd 计算传给外部会话的工作目录。
//
// 远端路径不能经过本机的 resolve/expanduser，也不能在本机 mkdir；配置了
// acp_remote_cwd 时原样返回并做连接方式 / 绝对路径校验。
func SessionCwd(cfg config.AgentConfig, localCwd string) (string, error) {
	remote := cfg.ACPRemoteCwd
	if remote == "" {
		return localCwd, nil
	}
	if cfg.Connection == AgentConnectionDSH {
		return "", errors.New("ACP 远程会话工作目录仅适用于自定义 ACP 或 Desktop 隧道连接")
	}
	if !isPosixAbsolutePath(remote) && !isWindowsAbsolutePath(remote) {
		return "", errors.New("ACP 远程会话工作目录必须是远端已存在的绝对路径，不能使用 ~ 或相对路径")
	}
	return remote, nil
}

func isPosixAbsolutePath(p string) bool {
	return strings.HasPrefix(p, "/")
}

// isWindowsAbsolutePath 对齐 Python PureWindowsPath.is_absolute()：
// 盘符 + 分隔符（C:\x / C:/x）或 UNC 前缀（\\server\share\x）。
// 仅以单个反斜杠开头（\x）没有盘符，不是绝对路径。
func isWindowsAbsolutePath(p string) bool {
	if len(p) >= 3 {
		c := p[0]
		if (c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') && p[1] == ':' &&
			(p[2] == '\\' || p[2] == '/') {
			return true
		}
	}
	return len(p) >= 2 && p[0] == '\\' && p[1] == '\\'
}

// expandUserHome 对齐 Python Path.expanduser 的常见语义（~ 与 ~/ ~\ 前缀）。
func expandUserHome(p string, home string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) {
		return p, nil
	}
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("无法确定用户主目录: %w", err)
		}
	}
	if p == "~" {
		return home, nil
	}
	return filepath.Join(home, p[2:]), nil
}

// DesktopManifestPath 返回 dsh Desktop 桥接文件绝对路径。
//
// 留空使用 ~/.dsh/maibot-desktop.json；显式配置支持 ~ 展开，
// 相对路径按当前工作目录转为绝对路径。
func DesktopManifestPath(cfg config.AgentConfig) (string, error) {
	var manifest string
	if cfg.DesktopManifest != "" {
		expanded, err := expandUserHome(cfg.DesktopManifest, "")
		if err != nil {
			return "", err
		}
		manifest = expanded
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("无法确定用户主目录: %w", err)
		}
		manifest = filepath.Join(home, ".dsh", DefaultDesktopManifestName)
	}
	if !filepath.IsAbs(manifest) {
		abs, err := filepath.Abs(manifest)
		if err != nil {
			return "", fmt.Errorf("解析 Desktop 桥接文件路径失败: %w", err)
		}
		manifest = abs
	}
	return manifest, nil
}

// DesktopManifestPathWithHome 允许测试注入 home 目录（显式配置 ~ 时使用）。
func DesktopManifestPathWithHome(cfg config.AgentConfig, home string) (string, error) {
	var manifest string
	if cfg.DesktopManifest != "" {
		expanded, err := expandUserHome(cfg.DesktopManifest, home)
		if err != nil {
			return "", err
		}
		manifest = expanded
	} else {
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("无法确定用户主目录: %w", err)
			}
		}
		manifest = filepath.Join(home, ".dsh", DefaultDesktopManifestName)
	}
	if !filepath.IsAbs(manifest) {
		abs, err := filepath.Abs(manifest)
		if err != nil {
			return "", fmt.Errorf("解析 Desktop 桥接文件路径失败: %w", err)
		}
		manifest = abs
	}
	return manifest, nil
}

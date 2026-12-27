// MCP 服务器连接管理器。
//
// 对应 Python 版 src/mcp_module/manager.py：
//   - 并行建立全部服务器连接；
//   - 维护 工具/Prompt/Resource/模板 → 服务器 的注册表；
//   - 统一工具调用、资源读取入口；
//   - 生成 LLM 可用的工具定义与状态快照。
package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// BuiltinToolNames 是旧 OpenAI 工具列表保留的内置名称；
// 与 Python 版 BUILTIN_TOOL_NAMES 一致。
var BuiltinToolNames = map[string]struct{}{
	"reply": {}, "no_action": {}, "stop": {},
	"create_table": {}, "list_tables": {}, "view_table": {},
}

// Manager 管理所有 MCP 服务器连接。
type Manager struct {
	clientConfig             ClientRuntimeConfig
	host                     *HostCallbacks
	discoverExtendedFeatures bool

	mu               sync.RWMutex
	connections      map[string]*Connection
	connectionErrors map[string]string
	serverConfigs    map[string]ServerRuntimeConfig
	toolToServer     map[string]string
	// serverToolNames 记录"服务器 → 原始工具名 → 可达名"。
	//
	// 可达名通常就是裸名；只有同名冲突时，后来的那个才会拿到
	// "<server>__<tool>" 形式的兜底名（裸名仍归先注册的那个）。
	serverToolNames          map[string]map[string]string
	promptToServer           map[string]string
	resourceToServer         map[string]string
	resourceTemplateToServer map[string]string

	statusListeners []func()
}

// NewManager 创建 MCP 管理器。
func NewManager(clientConfig ClientRuntimeConfig, host *HostCallbacks, discoverExtendedFeatures bool) *Manager {
	return &Manager{
		clientConfig:             clientConfig,
		host:                     host,
		discoverExtendedFeatures: discoverExtendedFeatures,
		connections:              map[string]*Connection{},
		connectionErrors:         map[string]string{},
		serverConfigs:            map[string]ServerRuntimeConfig{},
		toolToServer:             map[string]string{},
		serverToolNames:          map[string]map[string]string{},
		promptToServer:           map[string]string{},
		resourceToServer:         map[string]string{},
		resourceTemplateToServer: map[string]string{},
	}
}

// NewManagerFromConfig 从官方配置创建管理器并连接全部服务器。
//
// 对应 Python 版 MCPManager.from_app_config。
// allowEmpty 控制“全部连接失败时是否仍返回带诊断信息的管理器”。
func NewManagerFromConfig(ctx context.Context, mcpCfg config.MCPConfig, host *HostCallbacks,
	discoverExtendedFeatures, allowEmpty bool) (*Manager, error) {
	serverConfigs := BuildServerRuntimeConfigs(mcpCfg)
	if len(serverConfigs) == 0 {
		return nil, nil
	}
	manager := NewManager(BuildClientRuntimeConfig(mcpCfg), host, discoverExtendedFeatures)
	if err := manager.ConnectAll(ctx, serverConfigs); err != nil {
		if allowEmpty {
			return manager, nil
		}
		return manager, err
	}
	if !manager.HasConnections() {
		if allowEmpty {
			return manager, nil
		}
		return manager, fmt.Errorf("所有 MCP 服务器连接失败")
	}
	return manager, nil
}

// HasConnections 返回是否至少有一个活动连接。
func (m *Manager) HasConnections() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.connections) > 0
}

// ConnectAll 并行建立全部 MCP 服务器连接，并保持注册顺序稳定。
//
// 对应 Python 版 _connect_all。
//
// 本次调用会整体替换上一代连接：旧连接会被关闭，旧注册表会被清空，
// 避免指向已关闭连接的陈旧条目与子进程泄漏。
func (m *Manager) ConnectAll(ctx context.Context, configs []ServerRuntimeConfig) error {
	m.mu.Lock()
	oldConns := make([]*Connection, 0, len(m.connections))
	for _, conn := range m.connections {
		oldConns = append(oldConns, conn)
	}
	m.connections = map[string]*Connection{}
	m.connectionErrors = map[string]string{}
	m.serverConfigs = make(map[string]ServerRuntimeConfig, len(configs))
	for _, c := range configs {
		m.serverConfigs[c.Name] = c
	}
	m.toolToServer = map[string]string{}
	m.serverToolNames = map[string]map[string]string{}
	m.promptToServer = map[string]string{}
	m.resourceToServer = map[string]string{}
	m.resourceTemplateToServer = map[string]string{}
	m.mu.Unlock()

	// 关闭上一代连接，释放子进程与远程会话。
	for _, old := range oldConns {
		if err := old.Close(); err != nil {
			log.Warnf("关闭被替换的 MCP 连接 '%s' 失败: %v", old.Config().Name, err)
		}
	}

	type result struct {
		cfg       ServerRuntimeConfig
		conn      *Connection
		connected bool
	}
	results := make([]result, len(configs))
	var wg sync.WaitGroup
	for i, cfg := range configs {
		wg.Add(1)
		go func(i int, cfg ServerRuntimeConfig) {
			defer wg.Done()
			res := m.connectOne(ctx, cfg)
			results[i] = result{cfg: res.cfg, conn: res.conn, connected: res.connected}
		}(i, cfg)
	}
	wg.Wait()
	for _, r := range results {
		if !r.connected {
			m.mu.Lock()
			m.connectionErrors[r.cfg.Name] = fallback(r.conn.LastError(), "连接失败")
			m.mu.Unlock()
			if err := r.conn.Close(); err != nil {
				log.Warnf("关闭未连接的 MCP 服务器 '%s' 时出错: %v", r.cfg.Name, err)
			}
			continue
		}
		m.mu.Lock()
		m.connections[r.cfg.Name] = r.conn
		m.registerToolsLocked(r.cfg.Name, r.conn)
		m.registerPromptsLocked(r.cfg.Name, r.conn)
		m.registerResourcesLocked(r.cfg.Name, r.conn)
		m.registerResourceTemplatesLocked(r.cfg.Name, r.conn)
		m.mu.Unlock()
	}
	return nil
}

// connectResult 是单个 MCP 服务器的建连结果。
type connectResult struct {
	cfg       ServerRuntimeConfig
	conn      *Connection
	connected bool
	// timedOut 表示建连失败的原因是超时。
	timedOut bool
}

// connectOne 建立单个 MCP 服务器连接。
func (m *Manager) connectOne(ctx context.Context, cfg ServerRuntimeConfig) connectResult {
	conn := NewConnection(cfg, m.clientConfig, m.host, m.discoverExtendedFeatures)
	connectCtx, cancel := connectContext(ctx, cfg)
	err := conn.Connect(connectCtx)
	// 必须在 cancel 之前判断超时：cancel 之后 ctx.Err() 恒为 context.Canceled，
	// 先 cancel 再判断会让超时分支永远无法命中。
	timedOut := isTimeout(connectCtx)
	cancel()
	if err != nil && !timedOut {
		if closeErr := conn.Close(); closeErr != nil {
			log.Warnf("关闭连接失败的 MCP 服务器 '%s' 时出错: %v", cfg.Name, closeErr)
		}
	}
	return connectResult{cfg: cfg, conn: conn, connected: conn.IsConnected(), timedOut: timedOut}
}

// connectContext 为单个服务器创建带超时的建连上下文。
func connectContext(ctx context.Context, cfg ServerRuntimeConfig) (context.Context, context.CancelFunc) {
	timeout := 30 * time.Second
	if cfg.Transport != TransportStdio {
		seconds := cfg.HTTPTimeoutSeconds
		if seconds <= 0 {
			seconds = defaultHTTPTimeoutSeconds
		}
		timeout = clampDuration(seconds+5, 5, 60)
	}
	return context.WithTimeout(ctx, timeout)
}

// clampDuration 把秒数限制在 [min, max]。
func clampDuration(seconds, minSeconds, maxSeconds float64) time.Duration {
	if seconds < minSeconds {
		seconds = minSeconds
	}
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return time.Duration(seconds * float64(time.Second))
}

// isTimeout 判断上下文是否已因超时结束。
func isTimeout(ctx context.Context) bool {
	return ctx.Err() == context.DeadlineExceeded
}

// fallback 返回非空字符串。
func fallback(value, alternative string) string {
	if strings.TrimSpace(value) == "" {
		return alternative
	}
	return value
}

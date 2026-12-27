// 进程级 MCP 运行时服务。
//
// 对应 Python 版 src/mcp_module/service.py：
// 该服务统一持有 MCP 连接，聊天 Runtime 只通过轻量 Provider 访问共享连接，
// 避免每个聊天流重复启动 stdio 子进程和远程 HTTP 会话。
package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// Service 在进程生命周期内复用 MCP 连接并支持安全热切换。
type Service struct {
	mu       sync.Mutex
	manager  *Manager
	sig      string
	closed   bool
	initOnce bool

	// 租计数：正在使用旧管理器的调用数，用于延迟关闭。
	activeLeases    map[*Manager]int
	retiredManagers map[*Manager]struct{}

	statusMu     sync.RWMutex
	status       Status
	listeners    []func(Status)
	notifyClosed chan struct{}
}

// NewService 创建进程级 MCP 服务。
func NewService() *Service {
	return &Service{
		activeLeases:    map[*Manager]int{},
		retiredManagers: map[*Manager]struct{}{},
		notifyClosed:    make(chan struct{}),
		status: Status{
			Initialized: false,
			ServerCount: 0,
			ToolCount:   0,
			Servers:     []ServerStatus{},
		},
	}
}

// buildConfigSignature 仅按有效运行时配置生成签名，停用草稿变化不会重启连接。
//
// 对应 Python 版 _build_config_signature。
func buildConfigSignature(mcpCfg config.MCPConfig) string {
	serverConfigs := BuildServerRuntimeConfigs(mcpCfg)
	clientConfig := BuildClientRuntimeConfig(mcpCfg)
	payload := map[string]any{
		"servers": serverConfigs,
	}
	if len(serverConfigs) > 0 {
		client := map[string]any{
			"client_name":    clientConfig.ClientName,
			"client_version": clientConfig.ClientVersion,
		}
		if clientConfig.EnableRoots {
			client["roots"] = clientConfig.Roots
		}
		if clientConfig.EnableSampling {
			client["sampling"] = map[string]any{
				"task_name":    clientConfig.SamplingTaskName,
				"tool_support": clientConfig.SamplingToolSupport,
			}
		}
		payload["client"] = client
	} else {
		payload["client"] = nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(raw)
}

// EnsureInitialized 确保共享服务已按当前配置初始化。
func (s *Service) EnsureInitialized(ctx context.Context, mcpCfg config.MCPConfig, host *HostCallbacks) error {
	return s.Reload(ctx, mcpCfg, host)
}

// Reload 构建新一代连接并原子替换旧管理器。
//
// 对应 Python 版 MCPService.reload。
func (s *Service) Reload(ctx context.Context, mcpCfg config.MCPConfig, host *HostCallbacks) error {
	signature := buildConfigSignature(mcpCfg)

	s.mu.Lock()
	if !s.closed && signature == s.sig && s.manager != nil {
		s.mu.Unlock()
		return nil
	}
	if signature == s.sig && s.manager == nil {
		// 无启用的服务器且此前也是无服务器状态：保持不变。
		s.closed = false
		s.mu.Unlock()
		s.updateStatus(Status{Initialized: true, Servers: []ServerStatus{}}, true)
		return nil
	}
	s.mu.Unlock()

	var newManager *Manager
	if len(BuildServerRuntimeConfigs(mcpCfg)) > 0 {
		manager, err := NewManagerFromConfig(ctx, mcpCfg, host, false, true)
		if err != nil {
			log.Warnf("MCP 连接重建失败: %v", err)
		}
		if manager != nil {
			newManager = manager
			manager.AddStatusChangeListener(func() {
				s.mu.Lock()
				current := s.manager
				s.mu.Unlock()
				if current == manager {
					s.updateStatus(manager.GetStatusSnapshot(), true)
				}
			})
		}
	}

	s.mu.Lock()
	oldManager := s.manager
	s.manager = newManager
	s.sig = signature
	s.closed = false
	closeImmediately := s.retireManagerLocked(oldManager)
	s.mu.Unlock()

	s.updateStatus(snapshotOf(newManager), true)
	if closeImmediately != nil {
		if err := closeImmediately.Close(); err != nil {
			log.Warnf("关闭退休的 MCP 管理器失败: %v", err)
		}
	}

	if newManager == nil {
		log.Infof("MCP 共享服务当前没有启用的服务器")
	} else {
		log.Infof("MCP 共享服务已加载：服务器 %d 个，工具 %d 个", newManager.ServerCount(), newManager.ToolCount())
	}
	return nil
}

// snapshotOf 返回管理器状态或空快照。
func snapshotOf(m *Manager) Status {
	if m == nil {
		return Status{Initialized: true, Servers: []ServerStatus{}}
	}
	return m.GetStatusSnapshot()
}

// retireManagerLocked 在持有状态锁时退休旧管理器，并决定是否可立即关闭。
func (s *Service) retireManagerLocked(manager *Manager) *Manager {
	if manager == nil {
		return nil
	}
	if s.activeLeases[manager] > 0 {
		s.retiredManagers[manager] = struct{}{}
		return nil
	}
	return manager
}

// leaseManager 租用当前管理器，防止热重载关闭仍在执行工具的连接。
//
// 返回的释放函数必须调用。
func (s *Service) leaseManager() (*Manager, func()) {
	s.mu.Lock()
	manager := s.manager
	var release func()
	if manager != nil {
		s.activeLeases[manager]++
		s.mu.Unlock()
		var once sync.Once
		release = func() {
			once.Do(func() {
				s.mu.Lock()
				count := s.activeLeases[manager] - 1
				var toClose *Manager
				if count > 0 {
					s.activeLeases[manager] = count
				} else {
					delete(s.activeLeases, manager)
					if _, retired := s.retiredManagers[manager]; retired {
						delete(s.retiredManagers, manager)
						toClose = manager
					}
				}
				s.mu.Unlock()
				if toClose != nil {
					if err := toClose.Close(); err != nil {
						log.Warnf("关闭退休的 MCP 管理器失败: %v", err)
					}
				}
			})
		}
		return manager, release
	}
	s.mu.Unlock()
	return nil, func() {}
}

// ToolConnected 报告指定可达工具名所属的 MCP 服务器连接当前是否在线。
func (s *Service) ToolConnected(toolName string) bool {
	manager, release := s.leaseManager()
	defer release()
	if manager == nil {
		return false
	}
	return manager.ToolConnected(toolName)
}

// ListToolSpecs 列出共享管理器当前可用的工具。
func (s *Service) ListToolSpecs() []ToolSpec {
	manager, release := s.leaseManager()
	defer release()
	if manager == nil {
		return nil
	}
	return manager.ToolSpecs()
}

// ToolOptions 返回 MCP 工具对应的 llm.ToolOption 列表。
func (s *Service) ToolOptions() []llm.ToolOption {
	manager, release := s.leaseManager()
	defer release()
	if manager == nil {
		return nil
	}
	return manager.ToolOptions()
}

// CallToolInvocation 调用共享 MCP 工具，并保留聊天执行上下文用于审计。
func (s *Service) CallToolInvocation(ctx context.Context, invocation ToolCallRequest, chatSessionID, streamID string) *ToolExecutionResult {
	var result *ToolExecutionResult
	manager, release := s.leaseManager()
	if manager == nil {
		result = &ToolExecutionResult{
			ToolName:     invocation.ToolName,
			Success:      false,
			ErrorMessage: "MCP 共享服务尚未连接任何服务器",
		}
	} else {
		result = manager.CallToolRequest(ctx, invocation)
	}
	release()

	if result.Metadata == nil {
		result.Metadata = map[string]any{}
	}
	// 兜底脱敏：调用方（provider / 插件 / WebUI）拿到的错误文本一律是脱敏后的版本，
	// 避免凭据从这里流向模型或日志。
	if result.ErrorMessage != "" {
		result.ErrorMessage = RedactSecrets(result.ErrorMessage)
	}
	if chatSessionID != "" {
		if _, ok := result.Metadata["chat_session_id"]; !ok {
			result.Metadata["chat_session_id"] = chatSessionID
		}
	}
	if streamID != "" {
		if _, ok := result.Metadata["chat_stream_id"]; !ok {
			result.Metadata["chat_stream_id"] = streamID
		}
	}
	return result
}

// ReadResource 通过共享管理器读取资源。
func (s *Service) ReadResource(ctx context.Context, uri string) (json.RawMessage, error) {
	manager, release := s.leaseManager()
	defer release()
	if manager == nil {
		return nil, ErrNotConnected
	}
	return manager.ReadResource(ctx, uri)
}

// GetPrompt 通过共享管理器读取 Prompt。
func (s *Service) GetPrompt(ctx context.Context, name string, args map[string]string) (*PromptsGetResult, error) {
	manager, release := s.leaseManager()
	defer release()
	if manager == nil {
		return nil, ErrNotConnected
	}
	return manager.GetPrompt(ctx, name, args)
}

// GetStatusSnapshot 返回线程安全的当前状态。
//
// ⚠️ 不能只返回缓存：Manager 的连接状态会在生命周期中变化（例如断连）；
// WebUI 与上层读取的是 Service 的快照 ⇒ 缓存不刷新就会显示陈旧状态。
// 当前 Manager 存在时直接取实时快照；closed / no manager 时保留关停语义。
func (s *Service) GetStatusSnapshot() Status {
	s.mu.Lock()
	manager := s.manager
	s.mu.Unlock()
	if manager != nil {
		return manager.GetStatusSnapshot()
	}
	s.statusMu.RLock()
	defer s.statusMu.RUnlock()
	out := s.status
	out.Servers = append([]ServerStatus{}, s.status.Servers...)
	return out
}

// updateStatus 更新状态快照并通知监听器。
func (s *Service) updateStatus(status Status, initialized bool) {
	if initialized {
		status.Initialized = true
	}
	s.statusMu.Lock()
	s.status = status
	listeners := append([]func(Status){}, s.listeners...)
	s.statusMu.Unlock()
	for _, fn := range listeners {
		fn(status)
	}
}

// OnStatusChange 注册状态变化监听器（WebUI 轮询接口可用）。
func (s *Service) OnStatusChange(fn func(Status)) {
	s.statusMu.Lock()
	s.listeners = append(s.listeners, fn)
	s.statusMu.Unlock()
}

// Close 关闭当前及已退休的全部管理器。
func (s *Service) Close() error {
	s.mu.Lock()
	managers := make([]*Manager, 0, len(s.retiredManagers)+1)
	for manager := range s.retiredManagers {
		managers = append(managers, manager)
	}
	s.retiredManagers = map[*Manager]struct{}{}
	if s.manager != nil {
		managers = append(managers, s.manager)
		s.manager = nil
	}
	s.sig = ""
	s.closed = true
	s.mu.Unlock()

	var firstErr error
	for _, manager := range managers {
		if err := manager.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.updateStatus(Status{Initialized: false, Servers: []ServerStatus{}}, false)
	return firstErr
}

// TestConnectionResult 是一次性连接测试结果，对应 MCPConnectionTestResponse。
type TestConnectionResult struct {
	Success         bool          `json:"success"`
	Error           string        `json:"error"`
	ProtocolVersion string        `json:"protocol_version"`
	Tools           []ToolPreview `json:"tools"`
}

// ToolPreview 是测试连接发现的工具摘要。
type ToolPreview struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	ReadOnly    *bool  `json:"read_only"`
	Destructive *bool  `json:"destructive"`
}

// TestConnection 使用草稿配置建立一次性连接，发现工具后立即释放资源。
//
// 对应 Python 版 /mcp/test 端点逻辑。
func TestConnection(ctx context.Context, server config.MCPServerItemConfig) TestConnectionResult {
	payload := server
	payload.Enabled = true
	runtimeCfg := BuildServerRuntimeConfig(payload)

	timeout := runtimeCfg.HTTPTimeout() + 5*time.Second
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	if timeout > 30*time.Second {
		timeout = 30 * time.Second
	}
	testCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn := NewConnection(runtimeCfg, BuildClientRuntimeConfig(config.MCPConfig{}), nil, false)
	if err := conn.Connect(testCtx); err != nil {
		_ = conn.Close()
		message := conn.LastError()
		if message == "" {
			message = err.Error()
		}
		if isTimeout(testCtx) {
			message = "连接测试超时，已终止"
		}
		return TestConnectionResult{Success: false, Error: message, Tools: []ToolPreview{}}
	}

	tools := make([]ToolPreview, 0, len(conn.Tools()))
	for _, tool := range conn.Tools() {
		annotation := BuildToolAnnotation(tool.Annotations)
		title := tool.Title
		if title == "" && annotation != nil {
			title = annotation.Title
		}
		preview := ToolPreview{
			Name:        tool.Name,
			Title:       title,
			Description: tool.Description,
		}
		if annotation != nil {
			preview.ReadOnly = annotation.ReadOnly
			preview.Destructive = annotation.Destructive
		}
		tools = append(tools, preview)
	}
	result := TestConnectionResult{
		Success:         true,
		ProtocolVersion: conn.ProtocolVersion(),
		Tools:           tools,
	}
	_ = conn.Close()
	return result
}

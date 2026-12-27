package mcp

// 本文件实现 MCP 工具调用的信任闸门（骨架）。
//
// 为什么需要：MCP 服务器是**第三方进程**，它声明的工具可能写文件、发请求、
// 删数据。一旦把这类工具直接交给模型，就等于把宿主的能力提升到第三方手里。
// 参考实现（Hermes tools/mcp_tool_handlers.py）的口径是：
//   - 明确标注 readOnlyHint=true 的工具 → 直通；
//   - 标注 destructiveHint=true 的工具 → 需要授权；
//   - **缺注解**的工具 → 需要授权（fail closed：缺注解不等于安全）。
//
// 本实现按**会话**记录授权：
//   - 授权一次后，同一会话内该工具的后续调用直通；
//   - 不同会话互不共享授权；
//   - 会话结束调用 ResetSession 后授权即失效。
//
// 线程安全：并发调用共享同一个闸门。

import (
	"fmt"
	"strings"
	"sync"
)

// TrustGate 是 MCP 工具调用的信任闸门。
type TrustGate struct {
	mu sync.Mutex
	// granted 记录"会话 ID → 已授权工具名集合"。
	granted map[string]map[string]bool
	// readOnlyAllowlist 是"明确视为只读"的工具名白名单。
	//
	// 有些 MCP 服务器不发送 annotations，但工具本身是安全的（例如纯查询类）。
	// 这类工具可以由运维显式加进白名单，而不是靠"缺注解就放行"来绕过闸门。
	readOnlyAllowlist map[string]bool
}

// NewTrustGate 创建信任闸门。
func NewTrustGate() *TrustGate {
	return &TrustGate{
		granted:           map[string]map[string]bool{},
		readOnlyAllowlist: map[string]bool{},
	}
}

// SetReadOnlyAllowlist 设置只读白名单（覆盖式）。
//
// 白名单里的工具视为只读，直接放行；其余工具按注解判定。
func (g *TrustGate) SetReadOnlyAllowlist(names []string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.readOnlyAllowlist = make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name != "" {
			g.readOnlyAllowlist[name] = true
		}
	}
}

// IsReadOnly 判断工具是否可以直接调用。
//
// 判定顺序：注解 readOnly=true → 只读白名单 → 否则不是只读。
// 注意：readOnly 显式为 false 时**不算**只读（要靠白名单）。
func (g *TrustGate) IsReadOnly(toolName string, annotation *ToolAnnotation) bool {
	if g == nil {
		return false
	}
	if annotation != nil && annotation.ReadOnly != nil && *annotation.ReadOnly {
		return true
	}
	toolName = strings.TrimSpace(toolName)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.readOnlyAllowlist[toolName]
}

// IsAuthorized 判断该会话是否已授权该工具。
func (g *TrustGate) IsAuthorized(sessionID, toolName string) bool {
	if g == nil {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	toolName = strings.TrimSpace(toolName)
	if sessionID == "" || toolName == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.granted[sessionID][toolName]
}

// Authorize 记录一次授权：此后该会话内对该工具的调用直通。
//
// 会话 ID 为空时**不记录**（fail closed）：没有会话上下文就没有授权边界，
// 放行等于对所有会话生效。
func (g *TrustGate) Authorize(sessionID, toolName string) {
	if g == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	toolName = strings.TrimSpace(toolName)
	if sessionID == "" || toolName == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.granted == nil {
		g.granted = map[string]map[string]bool{}
	}
	set, ok := g.granted[sessionID]
	if !ok {
		set = map[string]bool{}
		g.granted[sessionID] = set
	}
	set[toolName] = true
}

// ResetSession 清掉某会话的全部授权（会话结束即失效）。
func (g *TrustGate) ResetSession(sessionID string) {
	if g == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.granted, sessionID)
}

// Check 判断该工具在给定会话下能否直接调用。
//
// 返回 nil 表示可以调用；否则返回一个明确指出"需要授权"的错误（带工具名）。
func (g *TrustGate) Check(sessionID, toolName string, annotation *ToolAnnotation) error {
	if g == nil {
		return fmt.Errorf("MCP 工具 %s 需要授权后才能调用（当前未启用信任闸门）", toolName)
	}
	if g.IsReadOnly(toolName, annotation) {
		return nil
	}
	if g.IsAuthorized(sessionID, toolName) {
		return nil
	}
	return fmt.Errorf("MCP 工具 %s 需要授权后才能调用（当前会话尚未授权该工具）", toolName)
}

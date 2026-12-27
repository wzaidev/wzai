// Package agent 移植 Python 版 src/agent 下的外接 ACP Agent 接口。
//
// 文件对应关系：
//   - acp.go / jsonrpc.go / framing.go / transport.go ↔ acp.py（ACP v1 NDJSON 连接）
//   - service.go                                      ↔ service.py（任务队列与生命周期）
//   - planner.go / planner_state.go                   ↔ planner.py / planner_state.py
//   - history.go                                      ↔ history.py（执行记录）
//   - images.go                                       ↔ images.py（双向附图）
//   - messaging.go                                    ↔ messaging.py（消息适配）
//   - mcp_server.go                                   ↔ mcp_server.py（工具服务）
//   - provider.go                                     ↔ provider.py（传话工具）
//
// Go 版把 Python 的 asyncio 协程替换为 goroutine + channel；连接层抽象为
// Transport 接口，便于用内存管道在测试中驱动，不依赖真实子进程。
package agent

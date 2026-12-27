// Package runtime 是 wzai Go 版插件运行时（Host 侧）。
//
// 对应 Python 版 src/plugin_runtime/*：
//   - integration.py         -> integration.go（PluginRuntimeManager）
//   - host/supervisor.py     -> host_subprocess.go（SubprocessHost，子进程监督器）
//   - host/component_registry.py -> component_registry.go（组件注册中心）
//   - host/hook_dispatcher.py    -> hook_dispatcher.go（命名 Hook 分发）
//   - host/hook_spec_registry.py -> hook_spec.go（Hook 规格注册中心）
//   - host/event_dispatcher.py   -> event_bridge.go（事件桥接）
//   - runner/manifest_validator.py -> manifest.go（Manifest v2 校验）
//   - runner/plugin_paths.py       -> plugin_paths.go（插件路径分配）
//   - runner/plugin_enabled.py     -> manifest.go（IsPluginDisabled）
//   - runner/rpc_client.py         -> protocol 包（双向 RPC 连接）
//   - transport/*                  -> transport 包（stdio / TCP 帧连接）
//   - runner/runner_main.py        -> runner 包（Runner 主循环，可被 cmd 调起）
//   - compat_policy.py / usage_tracker.py / upload_store.py / config_widgets.py /
//     webui_schema.py / tool_provider.py / component_query.py / hook_payloads.py /
//     hook_schema_utils.py 一一对应同名 Go 文件。
//
// # Host ↔ Runner 子进程协议（length-prefixed JSON line）
//
// Go 版不再使用 MsgPack + UDS，而是统一使用「长度前缀 JSON 行」协议，
// 默认承载在子进程的 stdin/stdout 上（也可承载在 TCP 流上）：
//
//   - 每一帧 = 4 字节大端无符号长度前缀 + 等长的 UTF-8 JSON 对象负载；
//     长度只计 JSON 负载，不含前缀自身；单帧上限 16 MiB
//     （与 Python 版 transport/base.py 的 FRAME_HEADER_SIZE/MAX_FRAME_SIZE 一致）。
//     超过上限的帧在**读取负载之前**就被拒绝（错误为 ErrFrameTooLarge），
//     不会因为一个帧头就把整个负载缓冲进内存。
//
//   - 写入与「补齐负载」各有 **30s** 的默认上限
//     （FrameWriteTimeout / FrameReadTimeout），可用 Conn.SetTimeouts 调整：
//
//   - 写帧 30s：插件通道是本地的（进程内 / 管道），正常情况下 30s 绰绰有余；
//     而一个卡住不读的插件如果让它无限挂着，宿主就多一条永久卡死的协程
//     （RPCConn.Call 的超时定时器是在发送之后才创建的，救不了发送阶段）。
//
//   - 补齐负载 30s：帧头声明了 N 字节、对端却发不完（截断帧）属于协议违例，
//     不能无限期占住接收循环。帧头的读取**不加**超时 —— 帧连接是长驻的，
//     对端可能很久才发下一帧。
//
//     注意：超时只在底层流支持 deadline 时才生效；Windows 上子进程的
//     stdin/stdout 管道不支持（os.ErrNoDeadline），那种通道退化为无超时。
//
//   - JSON 负载统一为 Envelope 信封（见 protocol/envelope.go）：
//
//     {
//     "protocol_version": "1.0.0",
//     "request_id": 1,                      // 单调递增 int64
//     "message_type": "request|response|broadcast",
//     "method": "plugin.invoke_tool",       // RPC 方法名
//     "plugin_id": "github.author.plugin",  // 目标插件 ID
//     "timestamp_ms": 1730000000000,
//     "timeout_ms": 30000,
//     "payload": { ... },                   // 业务数据
//     "error": {"code": "E_TIMEOUT", "message": "...", "details": {}}  // 仅 response
//     }
//
//   - request 必须由对端回一个 request_id 相同的 response；
//     broadcast 是单向通知，不等待响应。
//
//   - 连接是全双工的：Host 与 Runner 都可以发起 request（对应 Python 版
//     RPCClient/TCPServer 双向方法注册的语义）。
//
// # 方法约定
//
// Runner → Host：
//   - runner.hello                握手（payload: runner_id/sdk_version/session_token）
//   - runner.ready                就绪（payload: loaded_plugins/failed_plugins/...）
//   - plugin.register_components  组件注册（payload: plugin_id/components/...）
//   - plugin.unregister_plugin    插件注销
//   - runner.log_batch            日志批量上报
//   - cap.*                       能力调用（Host 未注册实现时返回 E_CAPABILITY_DENIED）
//
// Host → Runner：
//   - plugin.emit_event           事件分发（payload: event_type/message/...）
//   - plugin.invoke_hook          命名 Hook 调用
//   - plugin.invoke_tool          工具调用
//   - plugin.invoke_command       命令调用
//   - plugin.health               健康检查
//   - plugin.config_updated       配置热重载通知
//   - plugin.shutdown             请求 Runner 排空并退出
//
// # 环境变量
//
// 子进程通过环境变量接收本次会话参数（与 Python 版 plugin_runtime/__init__.py 一致），
// 见 env.go。WZAI_IPC_ADDRESS 取值 "stdio" 时使用 stdin/stdout，否则按
// "host:port" 解析为 TCP。
//
// 变量名统一为 `WZAI_` 前缀；旧前缀（`MAIBOT_`）作为**弃用别名**仍然可读，
// 兼容逻辑见 env_compat.go —— 宿主注入子进程时**新旧两套都注入**。
package runtime

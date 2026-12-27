// Package computer 提供电脑沙盒：受控命令执行与文件工具。
//
// 对应 Python 版 src/computer/*：
//   - config.py   → config.go（Shell 解析与默认参数）
//   - actions.py  → actions.go（执行前的命令校验：禁止列表 + 允许列表）
//   - bridge.py   → bridge.go（命令执行内核：工作目录、超时、输出截断）
//   - service.py  → service.go（生命周期、可用性判断、runtime.json 状态持久化）
//   - provider.py → tools.go（向 contracts.ToolRegistry 注册 run_command 等工具）
//
// Python 版通过 wsb.exe 驱动 Windows Sandbox 做图形界面自动化；
// Go 版不依赖 Windows Sandbox，而是在 data/computer/workspace 工作目录内
// 执行受控命令，并拒绝破坏性操作，达到同样的“隔离 + 可审计”目标。
package computer

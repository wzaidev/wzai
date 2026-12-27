// Package desktoppet 移植 Python 版 src/desktop_pet。
//
// 文件对应关系：
//   - todos.go       ↔ todos.py（待办存储）
//   - todo_tools.go  ↔ todo_tools.py（待办工具）
//   - chat_tools.go  ↔ chat_tools.py（主人聊天工具）
//   - service.go     ↔ service.py（生命周期与窗口指令）
//   - hooks.go       ↔ hooks.py（观察型事件）
//   - skins.go       ↔ skins.py（皮肤数据结构）
//   - attachments.go ↔ attachments.py（图文请求数据结构）
//
// Python 版桌宠窗口是独立的 pywebview 子进程；Go 版按任务要求改为
// HTTP 页面 + JSON 接口，窗口渲染由浏览器/前端负责。
package desktoppet

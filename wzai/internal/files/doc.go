// Package files 提供文件服务：内容寻址存储、状态机、会话绑定、回源下载与文本解析。
//
// 对应 Python 版 src/files/*：
//   - models.py     → internal/db 的 FileAsset / FileBinding / FileParse（表名与字段保持一致）
//   - config.py     → internal/config.FilesConfig（enabled/storage_dir/max_upload_mb/retention_hours）
//     以及本包常量（transfer_timeout 等未进 Go 配置的固定上限）
//   - store.py      → store.go（blob 存放、引用校验、文件名归一化、清理）
//   - service.py    → service.go / text.go（注册、绑定、读取、打开、回源、文本解析、启停）
//   - network.py    → network.go（回源 URL 校验、大小限制、内容类型嗅探）
//   - http.py       → 传输路由由 internal/webui 挂载（本包提供底层能力，不注册路由）
//   - capability.py → 插件能力层（本包导出的方法即能力原语，后续由插件运行时对接）
//
// 存储布局与 Python 版一致：存储目录下每个文件为 <file_ref>.blob，
// 传输中的半成品为 <file_ref>.part；file_ref 为 32 位十六进制随机串。
package files

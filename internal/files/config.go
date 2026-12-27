// 本文件对应 Python 版 src/files/config.py：
// Go 配置（internal/config.FilesConfig）未覆盖的默认值与固定上限集中在此。
package files

import "time"

// 与 Python 版 FilesConfig 对齐的默认值。
const (
	// DefaultStorageDir 是默认存储目录（相对实例根目录），对应 Go 配置 storage_dir 默认值。
	DefaultStorageDir = "data/files"
	// DefaultMaxUploadMiB 是单文件大小上限（MiB），对应 Python 版 max_file_mib 默认 50。
	DefaultMaxUploadMiB = 50
	// DefaultRetentionHours 是平台回源缓存的保留时长（小时），
	// 对应 Python 版 cache_days（默认 30 天）的 Go 化改写（默认 72 小时）。
	DefaultRetentionHours = 72
)

// Python 版配置中存在、但 Go 版 FilesConfig 未收录的固定上限。
const (
	// maxNameLen 是文件名最大长度，对应 normalize_name 的 255 上限。
	maxNameLen = 255
	// maxTextBytes 是文本解析大小上限（8 MiB），对应 Python 版 max_text_mib 默认值。
	maxTextBytes = 8 << 20
	// transferTimeout 是单次回源传输超时，对应 Python 版 transfer_timeout 默认 120 秒。
	transferTimeout = 120 * time.Second
	// transferGraceSeconds 是清理中断传输时的宽限秒数，对应 cleanup 中 timeout+60。
	transferGraceSeconds = 60
	// cleanupInterval 是周期清理间隔，对应 periodic_file_cleanup 的 60 秒循环。
	cleanupInterval = time.Minute
	// maxConcurrentTransfers 是并发传输/读取上限，对应 max_concurrent_transfers 默认 4。
	maxConcurrentTransfers = 4
	// parserVersion 是文本解析器版本，对应 FileParse.parser_version 默认值 text-v1。
	parserVersion = "text-v1"
)

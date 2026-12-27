package trigger

// 本文件提供 idle_backoff.go 里 nowUnixNano 的平台无关实现。
// 不放在 idle_backoff.go 是为了让该文件保持纯逻辑、可被测试完整覆盖。

import "time"

// nowUnixNano 返回当前 Unix 纳秒时间戳。
func nowUnixNano() int64 { return time.Now().UnixNano() }

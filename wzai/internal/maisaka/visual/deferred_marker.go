package visual

import "sync/atomic"

// fmtDeferredMarker 生成唯一的延迟图片 marker。
var deferredCounter uint64

func fmtDeferredMarker() string {
	n := atomic.AddUint64(&deferredCounter, 1)
	return "deferred-image:" + itoaUint(n)
}

func itoaUint(n uint64) string {
	if n == 0 {
		return "0"
	}
	digits := [20]byte{}
	pos := len(digits)
	for n > 0 {
		pos--
		digits[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[pos:])
}

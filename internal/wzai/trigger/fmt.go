package trigger

import "fmt"

// sprintfFloat 是 formatFloat 的实现，单独放这里以保持 scheduler.go 可读。
func sprintfFloat(format string, v float64) string {
	return fmt.Sprintf(format, v)
}

// formatFloat1 格式化一个 float 参数。
func formatFloat1(format string, v float64) string { return fmt.Sprintf(format, v) }

// formatFloat2 格式化一个 float 与一个字符串参数。
func formatFloat2(format string, v float64, s string) string { return fmt.Sprintf(format, v, s) }

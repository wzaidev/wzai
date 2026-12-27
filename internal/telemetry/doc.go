// Package telemetry 提供遥测心跳与统计上传。
//
// 对应 Python 版：
//   - src/common/remote.py                        → remote.go（心跳/统计任务与 HTTP 上报）
//   - src/services/telemetry_platform_service.py  → platforms.go（接入平台列表）
//   - src/services/telemetry_stats_service.py     → stats.go（载荷构建）
//
// 与 Python 版不同，Go 版上报的载荷只包含计数器：
// 运行秒数、消息数、会话数、版本号与平台列表，绝不包含任何消息文本。
// 是否上报由 config.Telemetry.Enable 控制（默认关闭）。
package telemetry

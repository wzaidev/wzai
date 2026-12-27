// Package maisaka 是 wzai 的推理引擎 Maisaka。
//
// 对应 Python 版 src/maisaka：
//   - 推理循环（build context → planner/replyer → parse tool calls → execute → feed back → reply/wait/stop）
//   - 内置工具（reply、send_emoji、query_memory、query_image_memory、query_person_profile、
//     subagent、tool_search、wait、stop、read_tool_result、view_forward_message、show_emoji_list）
//   - 上下文窗口管理与压缩
//   - 触发门（动态门控、空闲退避、回复概率、调度器）
//   - 专注模式、引用计数、注意力漂移、监控事件、工具结果整理/暂存、视觉辅助
//
// 跨模块边界（chat、services、platformio、plugin 等）通过本包定义的接口与
// internal/contracts 中的接口接入，避免循环依赖。
package maisaka

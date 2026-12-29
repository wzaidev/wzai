package tools

// 本文件移植各内置工具的 handle_tool 实现。
//
// Go 版本把真实的发送/记忆/表情加载通过 RuntimeContext 的接口委托出去，
// 保留参数校验、结果构造与错误处理逻辑与 Python 版一致。

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// HandleWait 执行 wait 内置工具。
func HandleWait(ctx *RuntimeContext, inv Invocation) Result {
	seconds := ParseWaitArgs(inv.Arguments)
	return BuildSuccess("wait", fmt.Sprintf("当前对话循环进入等待状态，最多等待 %d 秒。连续 wait 次数已记录。", seconds), nil, map[string]any{
		"pause_execution": true,
	})
}

// HandleStop 执行 stop 内置工具。
func HandleStop(ctx *RuntimeContext, inv Invocation) Result {
	return BuildSuccess("stop", "已结束本轮思考，等待新消息。", nil, map[string]any{"pause_execution": true})
}

// HandleToolSearch 执行 tool_search 内置工具。
//
// 结果里必须给出**可调用的名字 + 参数说明** —— 否则模型搜到了也调不了，
// 那就是"工具从清单里消失 + 检索也调不到" = 功能净损失。
func HandleToolSearch(ctx *RuntimeContext, inv Invocation) Result {
	options := NormalizeToolSearchOptions(ctx.ToolSearch)
	query, limit, err := ParseToolSearchArgs(inv.Arguments, options)
	if err != nil {
		return BuildFailure("tool_search", err.Error(), nil, nil)
	}
	if ctx.ToolRegistry == nil {
		return BuildFailure("tool_search", "deferred tools 注册表尚未初始化。", nil, nil)
	}
	matched := ctx.ToolRegistry.Search(query, limit)
	names := make([]string, 0, len(matched))
	for _, spec := range matched {
		names = append(names, spec.Name)
	}
	discovered := ctx.ToolRegistry.Discover(names)
	structured := map[string]any{
		"query":                       query,
		"matched_tool_names":          names,
		"newly_discovered_tool_names": discovered,
	}
	if len(names) == 0 {
		return BuildSuccess("tool_search", "未找到匹配的 deferred tools，请尝试更完整的工具名、前缀或其他关键词。", structured, nil)
	}
	lines := []string{fmt.Sprintf("已找到 %d 个 deferred tools。用 tool_call 调用它们（参数如下）：", len(names))}
	discoveredSet := make(map[string]struct{}, len(discovered))
	for _, n := range discovered {
		discoveredSet[n] = struct{}{}
	}
	for _, n := range names {
		suffix := "（此前已发现）"
		if _, isNew := discoveredSet[n]; isNew {
			suffix = "（本次新发现）"
		}
		lines = append(lines, fmt.Sprintf("- %s%s", n, suffix))
		if spec, ok := ctx.ToolRegistry.Get(n); ok {
			if desc := strings.TrimSpace(spec.Description); desc != "" {
				lines = append(lines, "  说明："+desc)
			}
			if params := describeToolParameters(spec.Parameters); params != "" {
				lines = append(lines, "  参数："+params)
			}
		}
	}
	return BuildSuccess("tool_search", strings.Join(lines, "\n"), structured, map[string]any{
		"matched_tool_names":          names,
		"newly_discovered_tool_names": discovered,
	})
}

// DescribeToolParameters 是参数摘要的公开入口（deferred 目录清单使用）。
func DescribeToolParameters(parameters map[string]any) string {
	return describeToolParameters(parameters)
}

// describeToolParameters 把 JSON Schema 压成一行参数说明。
//
// 形如 "q(string,必填), limit(integer)" —— 模型据此拼 tool_call 的 arguments ✓。
func describeToolParameters(parameters map[string]any) string {
	if len(parameters) == 0 {
		return ""
	}
	props, ok := parameters["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return ""
	}
	required := map[string]bool{}
	if list, ok := parameters["required"].([]string); ok {
		for _, name := range list {
			required[name] = true
		}
	}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		prop, _ := props[name].(map[string]any)
		kind, _ := prop["type"].(string)
		if kind == "" {
			kind = "any"
		}
		if required[name] {
			kind += ",必填"
		}
		parts = append(parts, fmt.Sprintf("%s(%s)", name, kind))
	}
	return strings.Join(parts, ", ")
}

// HandleToolCall 执行 tool_call 内置工具：显式调用一个 deferred 工具。
//
// 只允许调用**目录里登记过**的工具（否则 tool_call 就成了万能入口，
// 绕过了"先检索再调用"的语义）。
//
// 执行走运行时的统一出口：authz 判定、信任闸门、人工授权、错误回灌格式
// 全部沿用同一套口径 ✓。
func HandleToolCall(ctx *RuntimeContext, inv Invocation) Result {
	name, arguments, err := ParseToolCallArgs(inv.Arguments)
	if err != nil {
		return BuildFailure("tool_call", err.Error(), nil, nil)
	}
	if ctx.ToolRegistry == nil {
		return BuildFailure("tool_call", "deferred tools 注册表尚未初始化。", nil, nil)
	}
	spec, ok := ctx.ToolRegistry.Get(name)
	if !ok {
		return BuildFailure("tool_call",
			fmt.Sprintf("工具 %s 不在 deferred 目录里：请先用 tool_search 找到它，再按返回的参数说明调用。", name),
			nil, nil)
	}
	// 调用前按 tool_search 已返回的 schema 校验参数：缺参/错型不派发，
	// 否则 MCP/插件的 opaque error 会让模型在盲调用中反复试错。
	if err := ValidateDeferredCallArguments(spec, arguments); err != nil {
		return BuildFailure("tool_call",
			fmt.Sprintf("工具 %s 参数校验失败：%v。工具没有被调用，请修正 arguments 后重试。", name, err),
			nil, map[string]any{"tool_name": name, "validation_failed": true})
	}
	if ctx.DeferredToolInvoker == nil {
		return BuildFailure("tool_call", "deferred 工具执行入口不可用。", nil, nil)
	}
	output := ctx.DeferredToolInvoker.InvokeDeferredTool(context.Background(), name, arguments)
	return BuildSuccess("tool_call", output, nil, map[string]any{"tool_name": name})
}

// HandleReadToolResult 执行 read_tool_result。
func HandleReadToolResult(ctx *RuntimeContext, inv Invocation) Result {
	resultID := strings.TrimSpace(getString(inv.Arguments, "result_id"))
	if resultID == "" {
		return BuildFailure("read_tool_result", "read_tool_result 需要提供 result_id。", nil, nil)
	}
	if ctx.ToolResultStore == nil {
		return BuildFailure("read_tool_result", "工具结果暂存不可用。", nil, nil)
	}
	stored, ok := ctx.ToolResultStore.Get(ctx.SessionID, resultID)
	if !ok {
		return BuildFailure("read_tool_result", fmt.Sprintf("没有找到编号为 %s 的原始结果：它可能已经过期。需要这部分内容时请重新调用原来的工具。", resultID), nil, nil)
	}
	keyword := strings.TrimSpace(getString(inv.Arguments, "keyword"))
	if keyword != "" {
		return BuildSuccess("read_tool_result", ReadByKeyword(stored, keyword), nil, nil)
	}
	offset := CoerceInt(inv.Arguments["offset"], 0)
	maxChars := clampInt(CoerceInt(inv.Arguments["max_chars"], ReadDefaultMaxChars), 1, ReadMaxCharsLimit)
	return BuildSuccess("read_tool_result", ReadByOffset(stored, offset, maxChars), nil, nil)
}

// HandleViewForwardMessage 执行 view_forward_message（参数校验 + 运行时历史展开）。
func HandleViewForwardMessage(ctx *RuntimeContext, inv Invocation) Result {
	msgID, path, err := ParseViewForwardMessageArgs(inv.Arguments)
	if err != nil {
		return BuildFailure("view_forward_message", err.Error(), nil, nil)
	}
	if ctx == nil || ctx.ForwardMessages == nil {
		return BuildFailure("view_forward_message", "转发消息历史访问不可用。", nil, nil)
	}
	fullContent, err := ctx.ForwardMessages.ViewForwardMessage(msgID, path)
	if err != nil {
		return BuildFailure("view_forward_message", err.Error(), nil, nil)
	}
	if strings.TrimSpace(fullContent) == "" {
		return BuildFailure("view_forward_message", fmt.Sprintf("转发消息内容为空，msg_id=%s", msgID), nil, nil)
	}
	return BuildSuccess("view_forward_message", fullContent, map[string]any{
		"msg_id":       msgID,
		"message_type": "forward",
		"path":         path,
		"full_content": fullContent,
	}, nil)
}

// HandleQueryMemory 执行 query_memory 内置工具。
func HandleQueryMemory(ctx *RuntimeContext, inv Invocation) Result {
	query, mode, limit, personName, timeStart, timeEnd, respectFilter, err := ParseQueryMemoryArgs(inv.Arguments, 5)
	if err != nil {
		return BuildFailure("query_memory", err.Error(), nil, nil)
	}
	if ctx.Memory == nil {
		return BuildFailure("query_memory", "长期记忆检索不可用。", nil, nil)
	}
	opts := map[string]any{
		"mode":           mode,
		"person_name":    personName,
		"time_start":     timeStart,
		"time_end":       timeEnd,
		"respect_filter": respectFilter,
		"platform":       ctx.Platform,
	}
	// 守嘴：把当前发言场合带进检索选项——群聊场合召回不到私聊内容。
	if aud, ok := ctx.Audience(); ok {
		opts["_visibility_audience"] = aud
	}
	result, searchErr := ctx.Memory.Search(context.Background(), query, limit, mode, opts)
	if searchErr != nil {
		return BuildFailure("query_memory", fmt.Sprintf("长期记忆检索失败：%s", searchErr.Error()), nil, nil)
	}
	structured := map[string]any{
		"query":            query,
		"mode":             mode,
		"limit":            limit,
		"person_name":      personName,
		"time_start":       timeStart,
		"time_end":         timeEnd,
		"respect_filter":   respectFilter,
		"fallback_applied": false,
	}
	if !result.Success {
		errMsg := result.Error
		if errMsg == "" {
			errMsg = "长期记忆检索失败。"
		}
		return BuildFailure("query_memory", errMsg, structured, nil)
	}
	content := buildMemorySuccessContent(result, limit)
	content = buildMemoryResultPreview(result, content, ctx.SessionID, limit, "", ctx.ToolResultStore)
	return BuildSuccess("query_memory", content, structured, nil)
}

// HandleQueryImageMemory 执行 query_image_memory 内置工具。
func HandleQueryImageMemory(ctx *RuntimeContext, inv Invocation) Result {
	messageID, componentPath, limit, err := ParseQueryImageMemoryArgs(inv.Arguments)
	if err != nil {
		return BuildFailure("query_image_memory", err.Error(), nil, nil)
	}
	if ctx.ImageMemory == nil {
		return BuildFailure("query_image_memory", "图片记忆检索不可用。", nil, nil)
	}
	result, searchErr := ctx.ImageMemory.Search(context.Background(), messageID, componentPath, limit)
	if searchErr != nil {
		return BuildFailure("query_image_memory", fmt.Sprintf("图片记忆检索失败：%s", searchErr.Error()), nil, nil)
	}
	if !result.Success && result.Error != "" {
		return BuildFailure("query_image_memory", result.Error, nil, nil)
	}
	lines := make([]string, 0, len(result.Hits))
	for i, hit := range result.Hits {
		kind := "相似图片"
		if hit.MatchKind == "exact_hash" {
			kind = "同一图片"
		}
		lines = append(lines, fmt.Sprintf("%d. %s，相似度 %.3f", i+1, kind, hit.Similarity))
		for _, obs := range hit.Observations {
			lines = append(lines, "   图片认知："+obs)
		}
		for _, mem := range hit.RelatedMemories {
			lines = append(lines, "   关联记忆："+mem)
		}
	}
	content := "没有找到同图或达到阈值的相似图片记录。"
	if len(lines) > 0 {
		content = strings.Join(lines, "\n")
	}
	return BuildSuccess("query_image_memory", content, nil, nil)
}

// HandleQueryPersonProfile 执行 query_person_profile 内置工具。
func HandleQueryPersonProfile(ctx *RuntimeContext, inv Invocation) Result {
	personID, personName, limit, err := ParseQueryPersonProfileArgs(inv.Arguments)
	if err != nil {
		return BuildFailure("query_person_profile", err.Error(), nil, nil)
	}
	if ctx.PersonProfile == nil {
		return BuildFailure("query_person_profile", "人物画像查询不可用。", nil, nil)
	}
	result, queryErr := ctx.PersonProfile.Query(context.Background(), personID, personName, limit)
	if queryErr != nil {
		return BuildFailure("query_person_profile", fmt.Sprintf("人物画像查询失败：%s", queryErr.Error()), nil, nil)
	}
	structured := map[string]any{
		"success":             result.Success,
		"summary":             result.ProfileText,
		"traits":              ExtractProfileTraits(result.ProfileText),
		"person_id":           result.PersonID,
		"person_name":         result.PersonName,
		"profile_source":      result.ProfileSource,
		"has_manual_override": result.HasManualOverride,
		"from_cache":          result.FromCache,
		"limit":               limit,
	}
	if !result.Success {
		errMsg := result.Error
		if errMsg == "" {
			errMsg = "未找到人物画像。"
		}
		return BuildFailure("query_person_profile", errMsg, structured, nil)
	}
	profileText := result.ProfileText
	if profileText == "" {
		profileText = "未找到可用的人物画像。"
	}
	return BuildSuccess("query_person_profile", profileText, structured, nil)
}

// HandleSendEmoji 执行 send_emoji（参数校验；实际选择由 runtime 子代理完成）。
func HandleSendEmoji(ctx *RuntimeContext, inv Invocation) Result {
	if ctx.Emoji == nil {
		return BuildFailure("send_emoji", "表情包系统不可用。", nil, nil)
	}
	available := ctx.Emoji.Available()
	if len(available) == 0 {
		return BuildFailure("send_emoji", "当前表情包库中没有可用表情。", nil, nil)
	}
	// 真实的拼图生成与子代理选择由 runtime 实现；这里返回可用数量供测试。
	return BuildSuccess("send_emoji", fmt.Sprintf("表情包发送已触发，候选 %d 张。", len(available)), map[string]any{
		"candidate_count": len(available),
	}, nil)
}

// HandleShowEmojiList 执行 show_emoji_list（参数校验；拼图由 runtime 生成）。
func HandleShowEmojiList(ctx *RuntimeContext, inv Invocation) Result {
	if ctx.Emoji == nil {
		return BuildFailure("show_emoji_list", "表情包系统不可用。", nil, nil)
	}
	available := ctx.Emoji.Available()
	if len(available) == 0 {
		return BuildFailure("show_emoji_list", "当前表情包库中没有可用表情。", nil, nil)
	}
	return BuildSuccess("show_emoji_list", fmt.Sprintf("表情包选择图已生成，候选 %d 张。", len(available)), nil, nil)
}

// HandleReply 执行 reply（参数校验；正文生成与发送由 runtime 完成）。
func HandleReply(ctx *RuntimeContext, inv Invocation) Result {
	args, argErr := NormalizeReplyArguments(inv.Arguments)
	if argErr != "" {
		return BuildFailure("reply", argErr, nil, nil)
	}
	replyReference := strings.TrimSpace(getString(args, "reply_reference"))
	if replyReference == "" {
		return BuildFailure("reply", "reply 工具必须提供非空字符串 `reply_reference`，请填写本次回复的上下文关键信息与回复方向后重新调用。", nil, nil)
	}
	targetMessageID := strings.TrimSpace(getString(args, "msg_id"))
	if targetMessageID == "" {
		return BuildFailure("reply", "reply 工具需要提供有效的 `msg_id` 参数。", nil, nil)
	}
	// 真实的正文生成、引用决策与分段发送由 runtime 的 reply 执行链路完成。
	return BuildSuccess("reply", "回复已生成并向当前会话发送。", map[string]any{
		"msg_id":          targetMessageID,
		"reply_reference": replyReference,
	}, nil)
}

// HandleSubagent 执行 subagent（参数校验；运行由 runtime 完成）。
//
// 两种形态：
//   - **同步**（默认）：跑完子代理，把结论直接回给模型；
//   - **后台**（ctx.SubAgentTasks 非 nil 且 BackgroundSubagent 打开）：
//     登记任务后**立即返回任务 id**，结论在任务结束时通过延迟队列
//     在**下一轮**以 "[子代理完成]" 出现（对应 Hermes 的后台委派）。
func HandleSubagent(ctx *RuntimeContext, inv Invocation) Result {
	task, toolNames, err := ParseSubagentArgs(inv.Arguments)
	if err != nil {
		return BuildFailure("subagent", err.Error(), nil, nil)
	}
	if ctx.SubAgentRunner == nil {
		return BuildFailure("subagent", "子代理运行器不可用。", nil, nil)
	}
	// 过滤掉禁止工具。
	granted := make([]string, 0, len(toolNames))
	rejected := make([]string, 0)
	for _, name := range toolNames {
		if _, forbidden := SubagentForbiddenTools[name]; forbidden {
			rejected = append(rejected, name)
			continue
		}
		granted = append(granted, name)
	}
	if len(granted) == 0 {
		return BuildFailure("subagent", fmt.Sprintf("没有可以授权给子代理的工具：%s 不存在，或属于只能由你自己调用的工具。", strings.Join(rejected, "、")), nil, nil)
	}
	// 后台形态：登记任务后立即返回任务 id，不阻塞当前回合。
	//
	// ⚠️ 开关没打开时**保持同步**（默认行为不变）。
	if ctx.BackgroundSubagent && ctx.SubAgentTasks != nil {
		bgCtx := ctx.RunCtx
		if bgCtx == nil {
			bgCtx = context.Background()
		}
		taskID, startErr := ctx.SubAgentTasks.Start(bgCtx, "", task, granted, ctx.SubAgentRunner, ctx.SubAgentResultSink)
		if startErr != nil {
			return BuildFailure("subagent", fmt.Sprintf("后台子代理任务登记失败：%s", startErr.Error()), nil, nil)
		}
		return BuildSuccess("subagent", fmt.Sprintf("子代理已在后台运行，任务 id：%s。结论会在任务结束时作为一条 [子代理完成] 消息送回给你，中间过程不会进入你的上下文。需要时用 subagent_status 查看进度，用 subagent_stop 终止不再需要的任务。", taskID), map[string]any{
			"task_id":        taskID,
			"background":     true,
			"granted_tools":  granted,
			"rejected_tools": rejected,
		}, nil)
	}
	// 同步子代理必须继承本次工具执行的上下文：运行时停止 / 回合取消要能
	// 传导进去。此前这里写死 context.Background() ⇒ 取消了也停不下来，
	// 一个慢子代理会把回合一直拖住。
	runCtx := ctx.RunCtx
	if runCtx == nil {
		runCtx = context.Background()
	}
	outcome, runErr := ctx.SubAgentRunner.Run(runCtx, task, granted)
	if runErr != nil {
		return BuildFailure("subagent", fmt.Sprintf("子代理运行失败：%s", runErr.Error()), nil, nil)
	}
	if outcome.Conclusion == "" {
		return BuildFailure("subagent", "子代理没有给出结论。", map[string]any{
			"tool_usage":    outcome.ToolUsage,
			"granted_tools": granted,
		}, nil)
	}
	return BuildSuccess("subagent", fmt.Sprintf("[子代理结论｜工具使用：%s]\n%s", formatToolUsage(outcome.ToolUsage), outcome.Conclusion), map[string]any{
		"tool_usage":     outcome.ToolUsage,
		"granted_tools":  granted,
		"rejected_tools": rejected,
	}, nil)
}

// HandleSubagentStatus 执行 subagent_status（由 runtime 的任务管理器提供数据）。
//
// 传 task_id 时给出该任务的详情；不传时列出全部任务。
func HandleSubagentStatus(ctx *RuntimeContext, inv Invocation) Result {
	if ctx.SubAgentTasks == nil {
		return BuildFailure("subagent_status", "后台子代理任务不可用。", nil, nil)
	}
	taskID := strings.TrimSpace(getString(inv.Arguments, "task_id"))
	if taskID == "" {
		tasks := ctx.SubAgentTasks.List()
		if len(tasks) == 0 {
			return BuildSuccess("subagent_status", "当前没有后台子代理任务。", nil, nil)
		}
		lines := make([]string, 0, len(tasks))
		structured := make([]any, 0, len(tasks))
		for _, t := range tasks {
			lines = append(lines, formatSubagentTaskLine(t))
			structured = append(structured, map[string]any{
				"task_id":     t.TaskID,
				"status":      string(t.Status),
				"description": t.Description,
				"elapsed_sec": t.ElapsedSec,
			})
		}
		return BuildSuccess("subagent_status", fmt.Sprintf("当前有 %d 个后台子代理任务：\n%s", len(tasks), strings.Join(lines, "\n")), map[string]any{
			"tasks": structured,
		}, nil)
	}
	task, ok := ctx.SubAgentTasks.Get(taskID)
	if !ok {
		return BuildFailure("subagent_status", fmt.Sprintf("没有 id 为 %s 的子代理任务。", taskID), nil, nil)
	}
	return BuildSuccess("subagent_status", formatSubagentTaskDetail(task), map[string]any{
		"task_id":     task.TaskID,
		"status":      string(task.Status),
		"description": task.Description,
		"conclusion":  task.Conclusion,
		"error":       task.ErrorMessage,
		"tool_usage":  task.ToolUsage,
		"elapsed_sec": task.ElapsedSec,
	}, nil)
}

// HandleSubagentStop 执行 subagent_stop（由 runtime 的任务管理器提供数据）。
func HandleSubagentStop(ctx *RuntimeContext, inv Invocation) Result {
	if ctx.SubAgentTasks == nil {
		return BuildFailure("subagent_stop", "后台子代理任务不可用。", nil, nil)
	}
	taskID := strings.TrimSpace(getString(inv.Arguments, "task_id"))
	if taskID == "" {
		return BuildFailure("subagent_stop", "subagent_stop 需要提供 task_id。", nil, nil)
	}
	if !ctx.SubAgentTasks.Stop(taskID) {
		return BuildFailure("subagent_stop", fmt.Sprintf("没有 id 为 %s 的子代理任务，或它已经结束了。", taskID), nil, nil)
	}
	return BuildSuccess("subagent_stop", fmt.Sprintf("已终止后台子代理任务 %s，它不会再回灌结论。", taskID), map[string]any{
		"task_id": taskID,
		"stopped": true,
	}, nil)
}

// formatSubagentTaskLine 把任务快照格式化成一行（列表用）。
func formatSubagentTaskLine(t SubAgentTaskInfo) string {
	desc := t.Description
	if len([]rune(desc)) > 40 {
		desc = string([]rune(desc)[:40]) + "…"
	}
	return fmt.Sprintf("- %s [%s] %.1fs %s", t.TaskID, t.Status, t.ElapsedSec, desc)
}

// formatSubagentTaskDetail 把任务快照格式化成详情（单任务用）。
func formatSubagentTaskDetail(t SubAgentTaskInfo) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("子代理任务 %s\n状态：%s\n耗时：%.1fs\n任务：%s\n", t.TaskID, t.Status, t.ElapsedSec, t.Description))
	switch t.Status {
	case SubAgentTaskCompleted:
		b.WriteString("结论：\n")
		b.WriteString(t.Conclusion)
	case SubAgentTaskFailed:
		b.WriteString("失败原因：")
		b.WriteString(t.ErrorMessage)
	case SubAgentTaskStopped:
		b.WriteString("任务已被终止，不会回灌结论。")
	default:
		b.WriteString("任务仍在运行。")
	}
	return b.String()
}

// buildMemorySuccessContent 构造 query_memory 成功内容。
func buildMemorySuccessContent(result MemorySearchResult, limit int) string {
	if len(result.Hits) > 0 {
		lines := make([]string, 0, len(result.Hits))
		for i, hit := range result.Hits {
			content := strings.TrimSpace(hit.Content)
			if content == "" {
				continue
			}
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, content))
		}
		if len(lines) > 0 {
			return strings.Join(lines, "\n")
		}
		return "已找到匹配的长期记忆。"
	}
	if result.Filtered {
		return "当前请求被聊天过滤策略跳过，未执行长期记忆检索。"
	}
	return "未找到匹配的长期记忆。"
}

// formatToolUsage 把工具调用次数整理成一行说明。对应 Python 的 format_tool_usage。
func formatToolUsage(usage map[string]int) string {
	if len(usage) == 0 {
		return "未调用工具"
	}
	parts := make([]string, 0, len(usage))
	for name, count := range usage {
		parts = append(parts, fmt.Sprintf("%s×%d", name, count))
	}
	return strings.Join(parts, "、")
}

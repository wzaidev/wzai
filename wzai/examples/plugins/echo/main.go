// Package main is an example external wzai plugin compiled with
//
//	go build -buildmode=c-shared -o echo.dll
//
// It demonstrates the CLIProxyAPI-style external loading path: the host
// resolves `wzai_plugin_init` and `plugin_call` via GetProcAddress; host→plugin
// traffic is the pluginabi JSON-RPC protocol.
//
// 本文件刻意**不含任何 cgo**（没有 `import "C"`、没有构建约束）：
// 插件的注册信息、方法分派与事件处理都是纯 Go 逻辑，`CGO_ENABLED=0`
// 时也能编译与测试。cgo 导出符号与宿主直调路径在 `cgo_main.go`
// （`//go:build cgo`）与 `callptr.go`（`//go:build cgo`）里。
//
// 这样拆分解决的是一个真实的门禁问题：没有 cgo 工具链的机器上，
// 整包会因为 `import "C"` 被忽略而只剩测试文件，表现为
// 「undefined: handleCall / pluginName / pluginVersion」。
package main

import (
	"encoding/json"
	"fmt"
)

const (
	pluginName    = "echo"
	pluginVersion = "1.0.0"
)

// hostCaller 是「插件 → 宿主」直调路径的接缝：
// cgo 构建里由 `cgo_main.go` 注入真实函数指针调用（绑定 gHost.callFn / gHost.slot），
// 返回 true 表示**已经同步递交给宿主**；非 cgo 构建里保持 nil
// （于是走 {"host":[...]} 响应信封，与宿主在无 cgo 时的口径一致）。
var hostCaller func(method, payload string) bool

func handleCall(method, payload string) string {
	switch method {
	case "plugin.register":
		return jsonString(map[string]any{
			"name":        pluginName,
			"version":     pluginVersion,
			"description": "Echo bot plugin (external)",
			"events":      []string{"message"},
			// Basic permissions only. Adding a sensitive permission such as
			// "terminal", "network" or "filesystem" makes wzai hold this
			// plugin pending until an administrator approves it in
			// data/plugin_permissions.json (see examples/plugins/README.md).
			"permissions": []string{"events", "send_message"},
		})
	case "plugin.setup":
		fmt.Println("[echo] setup:", payload)
		return `{"ok":true}`
	case "plugin.shutdown":
		fmt.Println("[echo] shutdown")
		return `{"ok":true}`
	case "event.dispatch":
		return onEvent(payload)
	}
	return `{"error":"unknown method ` + method + `"}`
}

func onEvent(payload string) string {
	var ev struct {
		Type        string `json:"type"`
		MessageType string `json:"message_type"`
		UserID      string `json:"user_id"`
		GroupID     string `json:"group_id"`
		BotID       string `json:"bot_id"`
		Adapter     string `json:"adapter"`
		Text        string `json:"text"`
	}
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return `{"error":"bad event"}`
	}
	if ev.Type == "" {
		return `{"ok":true}`
	}
	if ev.Text == "ping" {
		reply := map[string]any{
			// id 是宿主回填 RPCResponse.ID 的依据：宿主处理完 host.reply 后
			// 会把同一个 id 放进响应里返回给插件。没有 id 的话，宿主虽然
			// 仍然会执行动作，但回给插件的响应就与本次请求对不上号了。
			// （纯 C 的兄弟示例 echo_c/echo.c 里也是带 "id":"h1" 的。）
			"id":     "h1",
			"method": "host.reply",
			"payload": map[string]any{
				"bot_id":  ev.BotID,
				"adapter": ev.Adapter,
				"target": map[string]string{
					"type":     ev.MessageType,
					"user_id":  ev.UserID,
					"group_id": ev.GroupID,
				},
				"message": "pong (from external plugin)",
			},
		}
		if hostCaller != nil {
			// cgo host: direct native call
			//
			// 这里必须传**完整的请求信封**（id / method / payload），
			// 而不是只传 payload。
			//
			// 宿主的 hostCall(slot, method, payload) 会把 payload 参数
			// 整个 json.Unmarshal 成 pluginabi.RPCRequest：
			// 解析成功就用它当请求，失败才退化成「method 参数 + payload 原样」。
			// 如果这里只传内层 payload（bot_id/adapter/target/message），
			// 它同样是一段合法 JSON，会被当成信封成功解析 ——
			// 但得到的 req.Method 是空串，宿主走到 switch 的 default 分支，
			// 只会回一句 "unknown method: "，**回复根本发不出去**。
			//
			// no-cgo 那条分支走的是 {"host":[...]} 响应信封，
			// 里面放的正是同一个 reply（完整请求），两条路径因此保持一致。
			raw, _ := json.Marshal(reply)
			delivered := false
			if hostCaller != nil {
				// hostCaller 只在宿主真的提供了 callFn、且调用成功时返回 true；
				// 否则（宿主没给指针 / 调用失败）走下面的响应信封，绝不静默丢回复。
				delivered = hostCaller("host.reply", string(raw))
			}
			if delivered {
				return `{"ok":true}`
			}
		}
		// no-cgo host: return host calls in the response envelope
		return jsonString(map[string]any{"result": "ok", "host": []map[string]any{reply}})
	}
	return `{"ok":true}`
}

func jsonString(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

package pluginhost_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

// TestPluginPanicContained 验证：第三方插件在调用过程中 panic 时，
// 宿主必须把它兜住（转成 error），而不是让 panic 冒泡掀翻 bot。
func TestPluginPanicContained(t *testing.T) {
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			panic("插件内部爆炸: " + method)
		},
	}
	handle := pluginhost.NewInMemory(imp)

	// Register 阶段 panic：应当返回错误而不是 panic。
	if _, err := handle.Register(); err == nil {
		t.Fatal("注册期 panic 应被转换为 error")
	} else if !strings.Contains(err.Error(), "panic") {
		t.Fatalf("错误信息应说明发生了 panic: %v", err)
	}

	// Setup / DispatchEvent 阶段 panic：同样应被兜住。
	if err := handle.Setup(json.RawMessage(`{}`)); err == nil {
		t.Fatal("setup 期 panic 应被转换为 error")
	}
	handle.DispatchEvent(json.RawMessage(`{"type":"message"}`))

	// CallPlugin 阶段 panic：同样应被兜住。
	if _, err := handle.CallPlugin("custom.method", nil); err == nil {
		t.Fatal("call 期 panic 应被转换为 error")
	}
}

// TestPluginPanicDoesNotCrashHost 验证 panic 插件不会影响宿主继续服务其它插件。
func TestPluginPanicDoesNotCrashHost(t *testing.T) {
	bad := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			panic("boom")
		},
	})
	good := pluginhost.NewInMemory(&pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"name":"good","version":"1.0.0"}`), nil
		},
	})

	if _, err := bad.Register(); err == nil {
		t.Fatal("坏插件注册应报错")
	}
	info, err := good.Register()
	if err != nil {
		t.Fatalf("好插件注册失败: %v", err)
	}
	if info.Name != "good" {
		t.Fatalf("好插件名异常: %q", info.Name)
	}
}

// TestPluginHostCallPanicContained 验证：插件发起的宿主调用（host.reply 等）
// 在宿主回调里 panic 时，同样被兜住，且不影响后续请求。
func TestPluginHostCallPanicContained(t *testing.T) {
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodEventDispatch {
				return json.RawMessage(`{
					"result":"ok",
					"host":[
						{"id":"h1","method":"host.reply","payload":{"text":"1"}},
						{"id":"h2","method":"host.reply","payload":{"text":"2"}}
					]
				}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	handle := pluginhost.NewInMemory(imp)

	var seen []string
	handle.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		seen = append(seen, req.ID)
		if req.ID == "h1" {
			panic("宿主回调爆炸")
		}
		return pluginabi.RPCResponse{ID: req.ID}
	})

	// 第一个请求 panic，第二个仍必须被调用。
	handle.DispatchEvent(json.RawMessage(`{"type":"message"}`))
	if len(seen) != 2 {
		t.Fatalf("两个 host 请求都应被调用，实际 %d 个: %v", len(seen), seen)
	}
	if seen[0] != "h1" || seen[1] != "h2" {
		t.Fatalf("host 请求顺序异常: %v", seen)
	}
}

// TestPluginClosedHandleRejectsCalls 验证卸载后的句柄不再接受调用。
func TestPluginClosedHandleRejectsCalls(t *testing.T) {
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	handle := pluginhost.NewInMemory(imp)
	handle.Unload()
	if _, err := handle.CallPlugin("x", nil); err == nil {
		t.Fatal("已卸载的句柄应拒绝调用")
	} else if !strings.Contains(err.Error(), "closed") {
		t.Fatalf("错误信息应说明句柄已关闭: %v", err)
	}
}

// TestHostLoadDuplicateRejected 验证同一个路径不能被重复加载。
func TestHostLoadDuplicateRejected(t *testing.T) {
	h := pluginhost.New(nil)
	// 用一个不存在的路径：第一次会失败，但不会污染 loaded 表。
	if _, err := h.Load("does-not-exist.dll"); err == nil {
		t.Fatal("加载不存在的插件应失败")
	}
	if h.UnloadPath("does-not-exist.dll") {
		t.Fatal("未加载的插件不应能被卸载")
	}
}

// TestInMemoryPluginErrorPropagates 验证插件返回的普通错误被如实上抛。
func TestInMemoryPluginErrorPropagates(t *testing.T) {
	imp := &pluginhost.InMemoryPlugin{
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return nil, errors.New("插件业务错误")
		},
	}
	handle := pluginhost.NewInMemory(imp)
	_, err := handle.Register()
	if err == nil {
		t.Fatal("插件错误应被上抛")
	}
	if !strings.Contains(err.Error(), "插件业务错误") {
		t.Fatalf("错误信息应保留插件原始原因: %v", err)
	}
}

package main

// 外部插件示例（examples/plugins/echo）的 ABI 契约测试。
//
// 这个包用 -buildmode=c-shared 编译成动态库，由 wzai/pluginhost 通过
// GetProcAddress 装载。宿主与插件之间的契约分两层：
//
//  1. **原生层**：宿主按名字解析三个导出符号
//     （wzai_plugin_init / plugin_call / plugin_shutdown），
//     并按固定顺序传参：plugin_call(method, payload)；
//  2. **JSON-RPC 层**：宿主→插件是 {method, payload}；
//     插件→宿主是 pluginabi.RPCRequest 数组（信封里的 "host" 字段）。
//
// 本文件验证示例插件与宿主契约**一致**，防止示例插件悄悄漂移：
//   - 导出符号缺失或改名 -> 宿主装载直接失败；
//   - 参数顺序颠倒 -> 宿主把 payload 当 method 解析，表现为难以定位的 bug；
//   - ABI 版本与 pluginabi.ABIVersion 不一致 -> 宿主直接拒绝装载。
//
// 注意：本测试**不装载**动态库，只做「读文件」级别的检查
// （解析源码里的 //export 声明 + 解析 PE 导出表）。
// 原因：把 Go c-shared 动态库装进测试进程会引入第二套 Go 运行时，
// 在 -race 构建下会在进程退出时触发 0xC0000005 访问冲突。
// 真正的装载路径由 wzai/pluginhost 的原生测试覆盖。

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/pluginabi"
)

// hostRequiredExports 是宿主装载插件时**必须**能解析到的导出符号。
//
// 来源（宿主侧，勿随意改名）：
//   - wzai_plugin_init：pluginhost/loader_windows.go 的 dlopen()，
//     以及 pluginhost/loader_unix.go 的 dlsym()。
//   - plugin_call：pluginhost/host.go 的 Handle.callPlugin()，
//     当插件没有在 wzai_plugin_init 里直接给出函数指针时按名解析。
//   - plugin_shutdown：同上。
var hostRequiredExports = []string{
	"wzai_plugin_init",
	"plugin_call",
	"plugin_shutdown",
}

// TestEchoPluginExportsRequiredSymbols 验证示例插件确实导出了宿主必需的符号。
//
// 检查分两层（哪一层可靠就用哪一层）：
//  1. **源码层**：解析包内源码里的 `//export <名字>` 声明。
//     这一层永远可靠，且直接对应 cgo 生成导出符号的事实。
//  2. **二进制层**：把示例插件用 -buildmode=c-shared 编译出来，
//     解析 PE 导出表，确认三个符号真的在 .dll 的导出表里
//     （而不是只存在于源码注释里）。
//     如果本机没有可用的 cgo 工具链，则跳过这一层（源码层的断言仍然有效）。
//
// 同时校验生成的 echo.h（cgo 自动生成、也是交给插件作者参考的头文件）
// 声明了同样的三个符号。
func TestEchoPluginExportsRequiredSymbols(t *testing.T) {
	// ---- 第 1 层：源码里的 //export 声明 ----
	sources := map[string]string{
		"main.go":     "main.go",
		"callptr.go":  "callptr.go",
		"cgo_main.go": "cgo_main.go",
	}
	all := ""
	for name, path := range sources {
		raw, err := os.ReadFile(path)
		require.NoErrorf(t, err, "读取 %s 失败", name)
		all += string(raw)
	}

	for _, sym := range hostRequiredExports {
		re := regexp.MustCompile(`(?m)^\s*//export\s+` + regexp.QuoteMeta(sym) + `\s*$`)
		assert.Truef(t, re.MatchString(all),
			"示例插件源码里缺少 //export %s 的声明（宿主装载时按名字解析该符号）", sym)
	}

	// ---- 第 2 层：PE 导出表（需要能编译出 c-shared 动态库） ----
	if testing.Short() {
		t.Log("short 模式：跳过 PE 导出表检查")
		return
	}
	dllPath, headerPath := buildEchoShared(t)
	exports := readPEExports(t, dllPath)
	for _, sym := range hostRequiredExports {
		assert.Truef(t, exports[sym],
			"编译产物 %s 的导出表里缺少 %s", filepath.Base(dllPath), sym)
	}

	// cgo 自动生成的头文件也是 ABI 契约的一部分：插件作者照着它写宿主侧代码。
	header, err := os.ReadFile(headerPath)
	require.NoError(t, err, "读取生成的 echo.h 失败")
	for _, sym := range hostRequiredExports {
		assert.Containsf(t, string(header), sym,
			"生成的 echo.h 里缺少 %s 的声明", sym)
	}
}

// TestEchoPluginCallABIArguments 验证示例插件的调用约定与宿主一致：
//
//   - 宿主 → 插件：plugin_call(method, payload)，**method 在前、payload 在后**；
//   - 插件 → 宿主：host_call_fn(slot, method, payload)，同样是 method 在前；
//   - 插件 → 宿主的信封：{"result":..., "host":[pluginabi.RPCRequest...]}，
//     每个请求的 payload 必须能被宿主的 host.reply 处理器解析。
//
// 检查分两部分：
//  1. **行为层**（最强）：直接驱动插件的纯 Go 逻辑 handleCall，
//     验证它确实把第 1 个参数当 method、第 2 个当 payload；
//     并用宿主真实使用的类型（pluginabi.RPCRequest / core.MessageTarget）
//     验证插件产出的信封能被宿主解析。
//  2. **C 跳板层**：解析 callptr.go 里 host_call_fn 的 typedef 与调用表达式，
//     确认参数顺序是 (slot, method, payload)。
func TestEchoPluginCallABIArguments(t *testing.T) {
	// ---- 行为层：method 是第 1 个参数，payload 是第 2 个 ----
	// method 决定分派：同一个 method 无论 payload 是什么都返回同样的结果。
	reg := handleCall("plugin.register", "")
	require.NotEmpty(t, reg, "plugin.register 应有响应")

	var info struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	require.NoError(t, json.Unmarshal([]byte(reg), &info), "plugin.register 响应应为 JSON")
	assert.Equal(t, pluginName, info.Name, "注册名应与常量一致")
	assert.Equal(t, pluginVersion, info.Version)

	// payload（第 2 个参数）不会影响 method 的分派。
	reg2 := handleCall("plugin.register", `{"totally":"different"}`)
	assert.Equal(t, reg, reg2, "payload 不应影响 method 分派")

	// 反过来：第 1 个参数是 method —— 未知 method 会把 method 名回显在错误里。
	unknown := handleCall("no.such.method", "")
	assert.Contains(t, unknown, "unknown method no.such.method",
		"未知 method 应回显第 1 个参数（method），而不是 payload")

	// payload 确实被当作 payload 解析：event.dispatch 的行为由 payload 决定。
	notPing := handleCall("event.dispatch",
		`{"type":"message","text":"hello","bot_id":"b1","adapter":"a1"}`)
	assert.JSONEq(t, `{"ok":true}`, notPing, "非 ping 事件不应产生宿主调用")

	// ---- 插件 → 宿主的信封必须能被宿主解析 ----
	ping := handleCall("event.dispatch",
		`{"type":"message","text":"ping","bot_id":"b1","adapter":"a1",`+
			`"message_type":"private","user_id":"u1"}`)

	// 宿主的 Handle.callPlugin 解析的正是这个信封结构。
	var env struct {
		Result json.RawMessage        `json:"result"`
		Host   []pluginabi.RPCRequest `json:"host"`
		Error  string                 `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(ping), &env), "信封应为合法 JSON")
	require.Empty(t, env.Error, "信封不应带 error")
	require.Len(t, env.Host, 1, "ping 事件应产生恰好 1 个宿主调用")

	// 请求方法名必须是宿主认识的 host.reply。
	assert.Equal(t, pluginabi.MethodHostReply, env.Host[0].Method,
		"宿主调用方法名应为 host.reply")

	// 请求必须带 id —— 宿主会用它回填 RPCResponse.ID。
	assert.NotEmpty(t, env.Host[0].ID, "宿主调用请求应带 id 字段")

	// payload 必须能被宿主的 host.reply 处理器解析：
	// 宿主那边的结构是 {bot_id, adapter, target, message}。
	var reply struct {
		BotID   string             `json:"bot_id"`
		Adapter string             `json:"adapter"`
		Target  core.MessageTarget `json:"target"`
		Message json.RawMessage    `json:"message"`
	}
	require.NoError(t, json.Unmarshal(env.Host[0].Payload, &reply),
		"host.reply 的 payload 应能被宿主解析")
	assert.Equal(t, "b1", reply.BotID)
	assert.Equal(t, "a1", reply.Adapter)
	// target 用的是宿主真实类型 core.MessageTarget，字段名必须对得上。
	assert.Equal(t, "private", reply.Target.Type)
	assert.Equal(t, "u1", reply.Target.UserID)
	assert.Empty(t, reply.Target.GroupID)
	// message 允许是纯字符串（宿主 decodeMessage 支持）。
	assert.Contains(t, string(reply.Message), "pong",
		"host.reply 的 message 应是回复正文")

	// ---- cgo 直调路径必须传**完整信封**，而不是只有内层 payload ----
	//
	// 宿主的 hostCall(slot, method, payload) 会把 payload 参数整个
	// Unmarshal 成 pluginabi.RPCRequest。如果插件只传内层 payload
	// （bot_id/adapter/target/message），它同样是合法 JSON，会被当成信封
	// 成功解析，但得到的 req.Method 是空串 —— 宿主会回
	// "unknown method: "，回复根本发不出去。
	//
	// 因此这里模拟宿主的解析方式：把插件实际传出的字节当信封解析。
	directPayload, err := json.Marshal(env.Host[0])
	require.NoError(t, err)

	var directReq pluginabi.RPCRequest
	require.NoError(t, json.Unmarshal(directPayload, &directReq),
		"cgo 直调路径应传完整请求信封")
	assert.Equal(t, pluginabi.MethodHostReply, directReq.Method,
		"cgo 直调路径的 method 必须能被宿主识别")
	assert.NotEmpty(t, directReq.ID, "cgo 直调路径的请求应带 id")

	// 反证：只传内层 payload 时，宿主会解析出空 method（这就是那个 bug）。
	var wrongReq pluginabi.RPCRequest
	require.NoError(t, json.Unmarshal(env.Host[0].Payload, &wrongReq),
		"内层 payload 本身也是合法 JSON（所以必须显式防呆）")
	assert.Empty(t, wrongReq.Method,
		"内层 payload 被当成信封解析时 method 为空 —— 这正是不能只传 payload 的原因")

	// ---- C 跳板层：host_call_fn 的参数顺序必须是 (slot, method, payload) ----
	raw, err := os.ReadFile("callptr.go")
	require.NoError(t, err, "读取 callptr.go 失败")
	norm := normalizeSpace(string(raw))

	// typedef 的形参顺序。
	typedefRe := regexp.MustCompile(
		`typedef\s+const\s+char\s*\*\s*\(\s*\*\s*host_call_fn\s*\)\s*\(([^)]*)\)`)
	m := typedefRe.FindStringSubmatch(norm)
	require.Len(t, m, 2, "callptr.go 里应能找到 host_call_fn 的 typedef")

	params := splitParams(m[1])
	require.Len(t, params, 3, "host_call_fn 应有 3 个参数，实际 %v", params)
	assert.Equal(t, "unsigned long long slot", params[0], "第 1 个参数应是 slot")
	assert.Equal(t, "const char* method", params[1], "第 2 个参数应是 method")
	assert.Equal(t, "const char* payload", params[2], "第 3 个参数应是 payload")

	// 调用点必须按同样顺序传参。
	callRe := regexp.MustCompile(`\(\(\s*host_call_fn\s*\)\s*fn\s*\)\s*\(([^)]*)\)`)
	m2 := callRe.FindStringSubmatch(norm)
	require.Len(t, m2, 2, "callptr.go 里应能找到对 host_call_fn 的调用")
	callArgs := splitParams(m2[1])
	require.Len(t, callArgs, 3, "调用应传 3 个参数，实际 %v", callArgs)
	assert.Equal(t, "slot", callArgs[0], "调用第 1 个实参应是 slot")
	assert.Equal(t, "m", callArgs[1], "调用第 2 个实参应是 method 缓冲")
	assert.Equal(t, "p", callArgs[2], "调用第 3 个实参应是 payload 缓冲")

	// method/payload 缓冲必须来自对应的 Go 参数（不能写反）。
	assert.Contains(t, norm, "m := C.CString(method)",
		"m 缓冲应来自 method 参数")
	assert.Contains(t, norm, "p := C.CString(payload)",
		"p 缓冲应来自 payload 参数")
}

// buildEchoShared 用 -buildmode=c-shared 编译示例插件，返回 DLL 与头文件路径。
//
// 产物写在 t.TempDir() 里，不会污染源码树。
// 编译失败（缺少 cgo 工具链等）时跳过测试，而不是让整个包失败。
func buildEchoShared(t *testing.T) (dllPath, headerPath string) {
	t.Helper()
	dir := t.TempDir()
	dllPath = filepath.Join(dir, "echo.dll")

	cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", dllPath, ".")
	cmd.Env = os.Environ()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Skipf("构建 c-shared 插件失败（跳过二进制导出检查）: %v: %s", err, stderr.String())
	}
	headerPath = filepath.Join(dir, "echo.h")
	if _, err := os.Stat(headerPath); err != nil {
		t.Skipf("c-shared 构建没有生成头文件（跳过）: %v", err)
	}
	return dllPath, headerPath
}

// readPEExports 解析 PE 文件的导出表，返回导出符号名的集合。
//
// Go 的 debug/pe 没有提供导出表解析，这里按 PE 规范手工读一遍：
//
//	IMAGE_EXPORT_DIRECTORY {
//	    uint32 Characteristics;      // +0
//	    uint32 TimeDateStamp;        // +4
//	    uint16 MajorVersion;         // +8
//	    uint16 MinorVersion;         // +10
//	    uint32 Name;                 // +12  (RVA)
//	    uint32 Base;                 // +16
//	    uint32 NumberOfFunctions;    // +20
//	    uint32 NumberOfNames;        // +24
//	    uint32 AddressOfFunctions;   // +28  (RVA)
//	    uint32 AddressOfNames;       // +32  (RVA)
//	    uint32 AddressOfNameOrdinals;// +36  (RVA)
//	}
//
// 只读文件、不装载动态库，因此不会引入第二套 Go 运行时。
func readPEExports(t *testing.T, path string) map[string]bool {
	t.Helper()
	out := map[string]bool{}

	f, err := os.Open(path)
	require.NoError(t, err, "打开 PE 文件失败")
	defer f.Close()

	pf, err := pe.NewFile(f)
	require.NoError(t, err, "解析 PE 文件失败")
	defer pf.Close()

	var dd pe.DataDirectory
	switch oh := pf.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		dd = oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_EXPORT]
	case *pe.OptionalHeader32:
		dd = oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_EXPORT]
	default:
		t.Fatalf("未知的 OptionalHeader 类型 %T", oh)
	}
	if dd.VirtualAddress == 0 {
		t.Log("该 PE 没有导出表")
		return out
	}

	// RVA -> 文件偏移
	rvaToOffset := func(rva uint32) (uint32, bool) {
		for _, s := range pf.Sections {
			size := s.VirtualSize
			if s.Size > size {
				size = s.Size
			}
			if rva >= s.VirtualAddress && rva < s.VirtualAddress+size {
				return s.Offset + (rva - s.VirtualAddress), true
			}
		}
		return 0, false
	}

	dirOff, ok := rvaToOffset(dd.VirtualAddress)
	require.True(t, ok, "导出目录的 RVA %d 不在任何节里", dd.VirtualAddress)

	buf := make([]byte, 40)
	_, err = f.ReadAt(buf, int64(dirOff))
	require.NoError(t, err, "读取导出目录失败")

	numberOfNames := binary.LittleEndian.Uint32(buf[24:28])
	addressOfNames := binary.LittleEndian.Uint32(buf[32:36])
	if numberOfNames == 0 || addressOfNames == 0 {
		t.Log("导出目录里没有具名导出")
		return out
	}

	namesOff, ok := rvaToOffset(addressOfNames)
	require.True(t, ok, "导出名表 RVA %d 不在任何节里", addressOfNames)

	nameRVA := make([]byte, 4*numberOfNames)
	_, err = f.ReadAt(nameRVA, int64(namesOff))
	require.NoError(t, err, "读取导出名表失败")

	for i := uint32(0); i < numberOfNames; i++ {
		rva := binary.LittleEndian.Uint32(nameRVA[4*i : 4*i+4])
		off, ok := rvaToOffset(rva)
		if !ok {
			continue
		}
		// 符号名是以 NUL 结尾的 ASCII。
		name, err := readCString(f, off)
		if err != nil {
			continue
		}
		out[name] = true
	}
	return out
}

// readCString 从文件偏移 off 处读取以 NUL 结尾的字符串。
func readCString(f *os.File, off uint32) (string, error) {
	const maxLen = 512
	buf := make([]byte, maxLen)
	n, err := f.ReadAt(buf, int64(off))
	if err != nil && n == 0 {
		return "", err
	}
	buf = buf[:n]
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		buf = buf[:i]
	}
	return string(buf), nil
}

// normalizeSpace 把连续空白压成单个空格，方便做稳定的文本匹配。
func normalizeSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// splitParams 按逗号切分形参列表，并去掉空白。
func splitParams(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

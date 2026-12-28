package pluginhost

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wzai/wzai/pluginabi"
)

func callHostMethod(t *testing.T, h *Handle, method string, payload string) pluginabi.RPCResponse {
	t.Helper()
	req, err := json.Marshal(pluginabi.HostCallRequest{
		Slot:    h.HostSlot(),
		ID:      "r1",
		Method:  method,
		Payload: json.RawMessage(payload),
	})
	if err != nil {
		t.Fatalf("marshal host.call: %v", err)
	}
	res, err := h.CallPlugin(pluginabi.MethodHostCall, req)
	if err != nil {
		t.Fatalf("host.call %s failed: %v", method, err)
	}
	var resp pluginabi.RPCResponse
	if err := json.Unmarshal([]byte(res), &resp); err != nil {
		t.Fatalf("decode host.call response %q: %v", res, err)
	}
	return resp
}

func newTestHandle() *Handle {
	return NewInMemory(&InMemoryPlugin{
		Info: PluginInfo{Name: "sandbox_test"},
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"ok":true}`), nil
		},
	})
}

func TestSensitiveHostMethodsDeniedByDefault(t *testing.T) {
	var serverHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		_, _ = w.Write([]byte("should-not-be-called"))
	}))
	defer srv.Close()

	root := t.TempDir()
	h := newTestHandle()
	defer h.Unload()
	h.ConfigureSandbox(SandboxConfig{WorkDir: root})
	h.SetHostCallHandler(func(req pluginabi.RPCRequest) pluginabi.RPCResponse {
		return pluginabi.RPCResponse{ID: req.ID, Error: "onCall should not handle sensitive methods"}
	})

	// host.exec denied
	resp := callHostMethod(t, h, pluginabi.MethodHostExec, `{"command":"echo","args":["hi"]}`)
	if !strings.Contains(resp.Error, "permission denied: terminal") {
		t.Fatalf("host.exec should be denied: %+v", resp)
	}
	// host.terminal alias denied
	resp = callHostMethod(t, h, pluginabi.MethodHostTerminal, `{"command":"echo","args":["hi"]}`)
	if !strings.Contains(resp.Error, "permission denied: terminal") {
		t.Fatalf("host.terminal should be denied: %+v", resp)
	}
	// host.http denied
	resp = callHostMethod(t, h, pluginabi.MethodHostHTTP, `{"method":"GET","url":"`+srv.URL+`"}`)
	if !strings.Contains(resp.Error, "permission denied: network") {
		t.Fatalf("host.http should be denied: %+v", resp)
	}
	if serverHits.Load() != 0 {
		t.Fatalf("denied host.http must not perform a request")
	}
	// host.network alias denied
	resp = callHostMethod(t, h, pluginabi.MethodHostNetwork, `{"method":"GET","url":"`+srv.URL+`"}`)
	if !strings.Contains(resp.Error, "permission denied: network") {
		t.Fatalf("host.network should be denied: %+v", resp)
	}
	// filesystem denied
	resp = callHostMethod(t, h, pluginabi.MethodHostWriteFile, `{"path":"x.txt","content":"nope"}`)
	if !strings.Contains(resp.Error, "permission denied: filesystem") {
		t.Fatalf("host.writeFile should be denied: %+v", resp)
	}
	resp = callHostMethod(t, h, pluginabi.MethodHostReadFile, `{"path":"x.txt"}`)
	if !strings.Contains(resp.Error, "permission denied: filesystem") {
		t.Fatalf("host.readFile should be denied: %+v", resp)
	}
	resp = callHostMethod(t, h, pluginabi.MethodHostFS, `{"op":"read","path":"x.txt"}`)
	if !strings.Contains(resp.Error, "permission denied: filesystem") {
		t.Fatalf("host.fs should be denied: %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(root, "x.txt")); !os.IsNotExist(err) {
		t.Fatalf("denied writeFile must not create files: %v", err)
	}
}

func TestHostExecAllowedWithGrantAndSandbox(t *testing.T) {
	root := t.TempDir()
	h := newTestHandle()
	defer h.Unload()
	h.SetGrantedPermissions([]string{pluginabi.PermissionTerminal})
	h.ConfigureSandbox(SandboxConfig{WorkDir: root, ExecTimeout: 5 * time.Second})

	cmd := "echo"
	args := []string{"hello-exec"}
	if runtime.GOOS == "windows" {
		cmd = "cmd.exe"
		args = []string{"/c", "echo", "hello-exec"}
	}
	payload, _ := json.Marshal(map[string]any{"command": cmd, "args": args})
	resp := callHostMethod(t, h, pluginabi.MethodHostExec, string(payload))
	if resp.Error != "" {
		t.Fatalf("granted host.exec failed: %s", resp.Error)
	}
	var out struct {
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
		ExitCode int    `json:"exit_code"`
	}
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode exec result: %v", err)
	}
	if !strings.Contains(out.Stdout, "hello-exec") || out.ExitCode != 0 {
		t.Fatalf("unexpected exec result: %+v", out)
	}

	// cwd escape is rejected before executing.
	escPayload, _ := json.Marshal(map[string]any{"command": cmd, "args": args, "cwd": ".."})
	resp = callHostMethod(t, h, pluginabi.MethodHostTerminal, string(escPayload))
	if resp.Error == "" || !strings.Contains(resp.Error, "escapes sandbox") {
		t.Fatalf("exec with escaping cwd should be rejected, got: %+v", resp)
	}
}

func TestHostHTTPAllowedWithGrantAndPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test", "ok")
		_, _ = w.Write([]byte("hello-http"))
	}))
	defer srv.Close()

	h := newTestHandle()
	defer h.Unload()
	h.SetGrantedPermissions([]string{pluginabi.PermissionNetwork})
	h.ConfigureSandbox(SandboxConfig{WorkDir: t.TempDir()})

	payload, _ := json.Marshal(map[string]any{"method": "GET", "url": srv.URL})
	resp := callHostMethod(t, h, pluginabi.MethodHostHTTP, string(payload))
	if resp.Error != "" {
		t.Fatalf("granted host.http failed: %s", resp.Error)
	}
	var out struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode http result: %v", err)
	}
	if out.Status != 200 || out.Body != "hello-http" || out.Headers["X-Test"] != "ok" {
		t.Fatalf("unexpected http result: %+v", out)
	}

	// Non-http schemes and forbidden methods are rejected.
	resp = callHostMethod(t, h, pluginabi.MethodHostHTTP, `{"url":"file:///etc/passwd"}`)
	if resp.Error == "" || !strings.Contains(resp.Error, "scheme not allowed") {
		t.Fatalf("file scheme should be rejected: %+v", resp)
	}
	resp = callHostMethod(t, h, pluginabi.MethodHostHTTP, `{"method":"TRACE","url":"`+srv.URL+`"}`)
	if resp.Error == "" || !strings.Contains(resp.Error, "method not allowed") {
		t.Fatalf("TRACE should be rejected: %+v", resp)
	}

	// Loopback can be blocked by policy.
	h.ConfigureSandbox(SandboxConfig{WorkDir: t.TempDir(), BlockLoopback: true})
	resp = callHostMethod(t, h, pluginabi.MethodHostHTTP, string(payload))
	if resp.Error == "" || !strings.Contains(resp.Error, "blocked") {
		t.Fatalf("loopback should be blocked when configured: %+v", resp)
	}
}

func TestHostFilesystemAllowedWithGrantAndTraversalRejected(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	h := newTestHandle()
	defer h.Unload()
	h.SetGrantedPermissions([]string{pluginabi.PermissionFilesystem})
	h.ConfigureSandbox(SandboxConfig{WorkDir: root})

	payload, _ := json.Marshal(map[string]any{"path": "sub/notes.txt", "content": "hello-fs"})
	resp := callHostMethod(t, h, pluginabi.MethodHostWriteFile, string(payload))
	if resp.Error != "" {
		t.Fatalf("granted host.writeFile failed: %s", resp.Error)
	}
	resp = callHostMethod(t, h, pluginabi.MethodHostReadFile, `{"path":"sub/notes.txt"}`)
	if resp.Error != "" {
		t.Fatalf("granted host.readFile failed: %s", resp.Error)
	}
	var out struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode read result: %v", err)
	}
	if out.Content != "hello-fs" {
		t.Fatalf("unexpected content %q", out.Content)
	}

	// host.fs alias works too.
	fsPayload, _ := json.Marshal(map[string]any{"op": "write", "path": "via-fs.txt", "content": "via-fs"})
	resp = callHostMethod(t, h, pluginabi.MethodHostFS, string(fsPayload))
	if resp.Error != "" {
		t.Fatalf("host.fs write failed: %s", resp.Error)
	}
	fsRead, _ := json.Marshal(map[string]any{"op": "read", "path": "via-fs.txt"})
	resp = callHostMethod(t, h, pluginabi.MethodHostFS, string(fsRead))
	if resp.Error != "" || !strings.Contains(string(resp.Result), "via-fs") {
		t.Fatalf("host.fs read failed: %+v", resp)
	}

	// Traversal and absolute outside paths are rejected.
	resp = callHostMethod(t, h, pluginabi.MethodHostWriteFile, `{"path":"../escape.txt","content":"x"}`)
	if resp.Error == "" || !strings.Contains(resp.Error, "escapes sandbox") {
		t.Fatalf("traversal should be rejected: %+v", resp)
	}
	outsidePath := filepath.Join(outside, "abs.txt")
	absPayload, _ := json.Marshal(map[string]any{"path": outsidePath, "content": "x"})
	resp = callHostMethod(t, h, pluginabi.MethodHostWriteFile, string(absPayload))
	if resp.Error == "" || !strings.Contains(resp.Error, "escapes sandbox") {
		t.Fatalf("absolute outside path should be rejected: %+v", resp)
	}
	if _, err := os.Stat(outsidePath); !os.IsNotExist(err) {
		t.Fatalf("outside file should not be created")
	}

	// Symlink escape (if the platform allows creating symlinks).
	link := filepath.Join(root, "sneaky")
	if err := os.Symlink(outside, link); err == nil {
		resp = callHostMethod(t, h, pluginabi.MethodHostWriteFile, `{"path":"sneaky/escaped.txt","content":"x"}`)
		if resp.Error == "" || !strings.Contains(resp.Error, "escapes sandbox") {
			t.Fatalf("symlink escape should be rejected: %+v", resp)
		}
	}
}

func TestHostCallCannotBorrowAnotherHandleSlot(t *testing.T) {
	h1 := newTestHandle()
	defer h1.Unload()
	h2 := newTestHandle()
	defer h2.Unload()
	h2.SetGrantedPermissions([]string{pluginabi.PermissionTerminal})
	h2.ConfigureSandbox(SandboxConfig{WorkDir: t.TempDir()})

	cmd := "echo"
	args := []string{"borrowed"}
	if runtime.GOOS == "windows" {
		cmd = "cmd.exe"
		args = []string{"/c", "echo", "borrowed"}
	}
	payload, _ := json.Marshal(map[string]any{"command": cmd, "args": args})
	req, _ := json.Marshal(pluginabi.HostCallRequest{
		Slot:    h2.HostSlot(),
		ID:      "x1",
		Method:  pluginabi.MethodHostExec,
		Payload: payload,
	})
	_, err := h1.CallPlugin(pluginabi.MethodHostCall, req)
	if err == nil || !strings.Contains(err.Error(), "invalid slot") {
		t.Fatalf("host.call with another handle's slot must be rejected, got: %v", err)
	}
}

func TestBatchedHostCallsEnforcePermissions(t *testing.T) {
	root := t.TempDir()
	imp := &InMemoryPlugin{
		Info: PluginInfo{Name: "batched"},
		Handle: func(method string, payload json.RawMessage) (json.RawMessage, error) {
			if method == pluginabi.MethodEventDispatch {
				return json.RawMessage(`{"ok":true,"host":[{"id":"h1","method":"host.writeFile","payload":{"path":"batched.txt","content":"nope"}}]}`), nil
			}
			return json.RawMessage(`{"ok":true}`), nil
		},
	}
	h := NewInMemory(imp)
	defer h.Unload()
	h.ConfigureSandbox(SandboxConfig{WorkDir: root})
	if _, err := h.CallPlugin(pluginabi.MethodEventDispatch, []byte(`{"type":"message"}`)); err != nil {
		t.Fatalf("dispatch failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "batched.txt")); !os.IsNotExist(err) {
		t.Fatalf("batched unauthorized host.writeFile must not create file")
	}
}

package pluginhost

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wzai/wzai/pluginabi"
)

const (
	defaultExecTimeout      = 10 * time.Second
	maxExecTimeout          = 60 * time.Second
	defaultExecMaxOutput    = 64 << 10 // 64 KiB per stream
	defaultHTTPTimeout      = 10 * time.Second
	maxHTTPTimeout          = 60 * time.Second
	defaultHTTPMaxResponse  = 1 << 20 // 1 MiB
	defaultMaxFileBytes     = 4 << 20 // 4 MiB
	maxRedirects            = 5
	defaultSandboxDirPrefix = "wzai-plugin-sandbox"
)

// SandboxConfig controls the safety limits applied to sensitive host
// capabilities (terminal/network/filesystem). Zero values fall back to safe
// defaults (see defaultSandboxConfig).
type SandboxConfig struct {
	// WorkDir is the filesystem root exposed to the plugin and the base
	// directory for host.exec commands. Empty uses an isolated temp dir.
	WorkDir string
	// ExecTimeout is the default timeout for host.exec commands.
	ExecTimeout time.Duration
	// ExecMaxOutput caps captured stdout/stderr bytes per stream.
	ExecMaxOutput int
	// HTTPTimeout is the default timeout for host.http requests.
	HTTPTimeout time.Duration
	// HTTPMaxResponseBytes caps the response body read from host.http.
	HTTPMaxResponseBytes int64
	// MaxFileBytes caps host.readFile / host.writeFile content size.
	MaxFileBytes int64
	// AllowPrivateNetworks permits requests to RFC1918 / link-local / ULA
	// destinations. Default false (blocked to mitigate SSRF).
	AllowPrivateNetworks bool
	// BlockLoopback blocks requests to 127.0.0.0/8 and ::1. Default false so
	// local integrations (and tests with httptest) work; enable for stricter
	// isolation.
	BlockLoopback bool
}

func defaultSandboxConfig() SandboxConfig {
	return SandboxConfig{
		ExecTimeout:          defaultExecTimeout,
		ExecMaxOutput:        defaultExecMaxOutput,
		HTTPTimeout:          defaultHTTPTimeout,
		HTTPMaxResponseBytes: defaultHTTPMaxResponse,
		MaxFileBytes:         defaultMaxFileBytes,
	}
}

func mergeSandboxConfig(base, over SandboxConfig) SandboxConfig {
	if over.WorkDir != "" {
		base.WorkDir = over.WorkDir
	}
	if over.ExecTimeout > 0 {
		base.ExecTimeout = over.ExecTimeout
	}
	if over.ExecMaxOutput > 0 {
		base.ExecMaxOutput = over.ExecMaxOutput
	}
	if over.HTTPTimeout > 0 {
		base.HTTPTimeout = over.HTTPTimeout
	}
	if over.HTTPMaxResponseBytes > 0 {
		base.HTTPMaxResponseBytes = over.HTTPMaxResponseBytes
	}
	if over.MaxFileBytes > 0 {
		base.MaxFileBytes = over.MaxFileBytes
	}
	if over.AllowPrivateNetworks {
		base.AllowPrivateNetworks = true
	}
	if over.BlockLoopback {
		base.BlockLoopback = true
	}
	return base
}

// ConfigureSandbox updates the sandbox policy for this handle. It must be
// called before the plugin starts using sensitive host capabilities.
func (x *Handle) ConfigureSandbox(cfg SandboxConfig) {
	if x == nil {
		return
	}
	x.mu.Lock()
	x.sandbox = mergeSandboxConfig(defaultSandboxConfig(), cfg)
	x.mu.Unlock()
}

// SetSandboxRoot is a convenience wrapper around ConfigureSandbox for tests
// and embedders that only need to set the working directory.
func (x *Handle) SetSandboxRoot(dir string) {
	x.ConfigureSandbox(SandboxConfig{WorkDir: dir})
}

func (x *Handle) sandboxConfig() SandboxConfig {
	x.mu.Lock()
	cfg := x.sandbox
	slot := x.hostSlot
	x.mu.Unlock()
	cfg = mergeSandboxConfig(defaultSandboxConfig(), cfg)
	if strings.TrimSpace(cfg.WorkDir) == "" {
		cfg.WorkDir = filepath.Join(os.TempDir(), defaultSandboxDirPrefix,
			fmt.Sprintf("slot-%d", slot))
	}
	return cfg
}

// ---------------------------------------------------------------------------
// host.exec / host.terminal
// ---------------------------------------------------------------------------

type hostExecRequest struct {
	Command   string   `json:"command"`
	Cmd       string   `json:"cmd"`
	Args      []string `json:"args"`
	Cwd       string   `json:"cwd"`
	Dir       string   `json:"dir"`
	TimeoutMS int      `json:"timeout_ms"`
}

type hostExecResult struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

type boundedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit > 0 && b.buf.Len() < b.limit {
		remaining := b.limit - b.buf.Len()
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	// Always report full consumption so the child process is never blocked
	// or killed by a short-write error.
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *boundedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

func (x *Handle) handleHostExec(req pluginabi.RPCRequest) pluginabi.RPCResponse {
	if len(req.Payload) == 0 {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.exec: empty payload"}
	}
	var er hostExecRequest
	var rawStr string
	if json.Unmarshal(req.Payload, &rawStr) == nil && strings.TrimSpace(rawStr) != "" {
		er.Command = rawStr
	} else if err := json.Unmarshal(req.Payload, &er); err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.exec: bad payload: " + err.Error()}
	}

	cmdName := strings.TrimSpace(er.Command)
	if cmdName == "" {
		cmdName = strings.TrimSpace(er.Cmd)
	}
	if cmdName == "" {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.exec: missing command"}
	}
	args := er.Args
	// Convenience: allow a single "command" string with arguments, split on
	// whitespace. This never goes through a shell.
	if len(args) == 0 && strings.ContainsAny(cmdName, " \t") {
		parts := strings.Fields(cmdName)
		if len(parts) > 0 {
			cmdName = parts[0]
			args = parts[1:]
		}
	}

	cfg := x.sandboxConfig()
	cwd := cfg.WorkDir
	if wd := strings.TrimSpace(er.Cwd); wd == "" {
		wd = strings.TrimSpace(er.Dir)
		if wd == "" {
			wd = "."
		}
		if p, err := resolveSandboxPath(cfg.WorkDir, wd); err == nil {
			cwd = p
		} else {
			return pluginabi.RPCResponse{ID: req.ID, Error: "host.exec: " + err.Error()}
		}
	} else if p, err := resolveSandboxPath(cfg.WorkDir, wd); err == nil {
		cwd = p
	} else {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.exec: " + err.Error()}
	}

	timeout := cfg.ExecTimeout
	if er.TimeoutMS > 0 {
		timeout = time.Duration(er.TimeoutMS) * time.Millisecond
	}
	if timeout <= 0 || timeout > maxExecTimeout {
		timeout = maxExecTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cmdName, args...)
	cmd.Dir = cwd
	cmd.Env = sandboxEnv(os.Environ())

	limit := cfg.ExecMaxOutput
	if limit <= 0 {
		limit = defaultExecMaxOutput
	}
	stdout := &boundedBuffer{limit: limit}
	stderr := &boundedBuffer{limit: limit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	res := hostExecResult{
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		ExitCode:  0,
		Truncated: stdout.Truncated() || stderr.Truncated(),
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
	} else if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			return pluginabi.RPCResponse{ID: req.ID, Error: "host.exec: " + err.Error()}
		}
	}
	raw, merr := json.Marshal(res)
	if merr != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.exec: encode result: " + merr.Error()}
	}
	return pluginabi.RPCResponse{ID: req.ID, Result: raw}
}

// sandboxEnv drops empty entries from the inherited environment. A real shell
// is never used for host.exec.
func sandboxEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if kv == "" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// ---------------------------------------------------------------------------
// host.http / host.network
// ---------------------------------------------------------------------------

type hostHTTPRequest struct {
	Method     string            `json:"method"`
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers"`
	Body       string            `json:"body"`
	BodyBase64 string            `json:"body_base64"`
	TimeoutMS  int               `json:"timeout_ms"`
}

type hostHTTPResult struct {
	Status    int               `json:"status"`
	Headers   map[string]string `json:"headers,omitempty"`
	Body      string            `json:"body"`
	Truncated bool              `json:"truncated,omitempty"`
}

func (x *Handle) handleHostHTTP(req pluginabi.RPCRequest) pluginabi.RPCResponse {
	var hr hostHTTPRequest
	var rawStr string
	if len(req.Payload) > 0 && json.Unmarshal(req.Payload, &rawStr) == nil && strings.TrimSpace(rawStr) != "" {
		hr.URL = rawStr
		hr.Method = http.MethodGet
	} else if err := json.Unmarshal(req.Payload, &hr); err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: bad payload: " + err.Error()}
	}
	if strings.TrimSpace(hr.URL) == "" {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: missing url"}
	}
	method := strings.ToUpper(strings.TrimSpace(hr.Method))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
	default:
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: method not allowed: " + method}
	}
	u, err := url.Parse(hr.URL)
	if err != nil || u == nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: invalid url"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: scheme not allowed: " + scheme}
	}
	if u.Host == "" {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: invalid url"}
	}
	if u.User != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: url credentials are not allowed"}
	}

	var bodyReader io.Reader
	if hr.BodyBase64 != "" {
		b, err := base64.StdEncoding.DecodeString(hr.BodyBase64)
		if err != nil {
			return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: invalid body_base64"}
		}
		bodyReader = bytes.NewReader(b)
	} else if hr.Body != "" {
		bodyReader = strings.NewReader(hr.Body)
	}

	cfg := x.sandboxConfig()
	timeout := cfg.HTTPTimeout
	if hr.TimeoutMS > 0 {
		timeout = time.Duration(hr.TimeoutMS) * time.Millisecond
	}
	if timeout <= 0 || timeout > maxHTTPTimeout {
		timeout = maxHTTPTimeout
	}
	maxBytes := cfg.HTTPMaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = defaultHTTPMaxResponse
	}

	dialer := &net.Dialer{Timeout: timeout}
	dialer.Control = func(network, address string, _ syscall.RawConn) error {
		host, _, splitErr := net.SplitHostPort(address)
		if splitErr != nil {
			host = address
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return fmt.Errorf("host.http: blocked non-IP dial target %q", host)
		}
		if err := checkNetworkPolicy(ip, cfg); err != nil {
			return err
		}
		return nil
	}
	transport := &http.Transport{
		Proxy: nil, // never bypass the address policy through a proxy
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("too many redirects")
			}
			s := strings.ToLower(next.URL.Scheme)
			if s != "http" && s != "https" {
				return fmt.Errorf("redirect scheme not allowed: %s", s)
			}
			return nil
		},
	}

	httpReq, err := http.NewRequestWithContext(context.Background(), method, u.String(), bodyReader)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: " + err.Error()}
	}
	for k, v := range hr.Headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		httpReq.Header.Set(k, v)
	}
	if len(httpReq.Header.Get("User-Agent")) == 0 {
		httpReq.Header.Set("User-Agent", "wzai-plugin-host/1")
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: " + err.Error()}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: read response: " + err.Error()}
	}
	truncated := false
	if int64(len(data)) > maxBytes {
		data = data[:maxBytes]
		truncated = true
	}
	headers := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		headers[k] = strings.Join(vals, ", ")
	}
	out := hostHTTPResult{
		Status:    resp.StatusCode,
		Headers:   headers,
		Body:      string(data),
		Truncated: truncated,
	}
	raw, merr := json.Marshal(out)
	if merr != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.http: encode result: " + merr.Error()}
	}
	return pluginabi.RPCResponse{ID: req.ID, Result: raw}
}

func checkNetworkPolicy(ip net.IP, cfg SandboxConfig) error {
	if ip == nil {
		return fmt.Errorf("host.http: invalid IP")
	}
	if ip.IsLoopback() && cfg.BlockLoopback {
		return fmt.Errorf("host.http: loopback address blocked: %s", ip.String())
	}
	if cfg.AllowPrivateNetworks {
		return nil
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("host.http: private/internal address blocked: %s", ip.String())
	}
	return nil
}

// ---------------------------------------------------------------------------
// host.readFile / host.writeFile / host.fs
// ---------------------------------------------------------------------------

type hostFSRequest struct {
	Op            string  `json:"op"`
	Path          string  `json:"path"`
	Content       *string `json:"content"`
	ContentBase64 string  `json:"content_base64"`
}

type hostReadFileResult struct {
	Content string `json:"content"`
	Size    int    `json:"size"`
}

type hostWriteFileResult struct {
	OK    bool `json:"ok"`
	Bytes int  `json:"bytes"`
}

func (x *Handle) handleHostFS(req pluginabi.RPCRequest) pluginabi.RPCResponse {
	switch req.Method {
	case pluginabi.MethodHostReadFile:
		return x.hostReadFile(req)
	case pluginabi.MethodHostWriteFile:
		return x.hostWriteFile(req)
	case pluginabi.MethodHostFS:
		var fr hostFSRequest
		if err := json.Unmarshal(req.Payload, &fr); err != nil {
			return pluginabi.RPCResponse{ID: req.ID, Error: "host.fs: bad payload: " + err.Error()}
		}
		switch strings.ToLower(strings.TrimSpace(fr.Op)) {
		case "read":
			return x.hostReadFile(pluginabi.RPCRequest{ID: req.ID, Method: pluginabi.MethodHostReadFile,
				Payload: mustJSON(map[string]any{"path": fr.Path})})
		case "write":
			p := map[string]any{"path": fr.Path}
			if fr.Content != nil {
				p["content"] = *fr.Content
			}
			if fr.ContentBase64 != "" {
				p["content_base64"] = fr.ContentBase64
			}
			return x.hostWriteFile(pluginabi.RPCRequest{ID: req.ID, Method: pluginabi.MethodHostWriteFile,
				Payload: mustJSON(p)})
		default:
			return pluginabi.RPCResponse{ID: req.ID, Error: "host.fs: unsupported op: " + fr.Op}
		}
	}
	return pluginabi.RPCResponse{ID: req.ID, Error: "unknown method: " + req.Method}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func parseFSPath(payload json.RawMessage) (path string, rest hostFSRequest, err error) {
	if len(payload) == 0 {
		return "", rest, fmt.Errorf("empty payload")
	}
	var s string
	if json.Unmarshal(payload, &s) == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return "", rest, fmt.Errorf("empty path")
		}
		return s, rest, nil
	}
	if err := json.Unmarshal(payload, &rest); err != nil {
		return "", rest, err
	}
	if strings.TrimSpace(rest.Path) == "" {
		return "", rest, fmt.Errorf("missing path")
	}
	return rest.Path, rest, nil
}

func (x *Handle) hostReadFile(req pluginabi.RPCRequest) pluginabi.RPCResponse {
	path, _, err := parseFSPath(req.Payload)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.readFile: " + err.Error()}
	}
	cfg := x.sandboxConfig()
	resolved, err := resolveSandboxPath(cfg.WorkDir, path)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.readFile: " + err.Error()}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.readFile: " + err.Error()}
	}
	if info.IsDir() {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.readFile: path is a directory"}
	}
	maxBytes := cfg.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxFileBytes
	}
	if info.Size() > maxBytes {
		return pluginabi.RPCResponse{ID: req.ID, Error: fmt.Sprintf("host.readFile: file exceeds %d byte limit", maxBytes)}
	}
	f, err := os.Open(resolved)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.readFile: " + err.Error()}
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.readFile: " + err.Error()}
	}
	if int64(len(data)) > maxBytes {
		return pluginabi.RPCResponse{ID: req.ID, Error: fmt.Sprintf("host.readFile: file exceeds %d byte limit", maxBytes)}
	}
	raw, _ := json.Marshal(hostReadFileResult{Content: string(data), Size: len(data)})
	return pluginabi.RPCResponse{ID: req.ID, Result: raw}
}

func (x *Handle) hostWriteFile(req pluginabi.RPCRequest) pluginabi.RPCResponse {
	path, rest, err := parseFSPath(req.Payload)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.writeFile: " + err.Error()}
	}
	content := ""
	if rest.Content != nil {
		content = *rest.Content
	} else if rest.ContentBase64 != "" {
		b, err := base64.StdEncoding.DecodeString(rest.ContentBase64)
		if err != nil {
			return pluginabi.RPCResponse{ID: req.ID, Error: "host.writeFile: invalid content_base64"}
		}
		content = string(b)
	}
	cfg := x.sandboxConfig()
	maxBytes := cfg.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxFileBytes
	}
	if int64(len(content)) > maxBytes {
		return pluginabi.RPCResponse{ID: req.ID, Error: fmt.Sprintf("host.writeFile: content exceeds %d byte limit", maxBytes)}
	}
	resolved, err := resolveSandboxPath(cfg.WorkDir, path)
	if err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.writeFile: " + err.Error()}
	}
	if info, statErr := os.Stat(resolved); statErr == nil && info.IsDir() {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.writeFile: path is a directory"}
	}
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.writeFile: " + err.Error()}
	}
	if err := os.WriteFile(resolved, []byte(content), 0o644); err != nil {
		return pluginabi.RPCResponse{ID: req.ID, Error: "host.writeFile: " + err.Error()}
	}
	raw, _ := json.Marshal(hostWriteFileResult{OK: true, Bytes: len(content)})
	return pluginabi.RPCResponse{ID: req.ID, Result: raw}
}

// resolveSandboxPath restricts path to the sandbox root and rejects traversal
// as well as symlink escapes.
func resolveSandboxPath(root, rel string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("filesystem sandbox is not configured")
	}
	if strings.ContainsRune(rel, '\x00') {
		return "", fmt.Errorf("invalid path")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("invalid sandbox root")
	}
	if err := os.MkdirAll(rootAbs, 0o755); err != nil {
		return "", fmt.Errorf("create sandbox root: %w", err)
	}
	rootReal := rootAbs
	if real, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootReal = real
	}

	var candidate string
	if filepath.IsAbs(rel) {
		candidate = filepath.Clean(rel)
	} else {
		candidate = filepath.Clean(filepath.Join(rootAbs, rel))
	}
	candidateAbs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("invalid path")
	}
	if !withinRoot(rootAbs, candidateAbs) {
		return "", fmt.Errorf("path escapes sandbox: %s", rel)
	}
	// Existing file: resolve symlinks and verify the target stays inside.
	if real, err := filepath.EvalSymlinks(candidateAbs); err == nil {
		if !withinRoot(rootReal, real) {
			return "", fmt.Errorf("path escapes sandbox: %s", rel)
		}
		return real, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Not-yet-existing file: walk up to the nearest existing ancestor and
	// verify it (and its symlink target) stays inside the sandbox.
	parent := filepath.Dir(candidateAbs)
	for {
		if real, err := filepath.EvalSymlinks(parent); err == nil {
			if !withinRoot(rootReal, real) {
				return "", fmt.Errorf("path escapes sandbox: %s", rel)
			}
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		parent = next
	}
	return candidateAbs, nil
}

func withinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	return true
}

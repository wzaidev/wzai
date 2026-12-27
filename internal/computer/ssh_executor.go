// 本文件实现 SSH 远程沙盒执行器（纯 Go，可在 CGO_ENABLED=0 下构建）：
//
//   - 连接：golang.org/x/crypto/ssh（认证、主机密钥校验、连接复用、可选 keepalive）；
//   - 文件：github.com/pkg/sftp（read_file / write_file / list_dir / search_files / stat）；
//   - 命令：SSH session exec（在 WorkingDir 内执行，策略校验前置，超时/取消关闭 session）。
//
// 安全边界（设计即失败关闭）：
//   - 主机密钥：必须提供 HostKeyFingerprint 或 KnownHostsPath/KnownHostsData；
//     只有显式设置 InsecureSkipHostKeyVerify（仅测试用开关，默认 false）才跳过校验；
//   - 路径：所有文件/目录路径限制在 WorkingDir 内，拒绝 `..` 与越界绝对路径，
//     并通过 SFTP Lstat/ReadLink 逐级解析符号链接，拒绝指向 WorkingDir 之外的链接；
//   - 命令：默认禁止列表（沿用 DefaultDenylist）+ 可选 DeniedCommands/DeniedPatterns +
//     AllowedCommands 允许列表（可执行名或命令前缀，拒绝 shell 串联/替换）；
//     AllowNetwork=false 时拒绝常见网络命令（仅策略层，无法对任意远端程序做网络隔离）；
//   - ReadOnly=true 时禁止 write_file，并尽力拒绝常见写操作命令（无法覆盖任意脚本/解释器，
//     严格只读请配合 AllowedCommands 使用）；
//   - 错误信息不包含私钥、密码、passphrase 等凭据。
//
// 已知限制：
//   - 任意远端命令的工作目录仅通过 `cd -- <WorkingDir> && <command>` 设置，
//     无法像本地进程一样强制限制命令不读写 WorkingDir 之外的文件（远端需 OS/容器级隔离）；
//   - SFTP 路径校验与后续打开之间存在 TOCTOU 窗口（远端恶意用户可并发替换符号链接）；
//   - SFTP 请求本身不支持 context 取消：文件操作在开始前检查 ctx，命令执行可被中断。
package computer

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/maibot/maibot/internal/config"
)

// SSH 认证类型常量。
const (
	SSHAuthKey      = "key"
	SSHAuthPassword = "password"

	// SSHDefaultPort 是 SSH 默认端口。
	SSHDefaultPort = 22

	defaultSSHConnectTimeout = 15 * time.Second
)

// ErrSSHExecutorClosed 表示 SSH 执行器已关闭，不再接受新操作。
var ErrSSHExecutorClosed = errors.New("SSH 执行器已关闭")

// SSHOptions 是 SSHExecutor 的连接参数与安全策略。
//
// 凭据（PrivateKeyPEM / Passphrase / Password）只存在于内存中，不会写入磁盘、
// 不会被打印，也不会出现在错误信息里。
type SSHOptions struct {
	// Host 是远端主机名或 IP（必填）。
	Host string
	// Port 是 SSH 端口，0 表示默认 22。
	Port int
	// User 是 SSH 用户名（必填）。
	User string
	// AuthType 是认证方式："key" / "password"；为空时按已提供的凭据推断。
	AuthType string
	// PrivateKeyPEM 是 PEM 编码的私钥内容（AuthType=key 必填）。
	PrivateKeyPEM []byte
	// Passphrase 是加密私钥的口令（可选）。
	Passphrase string
	// Password 是登录密码（AuthType=password 必填）。
	Password string

	// HostKeyFingerprint 是期望的主机公钥指纹（ssh.FingerprintSHA256 格式，如 "SHA256:..."）。
	HostKeyFingerprint string
	// KnownHostsPath 是 known_hosts 文件路径（可选；与指纹可同时配置，均须通过）。
	KnownHostsPath string
	// KnownHostsData 是 known_hosts 内容（可选，格式同 OpenSSH known_hosts；
	// 支持明文主机/通配符条目，带哈希的 |1| 条目请使用 KnownHostsPath 或指纹）。
	KnownHostsData []byte
	// InsecureSkipHostKeyVerify 仅用于测试夹具：跳过主机密钥校验。
	// 默认 false；生产环境必须提供 HostKeyFingerprint 或 KnownHosts。
	InsecureSkipHostKeyVerify bool

	// ConnectTimeout 是 TCP 连接 + SSH 握手超时，<=0 使用 15s。
	ConnectTimeout time.Duration
	// CommandTimeout 是默认命令超时，<=0 使用 60s。
	CommandTimeout time.Duration
	// KeepaliveInterval 是 keepalive 间隔；<=0 关闭 keepalive。
	KeepaliveInterval time.Duration

	// WorkingDir 是远端工作目录（必填，POSIX 绝对路径）。
	WorkingDir string

	// ReadOnly 为 true 时禁止 write_file，并拒绝常见写操作命令。
	ReadOnly bool
	// AllowNetwork 为 false 时拒绝常见网络命令（curl/wget/nc/ssh 等）。
	// 注意：这只是策略层标记，无法阻止任意远端程序（如 python/git）访问网络；
	// 真正的无网络隔离需要远端网络命名空间/防火墙。
	AllowNetwork bool
	// AllowedCommands 非空时启用允许列表：条目可为可执行名（如 "git"、"ls"）
	// 或命令前缀（如 "git status"、"docker ps"）。allowlist 模式下拒绝 shell 串联/
	// 重定向/命令替换与解释器内联代码。
	AllowedCommands []string
	// DeniedCommands 追加到默认禁止命令名（DefaultDenylist）之后的条目。
	DeniedCommands []string
	// DeniedPatterns 是正则表达式列表，命中完整命令即拒绝（返回 ErrCommandDenied）。
	DeniedPatterns []string
	// MaxOutputBytes 是 stdout/stderr 单流保留上限，<=0 使用默认 64 KiB（超出截断并标记 Truncated）。
	MaxOutputBytes int
	// MaxFileBytes 是单文件读写上限，<=0 使用默认 1 MiB。
	MaxFileBytes int
}

// SSHExecutor 是实现了 Executor 的 SSH 远程执行器。
//
// 连接按需建立并复用：首次操作时连接，后续操作共享同一 SSH 连接与会话通道；
// 连接出错时自动丢弃并在下一次操作重连。Close 释放连接并阻止后续操作。
type SSHExecutor struct {
	opts SSHOptions

	auth       []ssh.AuthMethod
	hostKeyCB  ssh.HostKeyCallback
	rootLex    string
	deniedCmds []string
	deniedRes  []*regexp.Regexp
	allowed    allowedCommandSet
	netDenied  map[string]struct{}

	mu     sync.Mutex
	state  *sshConnState
	closed bool
	connMu sync.Mutex
}

type sshConnState struct {
	client *ssh.Client
	sftp   *sftp.Client
	root   string
	stop   chan struct{}
	once   sync.Once
}

func (st *sshConnState) shutdown() {
	st.once.Do(func() {
		close(st.stop)
		if st.sftp != nil {
			_ = st.sftp.Close()
		}
		if st.client != nil {
			_ = st.client.Close()
		}
	})
}

// allowedCommandSet 是解析后的 SSH 允许列表。
type allowedCommandSet struct {
	names    []string
	prefixes []string
}

// sshDeniedNetworkCommands 是 AllowNetwork=false 时拒绝的常见网络命令名。
var sshDeniedNetworkCommands = map[string]struct{}{
	"curl": {}, "wget": {}, "nc": {}, "netcat": {}, "ncat": {}, "socat": {},
	"telnet": {}, "ftp": {}, "tftp": {}, "ssh": {}, "scp": {}, "sftp": {},
	"rsync": {}, "ssh-keyscan": {}, "ping": {}, "ping6": {}, "traceroute": {},
	"tracepath": {}, "dig": {}, "nslookup": {}, "host": {}, "whois": {},
	"iptables": {}, "ip6tables": {}, "nft": {}, "ufw": {},
}

// sshDeniedReadOnlyCommands 是 ReadOnly=true 时拒绝的常见写操作命令名。
var sshDeniedReadOnlyCommands = map[string]struct{}{
	"mkdir": {}, "rmdir": {}, "touch": {}, "cp": {}, "mv": {}, "rm": {},
	"ln": {}, "chmod": {}, "chown": {}, "chgrp": {}, "truncate": {},
	"dd": {}, "install": {}, "tee": {}, "shred": {}, "mktemp": {},
}

// NewSSHExecutor 校验配置并创建 SSH 执行器（不会立即建立网络连接）。
// 传入参数非法、凭据缺失、主机密钥校验配置缺失或正则无效时返回错误。
func NewSSHExecutor(opts SSHOptions) (*SSHExecutor, error) {
	opts.Host = strings.TrimSpace(opts.Host)
	if opts.Host == "" {
		return nil, errors.New("SSH 配置缺少 Host")
	}
	if opts.Port == 0 {
		opts.Port = SSHDefaultPort
	}
	if opts.Port < 1 || opts.Port > 65535 {
		return nil, fmt.Errorf("SSH 端口无效: %d", opts.Port)
	}
	opts.User = strings.TrimSpace(opts.User)
	if opts.User == "" {
		return nil, errors.New("SSH 配置缺少 User")
	}
	opts.WorkingDir = strings.TrimSpace(opts.WorkingDir)
	if opts.WorkingDir == "" {
		return nil, errors.New("SSH 配置缺少 WorkingDir")
	}
	if strings.ContainsRune(opts.WorkingDir, '\x00') || !strings.HasPrefix(opts.WorkingDir, "/") {
		return nil, errors.New("SSH WorkingDir 必须是绝对 POSIX 路径（以 / 开头）")
	}
	rootLex := path.Clean(opts.WorkingDir)
	if rootLex == "." || rootLex == "/" || !strings.HasPrefix(rootLex, "/") {
		return nil, errors.New("SSH WorkingDir 不能是根目录或不合法路径")
	}
	opts.WorkingDir = rootLex

	authType := strings.ToLower(strings.TrimSpace(opts.AuthType))
	if authType == "" {
		switch {
		case len(opts.PrivateKeyPEM) > 0:
			authType = SSHAuthKey
		case opts.Password != "":
			authType = SSHAuthPassword
		}
	}
	var auth []ssh.AuthMethod
	switch authType {
	case SSHAuthKey:
		if len(opts.PrivateKeyPEM) == 0 {
			return nil, errors.New("SSH key 认证缺少 PrivateKeyPEM")
		}
		var signer ssh.Signer
		var err error
		if opts.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(opts.PrivateKeyPEM, []byte(opts.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(opts.PrivateKeyPEM)
		}
		if err != nil {
			// 不把密钥内容/口令放进错误信息；x/crypto 的错误只描述格式或口令问题。
			return nil, fmt.Errorf("解析 SSH 私钥失败（格式或口令不正确）: %v", sanitizeSSHKeyError(err))
		}
		auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	case SSHAuthPassword:
		if opts.Password == "" {
			return nil, errors.New("SSH password 认证缺少 Password")
		}
		auth = []ssh.AuthMethod{ssh.Password(opts.Password)}
	default:
		return nil, fmt.Errorf("不支持的 SSH AuthType %q（只支持 key / password）", opts.AuthType)
	}

	hostKeyCB, err := buildHostKeyCallback(opts)
	if err != nil {
		return nil, err
	}

	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = defaultSSHConnectTimeout
	}
	if opts.CommandTimeout <= 0 {
		opts.CommandTimeout = defaultTimeout
	}
	if opts.MaxOutputBytes <= 0 {
		opts.MaxOutputBytes = maxOutputBytes
	}
	if opts.MaxFileBytes <= 0 {
		opts.MaxFileBytes = maxToolFileBytes
	}

	deniedCmds := append([]string(nil), DefaultDenylist...)
	deniedCmds = append(deniedCmds, opts.DeniedCommands...)
	deniedRes := make([]*regexp.Regexp, 0, len(opts.DeniedPatterns))
	for _, pattern := range opts.DeniedPatterns {
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		re, compileErr := regexp.Compile(pattern)
		if compileErr != nil {
			return nil, fmt.Errorf("SSH DeniedPatterns 中的正则无效 %q: %w", pattern, compileErr)
		}
		deniedRes = append(deniedRes, re)
	}

	var allowed allowedCommandSet
	for _, raw := range opts.AllowedCommands {
		entry := strings.Join(strings.Fields(raw), " ")
		if entry == "" {
			continue
		}
		if strings.ContainsAny(entry, " \t") {
			allowed.prefixes = append(allowed.prefixes, entry)
		} else {
			name := normalizeCommandToken(entry)
			if name != "" {
				allowed.names = append(allowed.names, name)
			}
		}
	}

	return &SSHExecutor{
		opts:       opts,
		auth:       auth,
		hostKeyCB:  hostKeyCB,
		rootLex:    rootLex,
		deniedCmds: deniedCmds,
		deniedRes:  deniedRes,
		allowed:    allowed,
		netDenied:  sshDeniedNetworkCommands,
	}, nil
}

// sanitizeSSHKeyError 只返回不含敏感数据的错误描述（私钥/口令绝不进入错误链）。
func sanitizeSSHKeyError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case strings.Contains(err.Error(), "passphrase"):
		return errors.New("私钥已加密且口令缺失或不正确")
	case strings.Contains(err.Error(), "no key"):
		return errors.New("未找到有效私钥")
	default:
		return errors.New("私钥格式无效")
	}
}

// buildHostKeyCallback 构造主机密钥校验回调；未提供校验信息时失败关闭。
func buildHostKeyCallback(opts SSHOptions) (ssh.HostKeyCallback, error) {
	if opts.InsecureSkipHostKeyVerify {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	fingerprint := strings.TrimSpace(opts.HostKeyFingerprint)
	knownPath := strings.TrimSpace(opts.KnownHostsPath)
	hasKnownData := len(opts.KnownHostsData) > 0
	if fingerprint == "" && knownPath == "" && !hasKnownData {
		return nil, errors.New("SSH 必须配置 HostKeyFingerprint 或 KnownHostsPath/KnownHostsData 以校验主机密钥（InsecureSkipHostKeyVerify 仅用于测试）")
	}
	if fingerprint != "" && !strings.HasPrefix(fingerprint, "SHA256:") {
		return nil, errors.New("SSH HostKeyFingerprint 必须是 SHA256:<base64> 格式（ssh.FingerprintSHA256）")
	}
	var callbacks []ssh.HostKeyCallback
	if fingerprint != "" {
		expected := fingerprint
		callbacks = append(callbacks, func(_ string, _ net.Addr, key ssh.PublicKey) error {
			actual := ssh.FingerprintSHA256(key)
			if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
				return fmt.Errorf("SSH 主机密钥指纹不匹配（期望 %s，实际 %s）", expected, actual)
			}
			return nil
		})
	}
	if knownPath != "" {
		cb, err := knownhosts.New(knownPath)
		if err != nil {
			return nil, fmt.Errorf("加载 SSH KnownHostsPath 失败: %w", err)
		}
		callbacks = append(callbacks, cb)
	}
	if hasKnownData {
		cb, err := parseKnownHostsData(opts.KnownHostsData, opts.Host, opts.Port)
		if err != nil {
			return nil, err
		}
		callbacks = append(callbacks, cb)
	}
	if len(callbacks) == 1 {
		return callbacks[0], nil
	}
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		for _, cb := range callbacks {
			if err := cb(hostname, remote, key); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

type knownHostsEntry struct {
	patterns []string
	keyType  string
	keyBlob  []byte
}

// parseKnownHostsData 解析明文 known_hosts 内容（不支持 |1| 哈希条目；哈希条目会被忽略并导致校验失败）。
func parseKnownHostsData(data []byte, host string, port int) (ssh.HostKeyCallback, error) {
	var entries []knownHostsEntry
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "@") {
			// 证书/撤销标记条目不在支持范围内，忽略（失败关闭）。
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || strings.HasPrefix(fields[0], "|1|") {
			continue
		}
		blob, err := base64.StdEncoding.DecodeString(fields[2])
		if err != nil {
			continue
		}
		entries = append(entries, knownHostsEntry{
			patterns: strings.Split(fields[0], ","),
			keyType:  fields[1],
			keyBlob:  blob,
		})
	}
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		keyType := key.Type()
		blob := key.Marshal()
		for _, entry := range entries {
			hostMatch, negated := matchKnownHostsPatterns(entry.patterns, host, port)
			if negated {
				return fmt.Errorf("SSH 主机 %s 被 known_hosts 撤销/排除", host)
			}
			if !hostMatch {
				continue
			}
			if entry.keyType == keyType && len(entry.keyBlob) > 0 && bytesEqual(entry.keyBlob, blob) {
				return nil
			}
		}
		return fmt.Errorf("SSH 主机密钥未在 known_hosts 数据中找到匹配项: %s", host)
	}, nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare(a, b) == 1
}

func matchKnownHostsPatterns(patterns []string, host string, port int) (matched bool, negated bool) {
	for _, pattern := range patterns {
		neg := strings.HasPrefix(pattern, "!")
		if neg {
			pattern = strings.TrimPrefix(pattern, "!")
		}
		if knownHostsPatternMatches(pattern, host, port) {
			if neg {
				return false, true
			}
			matched = true
		}
	}
	return matched, false
}

// knownHostsPatternMatches 匹配单个 known_hosts 主机模式：
//   - "[host]:port" 形式按主机与端口分别比较（主机部分支持通配符）；
//   - 非方括号形式仅在默认端口 22 时按 host 匹配。
func knownHostsPatternMatches(pattern, host string, port int) bool {
	if strings.HasPrefix(pattern, "[") {
		end := strings.Index(pattern, "]:")
		if end < 0 {
			return false
		}
		hostPattern := pattern[1:end]
		portPattern := pattern[end+2:]
		if portPattern != strconv.Itoa(port) {
			return false
		}
		ok, err := path.Match(hostPattern, host)
		return err == nil && ok
	}
	if port != SSHDefaultPort {
		return false
	}
	ok, err := path.Match(pattern, host)
	return err == nil && ok
}

// Kind 返回 "ssh"。
func (e *SSHExecutor) Kind() string { return "ssh" }

// maxOutputBytesLimit 返回单流输出上限。
func (e *SSHExecutor) maxOutputBytesLimit() int {
	if e.opts.MaxOutputBytes > 0 {
		return e.opts.MaxOutputBytes
	}
	return maxOutputBytes
}

// maxFileBytesLimit 返回单文件上限。
func (e *SSHExecutor) maxFileBytesLimit() int {
	if e.opts.MaxFileBytes > 0 {
		return e.opts.MaxFileBytes
	}
	return maxToolFileBytes
}

// clientConfig 生成当前连接使用的 ssh.ClientConfig（不含日志/调试输出）。
func (e *SSHExecutor) clientConfig() *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            e.opts.User,
		Auth:            e.auth,
		HostKeyCallback: e.hostKeyCB,
		Timeout:         e.opts.ConnectTimeout,
	}
}

// getState 返回复用的连接；没有连接时按需建立。
func (e *SSHExecutor) getState(ctx context.Context) (*sshConnState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, ErrSSHExecutorClosed
	}
	if e.state != nil {
		st := e.state
		e.mu.Unlock()
		return st, nil
	}
	e.mu.Unlock()

	e.connMu.Lock()
	defer e.connMu.Unlock()
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, ErrSSHExecutorClosed
	}
	if e.state != nil {
		st := e.state
		e.mu.Unlock()
		return st, nil
	}
	e.mu.Unlock()

	st, err := e.connect(ctx)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		st.shutdown()
		return nil, ErrSSHExecutorClosed
	}
	e.state = st
	e.mu.Unlock()
	if e.opts.KeepaliveInterval > 0 {
		go e.keepalive(st)
	}
	return st, nil
}

// connect 建立 TCP + SSH + SFTP 连接并解析远端工作目录真实路径。
func (e *SSHExecutor) connect(ctx context.Context) (*sshConnState, error) {
	addr := net.JoinHostPort(e.opts.Host, strconv.Itoa(e.opts.Port))
	dialer := net.Dialer{Timeout: e.opts.ConnectTimeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("连接 SSH 目标 %s 失败: %w", addr, err)
	}
	deadline := time.Now().Add(e.opts.ConnectTimeout)
	_ = rawConn.SetDeadline(deadline)
	cc, chans, reqs, err := ssh.NewClientConn(rawConn, addr, e.clientConfig())
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("SSH 握手失败: %w", err)
	}
	// 连接建立阶段（握手 + SFTP 子系统 + 工作目录校验）整体受 ConnectTimeout 约束。
	client := ssh.NewClient(cc, chans, reqs)
	cleanup := func() {
		_ = client.Close()
		_ = rawConn.Close()
	}
	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("启动远端 SFTP 子系统失败: %w", err)
	}
	realRoot, err := sftpClient.RealPath(e.rootLex)
	if err != nil {
		_ = sftpClient.Close()
		cleanup()
		return nil, fmt.Errorf("解析远端工作目录失败: %w", err)
	}
	realRoot = normalizeRemoteRealPath(realRoot)
	if realRoot == "" || !strings.HasPrefix(realRoot, "/") {
		_ = sftpClient.Close()
		cleanup()
		return nil, errors.New("远端工作目录解析结果不是绝对路径")
	}
	info, err := sftpClient.Stat(realRoot)
	if err != nil {
		_ = sftpClient.Close()
		cleanup()
		return nil, fmt.Errorf("远端工作目录不可访问: %w", err)
	}
	if !info.IsDir() {
		_ = sftpClient.Close()
		cleanup()
		return nil, errors.New("远端工作目录不是目录")
	}
	_ = rawConn.SetDeadline(time.Time{})
	return &sshConnState{
		client: client,
		sftp:   sftpClient,
		root:   realRoot,
		stop:   make(chan struct{}),
	}, nil
}

// normalizeRemoteRealPath 规范化 SFTP RealPath 的返回值。
// 真实 OpenSSH 返回 POSIX 绝对路径；Windows 上的 pkg/sftp 服务端夹具返回 "C:/..."，
// 这里补前导 "/" 以保持统一的 POSIX 远程路径。
func normalizeRemoteRealPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		p = strings.ReplaceAll(p, "\\", "/")
		if len(p) >= 2 && p[1] == ':' && !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
	}
	return path.Clean(p)
}

// normalizeRemoteLinkTarget 规范化 ReadLink 返回的目标路径（相对路径按链接所在目录拼接）。
func normalizeRemoteLinkTarget(linkPath, target string) string {
	if runtime.GOOS == "windows" {
		target = strings.ReplaceAll(target, "\\", "/")
		if len(target) >= 2 && target[1] == ':' && !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
	}
	if !strings.HasPrefix(target, "/") {
		target = path.Join(path.Dir(linkPath), target)
	}
	return path.Clean(target)
}

// dropState 丢弃当前连接并关闭底层资源（下一次操作会按需重连）。
func (e *SSHExecutor) dropState(st *sshConnState) {
	if st == nil {
		return
	}
	e.mu.Lock()
	if e.state == st {
		e.state = nil
	}
	e.mu.Unlock()
	st.shutdown()
}

// keepalive 周期性发送 keepalive 请求；失败或超时后丢弃连接。
func (e *SSHExecutor) keepalive(st *sshConnState) {
	ticker := time.NewTicker(e.opts.KeepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-st.stop:
			return
		case <-ticker.C:
			done := make(chan error, 1)
			go func() {
				_, _, err := st.client.SendRequest("keepalive@openssh.com", true, nil)
				done <- err
			}()
			select {
			case <-st.stop:
				return
			case err := <-done:
				if err != nil {
					e.dropState(st)
					return
				}
			case <-time.After(e.opts.KeepaliveInterval):
				e.dropState(st)
				return
			}
		}
	}
}

// Close 释放 SSH/SFTP 连接并阻止后续操作；可重复调用。
func (e *SSHExecutor) Close() error {
	e.mu.Lock()
	e.closed = true
	st := e.state
	e.state = nil
	e.mu.Unlock()
	if st != nil {
		st.shutdown()
	}
	return nil
}

// Ping 检查连接可用（TCP/SSH/SFTP 可达且工作目录可 stat）。
func (e *SSHExecutor) Ping(ctx context.Context) error {
	st, err := e.getState(ctx)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, statErr := st.sftp.Stat(st.root); statErr != nil {
		e.dropState(st)
		return fmt.Errorf("SSH 目标不可用: %w", statErr)
	}
	return nil
}

// shellQuote 用 POSIX 单引号安全引用参数。
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// RunCommand 在远端工作目录内执行命令。
func (e *SSHExecutor) RunCommand(ctx context.Context, command string, timeout time.Duration) (*Result, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, errors.New("命令不能为空")
	}
	if err := e.validateCommand(command); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = e.opts.CommandTimeout
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("命令执行被取消: %w", err)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	st, err := e.getState(runCtx)
	if err != nil {
		return nil, fmt.Errorf("命令启动失败: %w", err)
	}
	session, err := st.client.NewSession()
	if err != nil {
		e.dropState(st)
		return nil, fmt.Errorf("创建 SSH 会话失败: %w", err)
	}
	defer func() { _ = session.Close() }()

	stdout := &cappedBuffer{max: e.maxOutputBytesLimit()}
	stderr := &cappedBuffer{max: e.maxOutputBytesLimit()}
	session.Stdout = stdout
	session.Stderr = stderr
	start := time.Now()
	// 远端 exec 默认使用登录 shell，不含工作目录参数；显式 cd 进入 WorkingDir。
	wrapped := "cd -- " + shellQuote(e.opts.WorkingDir) + " && " + command
	if err := session.Start(wrapped); err != nil {
		return nil, fmt.Errorf("命令启动失败: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- session.Wait() }()

	var waitErr error
	select {
	case waitErr = <-done:
	case <-runCtx.Done():
		// 先尽力通知远端终止，再关闭 session 通道解除 Wait 阻塞。
		_ = session.Signal(ssh.SIGTERM)
		_ = session.Close()
		select {
		case waitErr = <-done:
		case <-time.After(2 * time.Second):
			// 远端未响应关闭：丢弃连接，避免 Wait goroutine 泄漏。
			e.dropState(st)
			waitErr = runCtx.Err()
		}
	}

	result := &Result{
		Command:    command,
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		DurationMs: time.Since(start).Milliseconds(),
		Truncated:  stdout.truncated || stderr.truncated,
	}
	if waitErr != nil {
		var exitErr *ssh.ExitError
		var missing *ssh.ExitMissingError
		switch {
		case errors.As(waitErr, &exitErr):
			result.ExitCode = exitErr.ExitStatus()
		case errors.As(waitErr, &missing):
			result.ExitCode = -1
		default:
			result.ExitCode = -1
		}
	}
	if ctxErr := runCtx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return result, fmt.Errorf("命令执行超时（%s）: %w", timeout, ctxErr)
		}
		return result, fmt.Errorf("命令执行被取消: %w", ctxErr)
	}
	if waitErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(waitErr, &exitErr) {
			// 远端命令返回非零退出码：与本地一致，结果+无错误。
			return result, nil
		}
		var missing *ssh.ExitMissingError
		if errors.As(waitErr, &missing) {
			return result, fmt.Errorf("远端命令异常结束（未返回退出码）: %w", waitErr)
		}
		return result, fmt.Errorf("命令执行失败: %w", waitErr)
	}
	return result, nil
}

// validateCommand 执行远程命令策略校验。
func (e *SSHExecutor) validateCommand(command string) error {
	// 1) 默认禁止命令名 + 追加 DeniedCommands（复用本地 ValidateCommand 的分词/片段/编码命令检查）。
	if err := ValidateCommand(command, e.deniedCmds, nil); err != nil {
		return err
	}
	// 2) 自定义危险正则模式（denylist）。
	for _, re := range e.deniedRes {
		if re.MatchString(command) {
			return fmt.Errorf("%w: 命令匹配危险模式 %q", ErrCommandDenied, re.String())
		}
	}
	// 3) 网络策略标记：AllowNetwork=false 时拒绝常见网络命令。
	if !e.opts.AllowNetwork {
		if name := e.findDeniedCommandName(command, e.netDenied); name != "" {
			return fmt.Errorf("%w: 策略禁止网络命令 %q（AllowNetwork=false）", ErrCommandDenied, name)
		}
		if strings.Contains(command, "/dev/tcp/") || strings.Contains(command, "/dev/udp/") {
			return fmt.Errorf("%w: 策略禁止网络重定向（AllowNetwork=false）", ErrCommandDenied)
		}
	}
	// 4) ReadOnly 尽力拒绝常见写操作（严格只读请配合 AllowedCommands）。
	if e.opts.ReadOnly {
		if err := checkReadOnlyCommand(command); err != nil {
			return err
		}
	}
	// 5) AllowedCommands（可执行名 + 命令前缀）。
	if len(e.allowed.names) > 0 || len(e.allowed.prefixes) > 0 {
		if err := validateSSHAllowedCommand(command, e.allowed, e.deniedCmds); err != nil {
			return err
		}
	}
	return nil
}

// findDeniedCommandName 扫描命令 token/片段，命中集合中的命令名则返回该名字。
func (e *SSHExecutor) findDeniedCommandName(command string, denied map[string]struct{}) string {
	tokens, err := splitCommand(command)
	if err != nil {
		return ""
	}
	for _, token := range tokens {
		for _, fragment := range commandFragments(token) {
			key := normalizeCommandToken(fragment)
			if key == "" {
				continue
			}
			if _, bad := denied[key]; bad {
				return fragment
			}
		}
	}
	return ""
}

// checkReadOnlyCommand 在 ReadOnly 模式下拒绝明显的写操作/重定向。
func checkReadOnlyCommand(command string) error {
	if strings.Contains(command, ">") {
		return fmt.Errorf("%w: 只读策略禁止输出重定向", ErrCommandDenied)
	}
	tokens, err := splitCommand(command)
	if err != nil {
		return err
	}
	for _, token := range tokens {
		for _, fragment := range commandFragments(token) {
			key := normalizeCommandToken(fragment)
			if key == "" {
				continue
			}
			if _, bad := sshDeniedReadOnlyCommands[key]; bad {
				return fmt.Errorf("%w: 只读策略禁止写操作命令 %q", ErrCommandDenied, fragment)
			}
			if (key == "sed" || key == "perl") && hasInPlaceFlag(tokens) {
				return fmt.Errorf("%w: 只读策略禁止原地编辑命令 %q -i", ErrCommandDenied, key)
			}
		}
	}
	return nil
}

func hasInPlaceFlag(tokens []string) bool {
	for _, token := range tokens {
		if token == "-i" || strings.HasPrefix(token, "-i") && !strings.HasPrefix(token, "--") {
			return true
		}
	}
	return false
}

// validateSSHAllowedCommand 校验 allowlist 模式下的命令。
func validateSSHAllowedCommand(command string, allowed allowedCommandSet, deniedCmds []string) error {
	// 允许列表模式不接受 shell 串联、重定向和命令替换。
	if hasAllowlistShellOperator(command) {
		return fmt.Errorf("%w: 允许列表模式只接受单条命令，不允许 shell 串联、重定向或命令替换", ErrCommandDenied)
	}
	normalized := strings.Join(strings.Fields(command), " ")
	for _, prefix := range allowed.prefixes {
		if normalized == prefix || strings.HasPrefix(normalized, prefix+" ") {
			return nil
		}
	}
	if len(allowed.names) > 0 {
		tokens, err := splitCommand(command)
		if err != nil {
			return err
		}
		if len(tokens) == 0 {
			return errors.New("命令不能为空")
		}
		name := normalizeCommandToken(tokens[0])
		for _, candidate := range allowed.names {
			if name == candidate {
				// 嵌套 shell 载体/解释器内联代码仍按本地 allowlist 规则拒绝。
				if err := validateAllowlistedCommand(command, tokens, deniedCmds, allowed.names, 0); err != nil {
					return err
				}
				return nil
			}
		}
		return fmt.Errorf("%w: 命令 %q 不在允许列表中", ErrCommandDenied, tokens[0])
	}
	return fmt.Errorf("%w: 命令不在允许列表中", ErrCommandDenied)
}

// lexicalRemotePath 做字面路径限制：必须落在 rootLex 内（拒绝 .. 与越界绝对路径）。
func (e *SSHExecutor) lexicalRemotePath(input string) (string, error) {
	if strings.ContainsRune(input, '\x00') {
		return "", errors.New("路径包含非法字符")
	}
	root := e.rootLex
	if input == "" {
		return root, nil
	}
	var full string
	if strings.HasPrefix(input, "/") {
		full = path.Clean(input)
	} else {
		full = path.Clean(path.Join(root, input))
	}
	if !remoteWithin(root, full) {
		return "", ErrPathEscape
	}
	return full, nil
}

// remoteWithin 判断 p 是否位于 root 之内（含 root 本身）。
func remoteWithin(root, p string) bool {
	if p == root {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(p, "/") && p != "/"
	}
	return strings.HasPrefix(p, root+"/")
}

// remoteRel 返回 p 相对 root 的相对路径（要求 remoteWithin 为真）。
func remoteRel(root, p string) string {
	if p == root {
		return "."
	}
	if root == "/" {
		return strings.TrimPrefix(p, "/")
	}
	return strings.TrimPrefix(p, root+"/")
}

// mapRemotePath 把调用方路径映射为远端 canonical root 下的逻辑绝对路径（不做符号链接解析）。
func (e *SSHExecutor) mapRemotePath(state *sshConnState, input string) (string, error) {
	fullLex, err := e.lexicalRemotePath(input)
	if err != nil {
		return "", err
	}
	rel := remoteRel(e.rootLex, fullLex)
	if rel == "." {
		return state.root, nil
	}
	abs := path.Join(state.root, rel)
	if !remoteWithin(state.root, abs) {
		return "", ErrPathEscape
	}
	return abs, nil
}

// resolveRemoteFollow 逐级解析符号链接，返回最终真实目标路径；拒绝任何指向 root 之外的链接。
//
// 与本地 ensureNoSymlinkEscape 类似：链接目标必须在 root 内，嵌套深度有上限；
// 尚不存在的尾部路径会在已解析的父目录后按字面拼接（用于新建文件）。
func resolveRemoteFollow(ctx context.Context, client *sftp.Client, root, abs string, depth int) (string, error) {
	if depth > maxSymlinkDepth {
		return "", errors.New("路径越界：符号链接嵌套层级过深")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !remoteWithin(root, abs) {
		return "", ErrPathEscape
	}
	if abs == root {
		return root, nil
	}
	rel := remoteRel(root, abs)
	parts := strings.Split(rel, "/")
	resolved := root
	for index := 0; index < len(parts); index++ {
		part := parts[index]
		if part == "" || part == "." {
			continue
		}
		next := path.Join(resolved, part)
		info, err := client.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				// 尚不存在的尾部：按字面拼接剩余部分。
				tail := append([]string{next}, parts[index+1:]...)
				final := path.Clean(path.Join(tail...))
				if !remoteWithin(root, final) {
					return "", ErrPathEscape
				}
				return final, nil
			}
			return "", fmt.Errorf("检查远端路径失败: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, linkErr := client.ReadLink(next)
			if linkErr != nil {
				return "", fmt.Errorf("解析远端符号链接失败: %w", linkErr)
			}
			target = normalizeRemoteLinkTarget(next, target)
			if !remoteWithin(root, target) {
				return "", ErrPathEscape
			}
			resolvedTarget, resolveErr := resolveRemoteFollow(ctx, client, root, target, depth+1)
			if resolveErr != nil {
				return "", resolveErr
			}
			resolved = resolvedTarget
			continue
		}
		resolved = next
	}
	return path.Clean(resolved), nil
}

// resolveRemoteTarget 返回映射后的逻辑路径与解析符号链接后的真实路径。
func (e *SSHExecutor) resolveRemoteTarget(ctx context.Context, state *sshConnState, input string) (logical string, resolved string, err error) {
	logical, err = e.mapRemotePath(state, input)
	if err != nil {
		return "", "", err
	}
	resolved, err = resolveRemoteFollow(ctx, state.sftp, state.root, logical, 0)
	if err != nil {
		return "", "", err
	}
	return logical, resolved, nil
}

// ReadFile 读取远端工作目录内的文本文件（返回结构兼容 read_file 工具）。
func (e *SSHExecutor) ReadFile(ctx context.Context, req FileReadRequest) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("读取文件被取消: %w", err)
	}
	offset, limit := normalizeReadRange(req.Offset, req.Limit)
	st, err := e.getState(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}
	_, target, err := e.resolveRemoteTarget(ctx, st, req.Path)
	if err != nil {
		return nil, err
	}
	info, err := st.sftp.Stat(target)
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}
	if info.IsDir() {
		return nil, errors.New("读取文件失败: 目标路径是目录")
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("读取文件失败: 目标不是普通文件（%s）：拒绝读写 FIFO、设备文件等特殊文件", path.Base(target))
	}
	maxBytes := e.maxFileBytesLimit()
	if info.Size() > int64(maxBytes) {
		return nil, fmt.Errorf("文件超过 %d 字节上限", maxBytes)
	}
	file, err := st.sftp.Open(target)
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, int64(maxBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("文件超过 %d 字节上限", maxBytes)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("读取文件被取消: %w", err)
	}

	lines := strings.Split(string(data), "\n")
	totalLines := len(lines)
	start := offset - 1
	if start > totalLines {
		start = totalLines
	}
	end := start + limit
	if end > totalLines {
		end = totalLines
	}
	selected := append([]string(nil), lines[start:end]...)
	truncatedLineCount := 0
	for index, line := range selected {
		if len(line) <= readMaxLineLength {
			continue
		}
		selected[index] = line[:readMaxLineLength] + lineTruncatedMarker
		truncatedLineCount++
	}
	content := strings.Join(selected, "\n")
	trimmed, linesKept, truncatedByChars := trimToCharBudget(content, readMaxChars)
	content = trimmed
	nextOffset := 0
	if truncatedByChars {
		nextOffset = start + linesKept + 1
	}
	result := map[string]any{
		"path":        req.Path,
		"offset":      offset,
		"limit":       limit,
		"total_lines": totalLines,
		"size":        len(content),
		"content":     content,
	}
	if end < totalLines || truncatedByChars {
		result["truncated"] = true
	}
	if truncatedLineCount > 0 {
		result["truncated_lines"] = true
		result["line_hint"] = fmt.Sprintf(
			"有 %d 行超过 %d 字符，已整行截断（行尾带 %s 标记）；这些行没有完整读到，不能原样写回。",
			truncatedLineCount, readMaxLineLength, lineTruncatedMarker)
	}
	if nextOffset > 0 {
		result["next_offset"] = nextOffset
		result["truncated_by"] = "bytes"
		result["hint"] = fmt.Sprintf(
			"读取在 %d 字符的预算处截断（保留了 %d 行，显示第 %d-%d 行，共 %d 行）。"+
				"用 offset=%d 继续读。", readMaxChars, linesKept, offset, nextOffset-1, totalLines, nextOffset)
	}
	return result, nil
}

// WriteFile 写入远端工作目录内的文件（临时文件 + rename 提交；ReadOnly 时拒绝）。
func (e *SSHExecutor) WriteFile(ctx context.Context, req FileWriteRequest) (map[string]any, error) {
	if e.opts.ReadOnly {
		return nil, fmt.Errorf("%w: 只读策略禁止写入文件", ErrCommandDenied)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("写入文件被取消: %w", err)
	}
	if len(req.Content) > e.maxFileBytesLimit() {
		return nil, fmt.Errorf("写入内容超过 %d 字节上限", e.maxFileBytesLimit())
	}
	st, err := e.getState(ctx)
	if err != nil {
		return nil, fmt.Errorf("写入文件失败: %w", err)
	}
	_, target, err := e.resolveRemoteTarget(ctx, st, req.Path)
	if err != nil {
		return nil, err
	}
	// 目标已存在时确认最终目标是普通文件（目录/FIFO/设备一律拒绝）。
	existing, statErr := st.sftp.Stat(target)
	exists := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		// 悬空链接等场景由后续操作自然报错；这里仅对明确的非普通文件失败关闭。
		if info, lstatErr := st.sftp.Lstat(target); lstatErr == nil {
			if info.IsDir() {
				return nil, errors.New("写入文件失败: 目标路径是目录")
			}
			if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
				return nil, fmt.Errorf("写入文件失败: 目标不是普通文件（%s）", path.Base(target))
			}
		}
	}
	if exists {
		if existing.IsDir() {
			return nil, errors.New("写入文件失败: 目标路径是目录")
		}
		if !existing.Mode().IsRegular() {
			return nil, fmt.Errorf("写入文件失败: 目标不是普通文件（%s）：拒绝写入 FIFO、设备文件等特殊文件", path.Base(target))
		}
	}
	mode := os.FileMode(0o644)
	if exists {
		mode = existing.Mode().Perm()
	}
	payload := req.Content
	if req.Append {
		if exists {
			if existing.Size()+int64(len(req.Content)) > int64(e.maxFileBytesLimit()) {
				return nil, fmt.Errorf("写入后文件将超过 %d 字节上限", e.maxFileBytesLimit())
			}
			file, openErr := st.sftp.Open(target)
			if openErr != nil {
				return nil, fmt.Errorf("读取待追加的文件失败: %w", openErr)
			}
			old, readErr := io.ReadAll(io.LimitReader(file, int64(e.maxFileBytesLimit())+1))
			_ = file.Close()
			if readErr != nil {
				return nil, fmt.Errorf("读取待追加的文件失败: %w", readErr)
			}
			if len(old)+len(req.Content) > e.maxFileBytesLimit() {
				return nil, fmt.Errorf("写入后文件将超过 %d 字节上限", e.maxFileBytesLimit())
			}
			payload = string(old) + req.Content
		}
	}
	dir := path.Dir(target)
	if err := st.sftp.MkdirAll(dir); err != nil {
		return nil, fmt.Errorf("创建目录失败: %w", err)
	}
	tempName, err := newSpillName(writeTempPrefix)
	if err != nil {
		return nil, fmt.Errorf("写入文件失败: %w", err)
	}
	temp := path.Join(dir, tempName)
	file, err := st.sftp.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return nil, fmt.Errorf("写入临时文件失败: %w", err)
	}
	if _, err := io.WriteString(file, payload); err != nil {
		_ = file.Close()
		_ = st.sftp.Remove(temp)
		return nil, fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = st.sftp.Remove(temp)
		return nil, fmt.Errorf("关闭临时文件失败: %w", err)
	}
	_ = st.sftp.Chmod(temp, mode)
	if err := st.sftp.Rename(temp, target); err != nil {
		// SFTP v3 的 RENAME 在目标存在时可能失败（例如 Windows 服务端）：先删目标再重试。
		if removeErr := st.sftp.Remove(target); removeErr != nil && !os.IsNotExist(removeErr) {
			_ = st.sftp.Remove(temp)
			return nil, fmt.Errorf("提交写入失败: %w", err)
		}
		if renameErr := st.sftp.Rename(temp, target); renameErr != nil {
			_ = st.sftp.Remove(temp)
			return nil, fmt.Errorf("提交写入失败: %w", renameErr)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("写入文件被取消: %w", err)
	}
	return map[string]any{"path": req.Path, "size": len(payload)}, nil
}

// ListDir 单层列出远端工作目录内的条目（结构与 list_dir 工具一致）。
func (e *SSHExecutor) ListDir(ctx context.Context, req DirListRequest) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("读取目录被取消: %w", err)
	}
	limit := req.Limit
	if limit > listMaxLimit {
		limit = listMaxLimit
	}
	if limit < 1 {
		limit = 1
	}
	st, err := e.getState(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取目录失败: %w", err)
	}
	_, target, err := e.resolveRemoteTarget(ctx, st, req.Path)
	if err != nil {
		return nil, err
	}
	entries, err := st.sftp.ReadDir(target)
	if err != nil {
		return nil, fmt.Errorf("读取目录失败: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	total := 0
	items := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if IsWriteTempName(name) {
			continue
		}
		total++
		if len(items) >= limit {
			continue
		}
		lstat, lstatErr := st.sftp.Lstat(path.Join(target, name))
		info := lstat
		if lstatErr != nil {
			info = entry
		}
		isLink := info.Mode()&os.ModeSymlink != 0
		item := map[string]any{"name": name, "is_dir": info.IsDir()}
		switch {
		case lstatErr != nil:
			// 拿不到 lstat 就只给名字与目录标记。
		case isLink:
			item["is_link"] = true
		case !info.Mode().IsRegular():
			item["is_link"] = true
		case !info.IsDir():
			item["size"] = info.Size()
		}
		items = append(items, item)
	}
	result := map[string]any{
		"path":        req.Path,
		"total_count": total,
		"items":       items,
	}
	if total > len(items) {
		result["truncated"] = true
		result["limit_reason"] = fmt.Sprintf("目录里有 %d 个条目，只返回前 %d 个。", total, len(items))
	}
	return result, nil
}

// SearchFiles 在远端工作目录内按文件名或内容搜索（不跟随符号链接，结果有界）。
func (e *SSHExecutor) SearchFiles(ctx context.Context, req SearchRequest) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("搜索被取消: %w", err)
	}
	st, err := e.getState(ctx)
	if err != nil {
		return nil, err
	}
	_, searchRoot, err := e.resolveRemoteTarget(ctx, st, req.Path)
	if err != nil {
		return nil, err
	}
	rootInfo, err := st.sftp.Stat(searchRoot)
	if err != nil {
		return nil, fmt.Errorf("搜索路径不存在: %w", err)
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("搜索路径不是目录: %s", req.Path)
	}
	var contentRe *regexp.Regexp
	if req.Target == "content" {
		contentRe, err = regexp.Compile(req.Pattern)
		if err != nil {
			return nil, fmt.Errorf("正则表达式无效: %w", err)
		}
	} else {
		if _, matchErr := path.Match(req.Pattern, "probe"); matchErr != nil {
			return nil, fmt.Errorf("文件名匹配式无效: %w", matchErr)
		}
	}
	if req.FileGlob != "" {
		if _, matchErr := path.Match(req.FileGlob, "probe"); matchErr != nil {
			return nil, fmt.Errorf("file_glob 无效: %w", matchErr)
		}
	}
	maxBytes := e.maxFileBytesLimit()
	limit, offset := req.Limit, req.Offset
	if limit > searchMaxLimit {
		limit = searchMaxLimit
	}
	if limit < 1 {
		limit = 1
	}
	if offset < 0 {
		offset = 0
	}

	var hits []searchHit
	var files []searchHit
	counts := map[string]int{}
	visited := 0
	skipped := 0
	traversalCut := false

	// 搜索根相对 workspace 的前缀（用于结果中的相对路径）。
	rootRelPrefix := ""
	if rel := remoteRel(st.root, searchRoot); rel != "." {
		rootRelPrefix = rel
	}

	var walk func(dir string) bool
	walk = func(dir string) bool {
		if ctx.Err() != nil {
			return false
		}
		entries, readErr := st.sftp.ReadDir(dir)
		if readErr != nil {
			skipped++
			return true
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			name := entry.Name()
			if IsWriteTempName(name) {
				continue
			}
			fullPath := path.Join(dir, name)
			info, lstatErr := st.sftp.Lstat(fullPath)
			if lstatErr != nil {
				skipped++
				continue
			}
			// 不跟随符号链接 / 特殊文件（结果有界且不逃逸）。
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if info.IsDir() {
				if !walk(fullPath) {
					return false
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			visited++
			if visited > searchMaxVisited {
				traversalCut = true
				return false
			}
			relative := name
			if dir != searchRoot {
				relative = path.Join(strings.TrimPrefix(dir, searchRoot+"/"), name)
			}
			if rootRelPrefix != "" {
				relative = path.Join(rootRelPrefix, relative)
			}
			if req.FileGlob != "" {
				matched, matchErr := path.Match(req.FileGlob, name)
				if matchErr != nil || !matched {
					continue
				}
			}
			if req.Target == "files" {
				files = append(files, searchHit{path: relative, mtime: info.ModTime().UnixNano()})
				continue
			}
			if info.Size() > int64(maxBytes) {
				continue
			}
			file, openErr := st.sftp.Open(fullPath)
			if openErr != nil {
				skipped++
				continue
			}
			data, dataErr := io.ReadAll(io.LimitReader(file, int64(maxBytes)+1))
			_ = file.Close()
			if dataErr != nil || len(data) > maxBytes {
				skipped++
				continue
			}
			if looksBinary(data) {
				continue
			}
			fileLines := strings.Split(string(data), "\n")
			emitted := make(map[int]bool, len(fileLines))
			for index, line := range fileLines {
				if !contentRe.MatchString(line) {
					continue
				}
				counts[relative]++
				if req.OutputMode == "count" {
					continue
				}
				hits = append(hits, searchHit{
					path:    relative,
					line:    index + 1,
					content: truncateForSearch(line, searchMaxMatchLine),
					mtime:   info.ModTime().UnixNano(),
				})
				if req.Context <= 0 {
					continue
				}
				from := index - req.Context
				if from < 0 {
					from = 0
				}
				to := index + req.Context
				if to >= len(fileLines) {
					to = len(fileLines) - 1
				}
				for ctxIndex := from; ctxIndex <= to; ctxIndex++ {
					if ctxIndex == index || emitted[ctxIndex] {
						continue
					}
					emitted[ctxIndex] = true
					hits = append(hits, searchHit{
						path:      relative,
						line:      ctxIndex + 1,
						content:   truncateForSearch(fileLines[ctxIndex], searchMaxMatchLine),
						mtime:     info.ModTime().UnixNano(),
						isContext: true,
					})
				}
			}
		}
		return true
	}
	walk(searchRoot)

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("搜索被取消: %w", ctxErr)
	}

	result := map[string]any{}
	limitReason := ""
	if traversalCut {
		limitReason = fmt.Sprintf("遍历访问超过 %d 个文件，已提前停止（结果可能不完整）", searchMaxVisited)
	}
	switch {
	case req.Target == "files":
		if req.Order == "modified" {
			sort.SliceStable(files, func(i, j int) bool { return files[i].mtime > files[j].mtime })
		}
		total := len(files)
		page := sliceSearchHits(files, offset, limit)
		names := make([]string, 0, len(page))
		for _, hit := range page {
			names = append(names, hit.path)
		}
		result["total_count"] = total
		if len(names) > 0 {
			result["files"] = names
		}
		if total > offset+limit {
			limitReason = "结果超过上限，已截断；可用 offset/limit 继续取后续结果。"
		}
	case req.OutputMode == "count":
		total := 0
		for _, value := range counts {
			total += value
		}
		result["total_count"] = total
		if len(counts) > 0 {
			result["counts"] = counts
		}
		if total > offset+limit {
			limitReason = "结果超过上限，已截断；可用 offset/limit 继续取后续结果。"
		}
	default:
		total := len(hits)
		page := sliceSearchHits(hits, offset, limit)
		matches := make([]map[string]any, 0, len(page))
		for _, hit := range page {
			item := map[string]any{
				"path": hit.path, "line": hit.line, "content": hit.content,
			}
			if hit.isContext {
				item["is_context"] = true
			}
			matches = append(matches, item)
		}
		result["total_count"] = total
		if len(matches) > 0 {
			result["matches"] = matches
		}
		if total > offset+limit {
			limitReason = "结果超过上限，已截断；可用 offset/limit 继续取后续结果。"
		}
	}
	if limitReason != "" {
		result["truncated"] = true
		result["total_count_is_lower_bound"] = true
		result["limit_reason"] = limitReason
	}
	if skipped > 0 {
		result["warning"] = fmt.Sprintf("有 %d 个路径读不了，已跳过。", skipped)
	}
	return result, nil
}

// Stat 返回远端路径本身的元数据（lstat 语义，不跟随最终符号链接；路径越界会拒绝）。
func (e *SSHExecutor) Stat(ctx context.Context, pathArg string) (*StatResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	st, err := e.getState(ctx)
	if err != nil {
		return nil, err
	}
	logical, err := e.mapRemotePath(st, pathArg)
	if err != nil {
		return nil, err
	}
	// 先做符号链接越界检查（含最终链接目标）。
	if _, err := resolveRemoteFollow(ctx, st.sftp, st.root, logical, 0); err != nil {
		return nil, err
	}
	info, err := st.sftp.Lstat(logical)
	if err != nil {
		return nil, err
	}
	return &StatResult{
		Path:    pathArg,
		Size:    info.Size(),
		IsDir:   info.IsDir(),
		IsLink:  info.Mode()&os.ModeSymlink != 0,
		Mode:    info.Mode().String(),
		ModTime: info.ModTime().Unix(),
	}, nil
}

// NewSSHService 创建绑定 SSHExecutor 的电脑沙盒服务（用于远程 sandbox target）。
//
// cfg 只用于启用开关、超时、状态持久化（WorkDir 是本地 runtime.json 目录，
// 每个目标应使用独立目录避免状态串扰）；远端工作目录由 opts.WorkingDir 决定。
// 调用方必须保证 cfg.Enabled 为 true 并调用 Start；Stop 会顺带 Close SSHExecutor。
func NewSSHService(cfg config.ComputerConfig, opts SSHOptions) (*Service, error) {
	exec, err := NewSSHExecutor(opts)
	if err != nil {
		return nil, err
	}
	svc := New(cfg)
	svc.SetExecutor(exec)
	return svc, nil
}

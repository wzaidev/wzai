// 本文件提供可复用的本地 fake SSH server 测试夹具：
//
//   - 使用 golang.org/x/crypto/ssh 在 127.0.0.1 随机端口监听；
//   - 支持 publickey / password 认证；
//   - 支持 exec 请求（解析 `cd -- '<WorkingDir>' && <command>` 包装，内置
//     echo/pwd/cat/sleep/exit/repeat/true/false 等最小命令集，跨平台不依赖本机 shell）；
//   - 支持 sftp 子系统（github.com/pkg/sftp 的 server，基于临时目录真实文件系统）。
package computer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type fakeSSHServer struct {
	t            *testing.T
	localRoot    string
	remoteRoot   string
	user         string
	password     string
	authorized   ssh.PublicKey
	serverSigner ssh.Signer
	publicKey    ssh.PublicKey
	listener     net.Listener
	config       *ssh.ServerConfig

	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	acceptCount int
	commands    []string
	activeExecs int
}

type fakeSSHServerOptions struct {
	user     string
	password string
	// authorizedKey 非 nil 时启用 publickey 认证并只接受该公钥。
	authorizedKey ssh.PublicKey
}

func newFakeSSHServer(t *testing.T, localRoot string, opts fakeSSHServerOptions) *fakeSSHServer {
	t.Helper()
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		t.Fatalf("创建 fake SSH 工作目录失败: %v", err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成假主机密钥失败: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("构造假主机 signer 失败: %v", err)
	}
	user := opts.user
	if user == "" {
		user = "tester"
	}
	s := &fakeSSHServer{
		t:            t,
		localRoot:    localRoot,
		remoteRoot:   fakeRemotePath(localRoot),
		user:         user,
		password:     opts.password,
		authorized:   opts.authorizedKey,
		serverSigner: signer,
		publicKey:    signer.PublicKey(),
		conns:        make(map[net.Conn]struct{}),
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if s.password != "" && c.User() == s.user && bytes.Equal(pass, []byte(s.password)) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("password rejected")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if s.authorized != nil && c.User() == s.user && bytes.Equal(key.Marshal(), s.authorized.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("public key rejected")
		},
	}
	cfg.AddHostKey(signer)
	s.config = cfg

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动 fake SSH 监听失败: %v", err)
	}
	s.listener = listener
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

// fakeRemotePath 把本地临时目录映射为 fake server 的 POSIX 风格远端路径。
func fakeRemotePath(local string) string {
	p := filepath.ToSlash(local)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

func (s *fakeSSHServer) host() string {
	return s.listener.Addr().(*net.TCPAddr).IP.String()
}

func (s *fakeSSHServer) port() int {
	return s.listener.Addr().(*net.TCPAddr).Port
}

func (s *fakeSSHServer) Close() {
	s.mu.Lock()
	listener := s.listener
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (s *fakeSSHServer) connectionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func (s *fakeSSHServer) accepts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acceptCount
}

func (s *fakeSSHServer) activeExecCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeExecs
}

func (s *fakeSSHServer) recordedCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

func (s *fakeSSHServer) acceptLoop() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.acceptCount++
		s.mu.Unlock()
		go s.handleConn(conn)
	}
}

func (s *fakeSSHServer) handleConn(raw net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, raw)
		s.mu.Unlock()
		_ = raw.Close()
	}()
	conn, chans, reqs, err := ssh.NewServerConn(raw, s.config)
	if err != nil {
		return
	}
	defer conn.Close()
	go func() {
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()
	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "only session supported")
			continue
		}
		channel, requests, err := newChan.Accept()
		if err != nil {
			continue
		}
		go s.handleSession(channel, requests)
	}
}

func (s *fakeSSHServer) handleSession(channel ssh.Channel, requests <-chan *ssh.Request) {
	var cancelMu sync.Mutex
	var cancel context.CancelFunc
	var execWG sync.WaitGroup
	defer func() {
		cancelMu.Lock()
		if cancel != nil {
			cancel()
		}
		cancelMu.Unlock()
		execWG.Wait()
		_ = channel.Close()
	}()

	for req := range requests {
		switch req.Type {
		case "exec":
			var payload struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			ctx, cancelFn := context.WithCancel(context.Background())
			cancelMu.Lock()
			cancel = cancelFn
			cancelMu.Unlock()
			s.mu.Lock()
			s.commands = append(s.commands, payload.Command)
			s.activeExecs++
			s.mu.Unlock()
			execWG.Add(1)
			go func(command string, runCtx context.Context) {
				defer execWG.Done()
				defer func() {
					s.mu.Lock()
					s.activeExecs--
					s.mu.Unlock()
				}()
				s.runCommand(runCtx, channel, command)
				cancelFn()
				// 命令结束后服务端主动发送 EOF/关闭通道（与 OpenSSH 行为一致）。
				_ = channel.Close()
			}(payload.Command, ctx)
		case "subsystem":
			var payload struct{ Name string }
			_ = ssh.Unmarshal(req.Payload, &payload)
			if payload.Name != "sftp" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			go func() {
				srv, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory(s.remoteRoot))
				if err != nil {
					return
				}
				_ = srv.Serve()
				// SFTP 客户端关闭通道后服务端也关闭本端，解除客户端 recv 等待。
				_ = channel.Close()
			}()
		case "signal":
			_ = req.Reply(true, nil)
			cancelMu.Lock()
			if cancel != nil {
				cancel()
			}
			cancelMu.Unlock()
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func sendFakeExitStatus(channel ssh.Channel, code int) {
	_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
}

func (s *fakeSSHServer) runCommand(ctx context.Context, channel ssh.Channel, command string) {
	cmd := command
	if strings.HasPrefix(cmd, "cd -- ") {
		rest := cmd[len("cd -- "):]
		if strings.HasPrefix(rest, "'") {
			if idx := strings.Index(rest[1:], "'"); idx >= 0 {
				dir := rest[1 : 1+idx]
				after := rest[1+idx+1:]
				if strings.HasPrefix(after, " && ") {
					if path.Clean(strings.ReplaceAll(dir, "\\", "/")) != s.remoteRoot {
						_, _ = io.WriteString(channel.Stderr(), "cd: no such directory: "+dir+"\n")
						sendFakeExitStatus(channel, 1)
						return
					}
					cmd = after[len(" && "):]
				}
			}
		}
	}
	tokens := fakeShellSplit(cmd)
	if len(tokens) == 0 {
		sendFakeExitStatus(channel, 0)
		return
	}
	args := tokens[1:]
	fail := func(message string, code int) {
		_, _ = io.WriteString(channel.Stderr(), message+"\n")
		sendFakeExitStatus(channel, code)
	}
	switch tokens[0] {
	case "pwd":
		_, _ = io.WriteString(channel, s.remoteRoot+"\n")
		sendFakeExitStatus(channel, 0)
	case "echo":
		if len(args) > 0 && args[0] == "-n" {
			_, _ = io.WriteString(channel, strings.Join(args[1:], " "))
		} else {
			_, _ = io.WriteString(channel, strings.Join(args, " ")+"\n")
		}
		sendFakeExitStatus(channel, 0)
	case "cat":
		if len(args) != 1 {
			fail("usage: cat <path>", 2)
			return
		}
		target, err := s.fakeLocalPath(args[0])
		if err != nil {
			fail("cat: "+err.Error(), 1)
			return
		}
		data, err := os.ReadFile(target)
		if err != nil {
			fail("cat: "+err.Error(), 1)
			return
		}
		_, _ = channel.Write(data)
		sendFakeExitStatus(channel, 0)
	case "sleep":
		if len(args) < 1 {
			fail("usage: sleep <seconds>", 2)
			return
		}
		seconds, err := strconv.ParseFloat(args[0], 64)
		if err != nil || seconds < 0 {
			fail("sleep: invalid duration", 2)
			return
		}
		timer := time.NewTimer(time.Duration(seconds * float64(time.Second)))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			sendFakeExitStatus(channel, 0)
		}
	case "exit":
		code := 0
		if len(args) > 0 {
			if parsed, err := strconv.Atoi(args[0]); err == nil {
				code = parsed
			}
		}
		sendFakeExitStatus(channel, code)
	case "repeat":
		if len(args) < 2 {
			fail("usage: repeat <n> <text>", 2)
			return
		}
		count, err := strconv.Atoi(args[0])
		if err != nil || count < 0 {
			fail("repeat: invalid count", 2)
			return
		}
		text := strings.Join(args[1:], " ")
		for i := 0; i < count; i++ {
			if ctx.Err() != nil {
				return
			}
			if _, err := io.WriteString(channel, text); err != nil {
				return
			}
		}
		sendFakeExitStatus(channel, 0)
	case "true":
		sendFakeExitStatus(channel, 0)
	case "false":
		sendFakeExitStatus(channel, 1)
	default:
		fail("fake-sh: command not found: "+tokens[0], 127)
	}
}

// fakeLocalPath 把 fake 命令里的路径限制在 fake server 的工作目录内。
func (s *fakeSSHServer) fakeLocalPath(input string) (string, error) {
	var rel string
	if strings.HasPrefix(input, "/") {
		if input != s.remoteRoot && !strings.HasPrefix(input, s.remoteRoot+"/") {
			return "", errors.New("path escapes working directory")
		}
		rel = strings.TrimPrefix(input, s.remoteRoot)
		rel = strings.TrimPrefix(rel, "/")
	} else {
		cleaned := path.Clean("/" + input)
		rel = strings.TrimPrefix(cleaned, "/")
	}
	full := filepath.Join(s.localRoot, filepath.FromSlash(rel))
	relCheck, err := filepath.Rel(s.localRoot, full)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes working directory")
	}
	return full, nil
}

// fakeShellSplit 做最小化的 shell 分词（支持单/双引号），仅用于 fake server 的测试命令。
func fakeShellSplit(command string) []string {
	var tokens []string
	var current strings.Builder
	inToken := false
	var quote rune
	for _, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				current.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if inToken {
				tokens = append(tokens, current.String())
				current.Reset()
				inToken = false
			}
		default:
			current.WriteRune(r)
			inToken = true
		}
	}
	if inToken {
		tokens = append(tokens, current.String())
	}
	return tokens
}

package computer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/maibot/maibot/internal/config"
)

// newSSHTestKey 生成测试用 ed25519 密钥并返回 OpenSSH PEM 与公钥。
func newSSHTestKey(t *testing.T, passphrase string) ([]byte, ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	var block *pem.Block
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "wzai-test", []byte(passphrase))
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "wzai-test")
	}
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return pem.EncodeToMemory(block), signer.PublicKey()
}

// baseSSHOptions 返回指向 fake server 的标准测试配置（key 认证 + 指纹校验）。
func baseSSHOptions(srv *fakeSSHServer, privateKey []byte) SSHOptions {
	return SSHOptions{
		Host:               srv.host(),
		Port:               srv.port(),
		User:               srv.user,
		AuthType:           SSHAuthKey,
		PrivateKeyPEM:      privateKey,
		HostKeyFingerprint: ssh.FingerprintSHA256(srv.publicKey),
		WorkingDir:         srv.remoteRoot,
		ConnectTimeout:     3 * time.Second,
		CommandTimeout:     5 * time.Second,
	}
}

func TestSSHExecutorRunCommandTimeoutAndClose(t *testing.T) {
	key, pub := newSSHTestKey(t, "")
	root := filepath.Join(t.TempDir(), "work")
	srv := newFakeSSHServer(t, root, fakeSSHServerOptions{authorizedKey: pub})
	exec, err := NewSSHExecutor(baseSSHOptions(srv, key))
	require.NoError(t, err)
	require.Equal(t, "ssh", exec.Kind())

	// 正常命令、工作目录、退出码。
	result, err := exec.RunCommand(context.Background(), "echo hello", 5*time.Second)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 0, result.ExitCode)
	assert.Equal(t, "hello\n", result.Stdout)
	assert.Empty(t, result.Stderr)
	assert.False(t, result.Truncated)

	result, err = exec.RunCommand(context.Background(), "pwd", 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, srv.remoteRoot, strings.TrimSpace(result.Stdout))

	result, err = exec.RunCommand(context.Background(), "exit 7", 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, 7, result.ExitCode)

	// 超时：返回部分结果 + DeadlineExceeded，并关闭 session/远端命令。
	start := time.Now()
	result, err = exec.RunCommand(context.Background(), "sleep 5", 200*time.Millisecond)
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotNil(t, result)
	assert.Less(t, elapsed, 3*time.Second, "超时应及时中断，不能等远端命令自然结束")
	require.Eventually(t, func() bool { return srv.activeExecCount() == 0 }, 3*time.Second, 20*time.Millisecond)

	// 超时后执行器仍可用（同一连接复用）。
	result, err = exec.RunCommand(context.Background(), "echo after-timeout", 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "after-timeout\n", result.Stdout)
	assert.Equal(t, 1, srv.accepts(), "后续操作应复用同一 SSH 连接")

	// context 取消同样能中断命令。
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	result, err = exec.RunCommand(cancelCtx, "sleep 5", 10*time.Second)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, result)
	require.Eventually(t, func() bool { return srv.activeExecCount() == 0 }, 3*time.Second, 20*time.Millisecond)

	// Ping 可用。
	require.NoError(t, exec.Ping(context.Background()))

	// Close 释放连接并阻止后续操作。
	require.NoError(t, exec.Close())
	require.Eventually(t, func() bool { return srv.connectionCount() == 0 }, 3*time.Second, 20*time.Millisecond,
		"Close 后应关闭底层 SSH 连接")
	_, err = exec.RunCommand(context.Background(), "echo x", time.Second)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrSSHExecutorClosed)
	require.ErrorIs(t, exec.Ping(context.Background()), ErrSSHExecutorClosed)
	require.NoError(t, exec.Close(), "Close 应可重复调用")
}

func TestSSHExecutorHostKeyVerificationAndAuth(t *testing.T) {
	key, pub := newSSHTestKey(t, "")
	root := filepath.Join(t.TempDir(), "work")
	srv := newFakeSSHServer(t, root, fakeSSHServerOptions{authorizedKey: pub})

	// 1) 未提供任何主机密钥校验信息：构造阶段拒绝（fail closed）。
	insecureOmitted := baseSSHOptions(srv, key)
	insecureOmitted.HostKeyFingerprint = ""
	_, err := NewSSHExecutor(insecureOmitted)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "主机密钥")

	// 2) 指纹不匹配：拒绝连接，错误不泄露私钥。
	_, otherPub := newSSHTestKey(t, "")
	wrongFP := baseSSHOptions(srv, key)
	wrongFP.HostKeyFingerprint = ssh.FingerprintSHA256(otherPub)
	execWrong, err := NewSSHExecutor(wrongFP)
	require.NoError(t, err)
	_, err = execWrong.RunCommand(context.Background(), "echo hi", 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "指纹不匹配")
	assert.NotContains(t, err.Error(), string(key))
	assert.NotContains(t, err.Error(), "PRIVATE KEY")
	require.NoError(t, execWrong.Close())

	// 3) 显式测试开关 InsecureSkipHostKeyVerify 可以连接。
	skipOpts := baseSSHOptions(srv, key)
	skipOpts.HostKeyFingerprint = ""
	skipOpts.InsecureSkipHostKeyVerify = true
	execSkip, err := NewSSHExecutor(skipOpts)
	require.NoError(t, err)
	_, err = execSkip.RunCommand(context.Background(), "echo skip", 2*time.Second)
	require.NoError(t, err)
	require.NoError(t, execSkip.Close())

	// 4) KnownHostsData：正确条目通过，错误公钥拒绝。
	hostPattern := fmt.Sprintf("[%s]:%d", srv.host(), srv.port())
	goodKnown := fmt.Sprintf("%s %s %s\n", hostPattern, srv.publicKey.Type(),
		base64.StdEncoding.EncodeToString(srv.publicKey.Marshal()))
	knownOpts := baseSSHOptions(srv, key)
	knownOpts.HostKeyFingerprint = ""
	knownOpts.KnownHostsData = []byte(goodKnown)
	execKnown, err := NewSSHExecutor(knownOpts)
	require.NoError(t, err)
	_, err = execKnown.RunCommand(context.Background(), "echo known", 2*time.Second)
	require.NoError(t, err)
	require.NoError(t, execKnown.Close())

	badKnown := fmt.Sprintf("%s %s %s\n", hostPattern, otherPub.Type(),
		base64.StdEncoding.EncodeToString(otherPub.Marshal()))
	badKnownOpts := baseSSHOptions(srv, key)
	badKnownOpts.HostKeyFingerprint = ""
	badKnownOpts.KnownHostsData = []byte(badKnown)
	execBadKnown, err := NewSSHExecutor(badKnownOpts)
	require.NoError(t, err)
	_, err = execBadKnown.RunCommand(context.Background(), "echo bad", 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "known_hosts")
	require.NoError(t, execBadKnown.Close())

	// 5) KnownHostsPath 文件同样可用。
	knownFile := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(knownFile, []byte(goodKnown), 0o600))
	pathOpts := baseSSHOptions(srv, key)
	pathOpts.HostKeyFingerprint = ""
	pathOpts.KnownHostsPath = knownFile
	execPath, err := NewSSHExecutor(pathOpts)
	require.NoError(t, err)
	_, err = execPath.RunCommand(context.Background(), "echo path", 2*time.Second)
	require.NoError(t, err)
	require.NoError(t, execPath.Close())

	// 6) 加密私钥 + passphrase；错误口令报错且不泄露口令/密钥。
	encKey, encPub := newSSHTestKey(t, "s3cret-passphrase")
	encSrv := newFakeSSHServer(t, filepath.Join(t.TempDir(), "enc"), fakeSSHServerOptions{authorizedKey: encPub})
	encOpts := baseSSHOptions(encSrv, encKey)
	encOpts.Passphrase = "s3cret-passphrase"
	execEnc, err := NewSSHExecutor(encOpts)
	require.NoError(t, err)
	_, err = execEnc.RunCommand(context.Background(), "echo enc", 2*time.Second)
	require.NoError(t, err)
	require.NoError(t, execEnc.Close())

	wrongPassOpts := baseSSHOptions(encSrv, encKey)
	wrongPassOpts.Passphrase = "wrong-passphrase-123"
	_, err = NewSSHExecutor(wrongPassOpts)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "wrong-passphrase-123")
	assert.NotContains(t, err.Error(), string(encKey))

	// 7) password 认证；错误密码报错且不泄露密码。
	passSrv := newFakeSSHServer(t, filepath.Join(t.TempDir(), "pass"), fakeSSHServerOptions{password: "p@ssw0rd!"})
	passOpts := baseSSHOptions(passSrv, nil)
	passOpts.AuthType = SSHAuthPassword
	passOpts.PrivateKeyPEM = nil
	passOpts.Password = "p@ssw0rd!"
	execPass, err := NewSSHExecutor(passOpts)
	require.NoError(t, err)
	_, err = execPass.RunCommand(context.Background(), "echo pass", 2*time.Second)
	require.NoError(t, err)
	require.NoError(t, execPass.Close())

	wrongPassOpts2 := baseSSHOptions(passSrv, nil)
	wrongPassOpts2.AuthType = SSHAuthPassword
	wrongPassOpts2.PrivateKeyPEM = nil
	wrongPassOpts2.Password = "wrong-secret-pw"
	execWrongPass, err := NewSSHExecutor(wrongPassOpts2)
	require.NoError(t, err)
	_, err = execWrongPass.RunCommand(context.Background(), "echo nope", 2*time.Second)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "wrong-secret-pw")
	require.NoError(t, execWrongPass.Close())
}

func TestSSHServiceToolsAndPathConfinement(t *testing.T) {
	key, pub := newSSHTestKey(t, "")
	localRoot := filepath.Join(t.TempDir(), "work")
	outsideDir := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("top-secret"), 0o600))
	srv := newFakeSSHServer(t, localRoot, fakeSSHServerOptions{authorizedKey: pub})

	cfg := config.ComputerConfig{
		Enabled:        true,
		WorkDir:        filepath.Join(t.TempDir(), "state"),
		TimeoutSeconds: 10,
		SaveState:      true,
	}
	svc, err := NewSSHService(cfg, baseSSHOptions(srv, key))
	require.NoError(t, err)
	require.NoError(t, svc.Start(context.Background()))
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })
	require.Equal(t, "ssh", svc.Executor().Kind())

	registry := newFakeRegistry()
	require.NoError(t, svc.RegisterTools(registry))
	writeTool, _ := registry.Get("write_file")
	readTool, _ := registry.Get("read_file")
	listTool, _ := registry.Get("list_dir")
	searchTool, _ := registry.Get("search_files")
	runTool, _ := registry.Get("run_command")

	// write_file / read_file（分页、追加）
	raw, err := writeTool.Execute(context.Background(), map[string]any{
		"path":    "notes/hello.txt",
		"content": "hello ssh\nline2\n",
	})
	require.NoError(t, err)
	writePayload, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "notes/hello.txt", writePayload["path"])
	assert.Equal(t, len("hello ssh\nline2\n"), writePayload["size"])

	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "notes/hello.txt"})
	require.NoError(t, err)
	readPayload, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "hello ssh\nline2\n", readPayload["content"])
	assert.Equal(t, 3, readPayload["total_lines"])

	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "notes/hello.txt", "offset": 2, "limit": 1})
	require.NoError(t, err)
	pagePayload, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "line2", pagePayload["content"])
	assert.Equal(t, true, pagePayload["truncated"])

	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path": "notes/hello.txt", "content": "!", "append": true,
	})
	require.NoError(t, err)
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": "notes/hello.txt"})
	require.NoError(t, err)
	assert.Equal(t, "hello ssh\nline2\n!", raw.(map[string]any)["content"])

	// list_dir
	raw, err = listTool.Execute(context.Background(), map[string]any{"path": "notes"})
	require.NoError(t, err)
	listPayload, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 1, listPayload["total_count"])
	items, ok := listPayload["items"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, items, 1)
	assert.Equal(t, "hello.txt", items[0]["name"])
	assert.Equal(t, false, items[0]["is_dir"])
	assert.Equal(t, int64(len("hello ssh\nline2\n!")), items[0]["size"])

	// search_files：内容与文件名两种模式
	raw, err = searchTool.Execute(context.Background(), map[string]any{"pattern": "line2", "target": "content"})
	require.NoError(t, err)
	searchPayload, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 1, searchPayload["total_count"])
	matches, ok := searchPayload["matches"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, matches, 1)
	assert.Equal(t, "notes/hello.txt", matches[0]["path"])
	assert.Equal(t, 2, matches[0]["line"])

	raw, err = searchTool.Execute(context.Background(), map[string]any{"pattern": "*.txt", "target": "files", "path": "notes"})
	require.NoError(t, err)
	filesPayload, ok := raw.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 1, filesPayload["total_count"])
	assert.Equal(t, []string{"notes/hello.txt"}, filesPayload["files"])

	// Stat（直接调用执行器，lstat 语义）
	stat, err := svc.Executor().Stat(context.Background(), "notes/hello.txt")
	require.NoError(t, err)
	assert.False(t, stat.IsDir)
	assert.False(t, stat.IsLink)
	assert.Equal(t, int64(len("hello ssh\nline2\n!")), stat.Size)

	// run_command 经 Service 路由到 SSHExecutor，并更新本地状态文件。
	raw, err = runTool.Execute(context.Background(), map[string]any{"command": "echo via-service"})
	require.NoError(t, err)
	cmdResult, ok := raw.(*Result)
	require.True(t, ok)
	assert.Equal(t, "via-service\n", cmdResult.Stdout)
	recorded := srv.recordedCommands()
	require.NotEmpty(t, recorded)
	assert.Contains(t, recorded[len(recorded)-1], "echo via-service")
	assert.Contains(t, recorded[len(recorded)-1], srv.remoteRoot, "命令应在 WorkingDir 包装下执行")

	// 路径越界：相对 `..`、绝对路径（WorkingDir 外）全部拒绝。
	for _, badPath := range []string{
		"../escape.txt",
		"notes/../../escape.txt",
		"/etc/passwd",
		fakeRemotePath(outsideDir) + "/secret.txt",
	} {
		_, err = writeTool.Execute(context.Background(), map[string]any{"path": badPath, "content": "x"})
		require.Error(t, err, badPath)
		assert.ErrorIs(t, err, ErrPathEscape, badPath)
	}
	for _, badPath := range []string{"../escape.txt", "/etc/passwd", fakeRemotePath(outsideDir) + "/secret.txt"} {
		_, err = readTool.Execute(context.Background(), map[string]any{"path": badPath})
		require.Error(t, err, badPath)
		assert.ErrorIs(t, err, ErrPathEscape, badPath)
	}
	_, err = listTool.Execute(context.Background(), map[string]any{"path": ".."})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPathEscape)
	_, err = searchTool.Execute(context.Background(), map[string]any{"pattern": "x", "path": ".."})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPathEscape)
	_, err = svc.Executor().Stat(context.Background(), "../outside")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPathEscape)

	// WorkingDir 内的绝对路径允许访问（与本地 resolveInWorkspace 语义一致）。
	absInside := srv.remoteRoot + "/notes/abs.txt"
	_, err = writeTool.Execute(context.Background(), map[string]any{"path": absInside, "content": "abs-ok"})
	require.NoError(t, err)
	raw, err = readTool.Execute(context.Background(), map[string]any{"path": absInside})
	require.NoError(t, err)
	assert.Equal(t, "abs-ok", raw.(map[string]any)["content"])

	// 符号链接逃逸：链接指向 WorkingDir 之外时必须拒绝；指向内部时允许读穿/写穿。
	// Windows 无权限创建符号链接时跳过该子场景（词法越界与真实 OpenSSH 行为仍在 Linux CI 覆盖）。
	linkEscapeDir := filepath.Join(localRoot, "escape-dir")
	if err := os.Symlink(outsideDir, linkEscapeDir); err != nil {
		t.Logf("当前环境无法创建符号链接，跳过符号链接逃逸用例: %v", err)
	} else {
		_, err = readTool.Execute(context.Background(), map[string]any{"path": "escape-dir/secret.txt"})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPathEscape)
		_, err = writeTool.Execute(context.Background(), map[string]any{"path": "escape-dir/new.txt", "content": "x"})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPathEscape)
		_, err = listTool.Execute(context.Background(), map[string]any{"path": "escape-dir"})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPathEscape)
		_, err = searchTool.Execute(context.Background(), map[string]any{"pattern": "*.txt", "target": "files", "path": "escape-dir"})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPathEscape)

		// 清理逃逸链接，避免影响后面的目录列表计数。
		require.NoError(t, os.Remove(linkEscapeDir))
	}

	linkEscapeFile := filepath.Join(localRoot, "escape-file.txt")
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), linkEscapeFile); err == nil {
		_, err = readTool.Execute(context.Background(), map[string]any{"path": "escape-file.txt"})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPathEscape)
		_, err = writeTool.Execute(context.Background(), map[string]any{"path": "escape-file.txt", "content": "x"})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPathEscape)
		require.NoError(t, os.Remove(linkEscapeFile))
	}

	linkInside := filepath.Join(localRoot, "inside-link.txt")
	if err := os.Symlink(filepath.Join("notes", "hello.txt"), linkInside); err == nil {
		raw, err = readTool.Execute(context.Background(), map[string]any{"path": "inside-link.txt"})
		require.NoError(t, err)
		assert.Equal(t, "hello ssh\nline2\n!", raw.(map[string]any)["content"])
		_, err = writeTool.Execute(context.Background(), map[string]any{"path": "inside-link.txt", "content": "via-link"})
		require.NoError(t, err)
		raw, err = readTool.Execute(context.Background(), map[string]any{"path": "notes/hello.txt"})
		require.NoError(t, err)
		assert.Equal(t, "via-link", raw.(map[string]any)["content"])
		info, lstatErr := os.Lstat(linkInside)
		require.NoError(t, lstatErr)
		assert.NotZero(t, info.Mode()&os.ModeSymlink, "写穿符号链接后链接本身应保留")
	}

	// 执行器的 Stat 对符号链接逃逸同样拒绝。
	statEscape := filepath.Join(localRoot, "escape-stat.txt")
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), statEscape); err == nil {
		_, err = svc.Executor().Stat(context.Background(), "escape-stat.txt")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPathEscape)
		require.NoError(t, os.Remove(statEscape))
	}

	// Stop 释放 SSH 连接。
	require.NoError(t, svc.Stop(context.Background()))
	require.Eventually(t, func() bool { return srv.connectionCount() == 0 }, 3*time.Second, 20*time.Millisecond)
	_, err = svc.RunCommand(context.Background(), "echo after-stop")
	require.Error(t, err)
}

func TestSSHCommandPolicyAndLimits(t *testing.T) {
	key, pub := newSSHTestKey(t, "")
	localRoot := filepath.Join(t.TempDir(), "work")
	srv := newFakeSSHServer(t, localRoot, fakeSSHServerOptions{authorizedKey: pub})

	newExec := func(t *testing.T, mutate func(*SSHOptions)) *SSHExecutor {
		t.Helper()
		opts := baseSSHOptions(srv, key)
		if mutate != nil {
			mutate(&opts)
		}
		exec, err := NewSSHExecutor(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = exec.Close() })
		return exec
	}
	denied := func(t *testing.T, exec *SSHExecutor, command string) {
		t.Helper()
		result, err := exec.RunCommand(context.Background(), command, 2*time.Second)
		require.Error(t, err, command)
		assert.Nil(t, result, command)
		assert.ErrorIs(t, err, ErrCommandDenied, command)
	}

	// 默认禁止列表与网络策略（AllowNetwork 默认 false）。
	base := newExec(t, nil)
	denied(t, base, "rm -rf /")
	denied(t, base, "shutdown -h now")
	denied(t, base, "kill -9 1")
	denied(t, base, "curl http://example.com")
	denied(t, base, "wget http://example.com/x")
	denied(t, base, "ssh other-host")
	// 允许的命令正常执行。
	res, err := base.RunCommand(context.Background(), "echo allowed", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "allowed\n", res.Stdout)

	// 自定义 DeniedPatterns。
	patternExec := newExec(t, func(o *SSHOptions) {
		o.DeniedPatterns = []string{`(?i)sudo\s+`, `\bncat\b`}
	})
	denied(t, patternExec, "sudo ls")
	denied(t, patternExec, "echo hi && ncat localhost 80")
	_, err = patternExec.RunCommand(context.Background(), "echo normal", 2*time.Second)
	require.NoError(t, err)

	// 追加 DeniedCommands。
	extraDeny := newExec(t, func(o *SSHOptions) { o.DeniedCommands = []string{"cat"} })
	denied(t, extraDeny, "cat file.txt")
	_, err = extraDeny.RunCommand(context.Background(), "echo ok", 2*time.Second)
	require.NoError(t, err)

	// AllowedCommands：可执行名白名单 + 拒绝 shell 串联/未允许命令/嵌套 shell。
	allowExec := newExec(t, func(o *SSHOptions) {
		o.AllowedCommands = []string{"echo", "pwd"}
	})
	_, err = allowExec.RunCommand(context.Background(), "echo hi", 2*time.Second)
	require.NoError(t, err)
	_, err = allowExec.RunCommand(context.Background(), "pwd", 2*time.Second)
	require.NoError(t, err)
	denied(t, allowExec, "cat file.txt")
	denied(t, allowExec, "echo hi; pwd")
	denied(t, allowExec, "echo hi && pwd")
	denied(t, allowExec, "echo $(pwd)")
	denied(t, allowExec, "sh -c echo")

	// AllowedCommands：命令前缀白名单。
	prefixExec := newExec(t, func(o *SSHOptions) {
		o.AllowedCommands = []string{"echo hello"}
	})
	_, err = prefixExec.RunCommand(context.Background(), "echo hello world", 2*time.Second)
	require.NoError(t, err)
	denied(t, prefixExec, "echo other")
	denied(t, prefixExec, "echo hello world; pwd")

	// AllowNetwork=true 放开网络命令策略层检查（fake server 返回 127 而非策略拒绝）。
	netExec := newExec(t, func(o *SSHOptions) { o.AllowNetwork = true })
	res, err = netExec.RunCommand(context.Background(), "curl http://example.com", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, 127, res.ExitCode)

	// ReadOnly：禁止 write_file、写操作命令与输出重定向。
	roExec := newExec(t, func(o *SSHOptions) { o.ReadOnly = true })
	_, err = roExec.WriteFile(context.Background(), FileWriteRequest{Path: "x.txt", Content: "x"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCommandDenied)
	denied(t, roExec, "touch x.txt")
	denied(t, roExec, "mkdir dir")
	denied(t, roExec, "echo hi > x.txt")
	denied(t, roExec, "sed -i s/a/b/ file.txt")
	res, err = roExec.RunCommand(context.Background(), "echo read-only-ok", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "read-only-ok\n", res.Stdout)

	// MaxOutputBytes 截断并标记 Truncated。
	smallExec := newExec(t, func(o *SSHOptions) { o.MaxOutputBytes = 16 })
	res, err = smallExec.RunCommand(context.Background(), "repeat 200 x", 2*time.Second)
	require.NoError(t, err)
	assert.True(t, res.Truncated)
	assert.LessOrEqual(t, len(res.Stdout), 16)

	// MaxFileBytes：写入与读取都受限。
	fileLimitExec := newExec(t, func(o *SSHOptions) { o.MaxFileBytes = 8 })
	_, err = fileLimitExec.WriteFile(context.Background(), FileWriteRequest{Path: "big.txt", Content: "123456789"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "上限")
	require.NoError(t, os.WriteFile(filepath.Join(localRoot, "existing-big.txt"), []byte(strings.Repeat("a", 20)), 0o600))
	_, err = fileLimitExec.ReadFile(context.Background(), FileReadRequest{Path: "existing-big.txt"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "上限")

	// 非法配置在构造阶段拒绝。
	badRegex := baseSSHOptions(srv, key)
	badRegex.DeniedPatterns = []string{"("}
	_, err = NewSSHExecutor(badRegex)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "正则")

	relativeDir := baseSSHOptions(srv, key)
	relativeDir.WorkingDir = "relative/dir"
	_, err = NewSSHExecutor(relativeDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "WorkingDir")

	rootDir := baseSSHOptions(srv, key)
	rootDir.WorkingDir = "/"
	_, err = NewSSHExecutor(rootDir)
	require.Error(t, err)

	badPort := baseSSHOptions(srv, key)
	badPort.Port = 70000
	_, err = NewSSHExecutor(badPort)
	require.Error(t, err)
}

func TestSSHExecutorsIsolatedBetweenTargets(t *testing.T) {
	keyA, pubA := newSSHTestKey(t, "")
	keyB, pubB := newSSHTestKey(t, "")

	base := t.TempDir()
	rootA := filepath.Join(base, "target-a")
	rootB := filepath.Join(base, "target-b")
	srvA := newFakeSSHServer(t, rootA, fakeSSHServerOptions{authorizedKey: pubA})
	srvB := newFakeSSHServer(t, rootB, fakeSSHServerOptions{authorizedKey: pubB})

	execA, err := NewSSHExecutor(baseSSHOptions(srvA, keyA))
	require.NoError(t, err)
	t.Cleanup(func() { _ = execA.Close() })
	execB, err := NewSSHExecutor(baseSSHOptions(srvB, keyB))
	require.NoError(t, err)
	t.Cleanup(func() { _ = execB.Close() })

	// 相同相对路径写入不同内容，互不影响。
	_, err = execA.WriteFile(context.Background(), FileWriteRequest{Path: "shared.txt", Content: "from-A"})
	require.NoError(t, err)
	_, err = execB.WriteFile(context.Background(), FileWriteRequest{Path: "shared.txt", Content: "from-B"})
	require.NoError(t, err)

	readA, err := execA.ReadFile(context.Background(), FileReadRequest{Path: "shared.txt"})
	require.NoError(t, err)
	assert.Equal(t, "from-A", readA["content"])
	readB, err := execB.ReadFile(context.Background(), FileReadRequest{Path: "shared.txt"})
	require.NoError(t, err)
	assert.Equal(t, "from-B", readB["content"])

	// pwd 各自指向自己的工作目录。
	resA, err := execA.RunCommand(context.Background(), "pwd", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, srvA.remoteRoot, strings.TrimSpace(resA.Stdout))
	resB, err := execB.RunCommand(context.Background(), "pwd", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, srvB.remoteRoot, strings.TrimSpace(resB.Stdout))

	// A 不能通过 ../ 或绝对路径访问 B 的工作目录。
	_, err = execA.ReadFile(context.Background(), FileReadRequest{Path: "../target-b/shared.txt"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPathEscape)
	_, err = execA.ReadFile(context.Background(), FileReadRequest{Path: srvB.remoteRoot + "/shared.txt"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPathEscape)
	_, err = execA.ListDir(context.Background(), DirListRequest{Path: "..", Limit: 10})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPathEscape)
	_, err = execA.WriteFile(context.Background(), FileWriteRequest{Path: "../target-b/shared.txt", Content: "hacked"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPathEscape)
	readB, err = execB.ReadFile(context.Background(), FileReadRequest{Path: "shared.txt"})
	require.NoError(t, err)
	assert.Equal(t, "from-B", readB["content"], "B 的文件不应被 A 改动")

	// 本地文件系统层面确认 B 的内容确实未被污染。
	dataB, err := os.ReadFile(filepath.Join(rootB, "shared.txt"))
	require.NoError(t, err)
	assert.Equal(t, "from-B", string(dataB))
}

func TestSSHExecutorKeepaliveAndLocalExecutorCompatibility(t *testing.T) {
	key, pub := newSSHTestKey(t, "")
	root := filepath.Join(t.TempDir(), "work")
	srv := newFakeSSHServer(t, root, fakeSSHServerOptions{authorizedKey: pub})
	opts := baseSSHOptions(srv, key)
	opts.KeepaliveInterval = 30 * time.Millisecond
	exec, err := NewSSHExecutor(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exec.Close() })

	_, err = exec.RunCommand(context.Background(), "echo first", 2*time.Second)
	require.NoError(t, err)
	time.Sleep(150 * time.Millisecond)
	res, err := exec.RunCommand(context.Background(), "echo second", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "second\n", res.Stdout)
	assert.Equal(t, 1, srv.accepts(), "keepalive 不应导致重连")

	// 本地模式默认执行器语义保持不变。
	localSvc := newTestService(t, nil)
	localExec := localSvc.Executor()
	require.Equal(t, "local", localExec.Kind())
	require.NoError(t, localExec.Ping(context.Background()))
	writePayload, err := localExec.WriteFile(context.Background(), FileWriteRequest{Path: "direct.txt", Content: "a\nb\n"})
	require.NoError(t, err)
	assert.Equal(t, len("a\nb\n"), writePayload["size"])
	readPayload, err := localExec.ReadFile(context.Background(), FileReadRequest{Path: "direct.txt"})
	require.NoError(t, err)
	assert.Equal(t, "a\nb\n", readPayload["content"])
	listPayload, err := localExec.ListDir(context.Background(), DirListRequest{Path: "", Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, listPayload["total_count"])
	stat, err := localExec.Stat(context.Background(), "direct.txt")
	require.NoError(t, err)
	assert.False(t, stat.IsDir)
	assert.Equal(t, int64(4), stat.Size)
	// SetExecutor(nil) 恢复本地默认执行器。
	localSvc.SetExecutor(nil)
	res, err = localSvc.RunCommand(context.Background(), echoCommand())
	require.NoError(t, err)
	assert.Equal(t, "hi", strings.TrimSpace(res.Stdout))
}

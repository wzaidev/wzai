package agent

// 本文件承接 MaiBot v1.5.0 src/agent/acp.py 的 start / _read_errors 增量：
//   - startACPProcess：按合并环境查找可执行文件并启动 stdio 子进程；
//   - collectStderrStream：按块读取 stderr、丢弃超限整行、脱敏并保留尾部；
//   - PATH 覆盖查找（acp_env 可覆盖 PATH，支持 Windows PATHEXT）。

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/maibot/maibot/internal/paths"
	"github.com/maibot/maibot/internal/safenv"
)

const (
	stderrReadChunkBytes   = 65536
	maxStderrRawLineBytes  = 256 * 1024
	defaultWindowsPathExt  = ".COM;.EXE;.BAT;.CMD"
	defaultACPWorkspaceDir = "workspace"
)

// findEnvValue 在配置覆盖 map 中按变量名查找值（Windows 下不区分大小写）。
func findEnvValue(env map[string]string, key string) (string, bool) {
	if v, ok := env[key]; ok {
		return v, true
	}
	if runtime.GOOS == "windows" {
		for k, v := range env {
			if strings.EqualFold(k, key) {
				return v, true
			}
		}
	}
	return "", false
}

// lookPathInPaths 在显式 PATH 中查找可执行文件（对齐 shutil.which(..., path=...)）。
func lookPathInPaths(command, pathEnv, pathExt string) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", exec.ErrNotFound
	}
	if strings.ContainsAny(command, `/\`) || filepath.IsAbs(command) {
		if isExecutableFile(command) {
			return command, nil
		}
		return "", exec.ErrNotFound
	}
	exts := []string{""}
	if runtime.GOOS == "windows" && filepath.Ext(command) == "" {
		if strings.TrimSpace(pathExt) == "" {
			pathExt = defaultWindowsPathExt
		}
		for _, ext := range strings.Split(pathExt, ";") {
			ext = strings.TrimSpace(ext)
			if ext == "" {
				continue
			}
			if !strings.HasPrefix(ext, ".") {
				ext = "." + ext
			}
			exts = append(exts, ext)
		}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		for _, ext := range exts {
			candidate := filepath.Join(dir, command+ext)
			if isExecutableFile(candidate) {
				return candidate, nil
			}
		}
	}
	return "", exec.ErrNotFound
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return false
	}
	return true
}

// startACPProcess 启动 ACP stdio 子进程。
//
// 子进程环境：先按 safenv 规则清洗宿主环境，再叠加**用户在配置里显式写的**
// env 键值对（配置里显式写的凭据变量永远保留，EnvPassthrough 只透传普通宿主变量）。
func startACPProcess(command string, args []string, workDir string, env map[string]string) (*StdioTransport, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, errors.New("未配置 ACP 启动程序（agent.acp_command）")
	}
	if strings.TrimSpace(workDir) == "" {
		workDir = filepath.Join(paths.Data("agent"), defaultACPWorkspaceDir)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 ACP 工作目录失败: %w", err)
	}
	baseEnv := safenv.Scrub(safenv.EnvironMap(), passthroughEnvNames())
	mergedEnv := mergeEnv(baseEnv, env)

	executable, err := resolveExecutable(command, env, mergedEnv)
	if err != nil {
		return nil, fmt.Errorf("找不到 ACP 启动程序 %s: %w", command, err)
	}

	cmd := exec.Command(executable, args...)
	cmd.Dir = workDir
	cmd.Env = mergedEnv

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 ACP stdin 管道失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("创建 ACP stdout 管道失败: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("创建 ACP stderr 管道失败: %w", err)
	}
	// 平台启动：Windows 先挂 Job Object（CREATE_SUSPENDED → AssignProcessToJobObject →
	// ResumeThread），POSIX 使用 Setsid 建立独立进程组。
	tree, err := startProcessTree(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("启动 ACP 进程 %s 失败: %w", command, err)
	}

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	t := &StdioTransport{
		cmd:        cmd,
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderr,
		exited:     make(chan struct{}),
		stderrDone: make(chan struct{}),
		tree:       tree,
		pid:        pid,
	}
	go func() {
		defer close(t.stderrDone)
		t.collectStderr()
	}()
	go func() {
		t.waitOnce.Do(func() { t.waitErr = cmd.Wait() })
		close(t.exited)
	}()
	return t, nil
}

func resolveExecutable(command string, env map[string]string, mergedEnv []string) (string, error) {
	if pathOverride, ok := findEnvValue(env, "PATH"); ok && strings.TrimSpace(pathOverride) != "" {
		pathExt := ""
		if v, ok := findEnvValue(env, "PATHEXT"); ok {
			pathExt = v
		} else {
			pathExt = os.Getenv("PATHEXT")
		}
		return lookPathInPaths(command, pathOverride, pathExt)
	}
	return exec.LookPath(command)
}

// collectStderrStream 按块读取 stderr 并自行分行，避免单条超限日志（如 >256KiB）
// 在 readline 层触发错误；超限整行直接丢弃（含尾部潜在凭据）并继续排空后续日志。
func collectStderrStream(r io.Reader, onLine func([]byte), onOversized func()) {
	if r == nil {
		return
	}
	buf := make([]byte, stderrReadChunkBytes)
	pending := make([]byte, 0)
	dropping := false
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			pos := 0
			for pos < len(chunk) {
				nl := bytes.IndexByte(chunk[pos:], '\n')
				if dropping {
					if nl == -1 {
						pos = len(chunk)
					} else {
						if onOversized != nil {
							onOversized()
						}
						dropping = false
						pos = pos + nl + 1
					}
					continue
				}
				if nl == -1 {
					remaining := len(chunk) - pos
					if len(pending)+remaining > maxStderrRawLineBytes {
						pending = pending[:0]
						dropping = true
					} else {
						pending = append(pending, chunk[pos:]...)
					}
					pos = len(chunk)
					continue
				}
				segLen := nl
				if len(pending)+segLen > maxStderrRawLineBytes {
					pending = pending[:0]
					if onOversized != nil {
						onOversized()
					}
				} else if len(pending) > 0 {
					pending = append(pending, chunk[pos:pos+nl]...)
					if onLine != nil {
						onLine(append([]byte(nil), pending...))
					}
					pending = pending[:0]
				} else {
					if onLine != nil {
						onLine(chunk[pos : pos+nl])
					}
				}
				pos = pos + nl + 1
			}
		}
		if err != nil {
			if dropping {
				if onOversized != nil {
					onOversized()
				}
			} else if len(pending) > 0 {
				if onLine != nil {
					onLine(append([]byte(nil), pending...))
				}
			}
			return
		}
	}
}

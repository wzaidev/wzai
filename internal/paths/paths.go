// Package paths 负责 wzai 实例目录与资源目录的解析。
//
// 对应 Python 版 src/common/paths.py：
//   - 源码运行默认使用仓库根目录作为实例目录；
//   - 可通过 WZAI_INSTANCE_DIR 指定独立实例目录；
//   - 打包安装时资源目录为可执行文件旁的 _resources。
package paths

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// InstanceDirectoryEnv 是指定实例目录的环境变量名。
const InstanceDirectoryEnv = "WZAI_INSTANCE_DIR"

// ResourceDirectoryEnv 是指定只读资源目录（prompts/locales 等）的环境变量名。
//
// 嵌入式部署（例如 wzai 插件）时，二进制旁边通常没有源码树，
// 通过该变量指向随包分发的 _resources 目录。
const ResourceDirectoryEnv = "WZAI_RESOURCE_DIR"

// 旧的环境变量名（**弃用别名**，仍然可读，但新名优先）。
//
// 为了不让已部署的实例在升级后立刻失效，旧名仍然被识别。
// 这是 wzai 模块里**仅有的**旧品牌名残留之一（另一处是 internal/db 的旧库文件名）——
// 等所有部署都升级完就可以删掉。
const (
	legacyInstanceDirectoryEnv = "MAIBOT_INSTANCE_DIR"
	legacyResourceDirectoryEnv = "MAIBOT_RESOURCE_DIR"
)

// resolveDirEnv 解析目录类环境变量：**新名优先，旧名兜底**。
//
// 返回值第二项表示是否命中了**旧名**（调用方据此打 deprecation 告警）。
func resolveDirEnv(newName, legacyName string) (string, bool) {
	if v := strings.TrimSpace(os.Getenv(newName)); v != "" {
		return v, false
	}
	if v := strings.TrimSpace(os.Getenv(legacyName)); v != "" {
		return v, true
	}
	return "", false
}

var (
	rootOnce     sync.Once
	sourceRoot   string
	resourceRoot string
	instanceRoot string
	initErr      error
)

// initRoots 延迟解析各类根目录，避免包初始化顺序问题。
func initRoots() {
	rootOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			initErr = fmt.Errorf("解析可执行文件路径失败: %w", err)
			return
		}
		exeDir := filepath.Dir(exe)

		// 源码运行时以工作目录/仓库根为源码根；安装运行时以可执行文件目录为根。
		wd, wdErr := os.Getwd()
		if wdErr != nil {
			initErr = fmt.Errorf("获取工作目录失败: %w", wdErr)
			return
		}
		sourceRoot = findSourceRoot(wd, exeDir)
		resourceRoot = sourceRoot
		if info, statErr := os.Stat(filepath.Join(sourceRoot, "_resources")); statErr == nil && info.IsDir() {
			resourceRoot = filepath.Join(sourceRoot, "_resources")
		}
		// 显式资源目录优先（嵌入式部署用）。
		if dir, legacy := resolveDirEnv(ResourceDirectoryEnv, legacyResourceDirectoryEnv); dir != "" {
			if legacy {
				logLegacyEnv(ResourceDirectoryEnv, legacyResourceDirectoryEnv)
			}
			abs, absErr := filepath.Abs(dir)
			if absErr != nil {
				initErr = fmt.Errorf("解析资源目录失败: %w", absErr)
				return
			}
			resourceRoot = abs
		}

		if dir, legacy := resolveDirEnv(InstanceDirectoryEnv, legacyInstanceDirectoryEnv); dir != "" {
			if legacy {
				logLegacyEnv(InstanceDirectoryEnv, legacyInstanceDirectoryEnv)
			}
			abs, absErr := filepath.Abs(dir)
			if absErr != nil {
				initErr = fmt.Errorf("解析实例目录失败: %w", absErr)
				return
			}
			instanceRoot = abs
		} else if testingBinary() {
			// 测试二进制：实例目录落到**进程专属的临时目录**。
			//
			// 否则测试会把数据库、日志、用户文件写进源码树
			// （仓库里那些 data/ logs/ users.json 就是这么来的），
			// 而 `go test ./...` 是**并行**跑各个包的 ——
			// 多个包的测试会争抢**同一个 SQLite 文件**，
			// 既污染仓库又制造偶发失败。
			//
			// 注意：只有「环境变量没设」时才走这条路 ——
			// 显式指定实例目录依然优先（测试想用固定目录也仍然可以）。
			dir, mkErr := os.MkdirTemp("", "wzai-instance-")
			if mkErr != nil {
				initErr = fmt.Errorf("创建测试实例目录失败: %w", mkErr)
				return
			}
			instanceRoot = dir
		} else {
			instanceRoot = sourceRoot
		}
	})
}

// legacyEnvWarned 保证每个旧环境变量名**只告警一次**（别刷屏）。
var legacyEnvWarned sync.Map

// logLegacyEnv 在命中旧环境变量名时打一条 deprecation 告警（每个名字只打一次）。
func logLegacyEnv(newName, legacyName string) {
	if _, loaded := legacyEnvWarned.LoadOrStore(legacyName, struct{}{}); loaded {
		return
	}
	fmt.Fprintf(os.Stderr,
		"[弃用] 环境变量 %s 已更名，请改用 %s（旧名仍可用，但会告警）\n",
		legacyName, newName)
}

// testingBinary 判断当前进程是否是 go test 的测试二进制。
//
// 两个判据（互补）：
//   - 测试二进制会注册 `test.*` 系列 flag；
//   - 可执行文件名以 `.test` / `.test.exe` 结尾
//     （Go 在 Windows 上生成的是 `<pkg>.test.exe`）。
//
// 用两个判据是因为 `testing.Init()` 注册 flag 的时机**晚于**包的 init() ——
// 如果某个包在 init 阶段就调用了 InstanceRoot()，那时 flag 还没注册，
// 只能靠文件名判据。
func testingBinary() bool {
	if flag.Lookup("test.v") != nil {
		return true
	}
	name := filepath.Base(os.Args[0])
	return strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe")
}

// findSourceRoot 从工作目录向上寻找包含 pyproject.toml 或 go.mod 的仓库根。
func findSourceRoot(wd, exeDir string) string {
	dir := wd
	for {
		if exists(filepath.Join(dir, "go.mod")) || exists(filepath.Join(dir, "pyproject.toml")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return exeDir
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// SourceRoot 返回源码/安装根目录。
func SourceRoot() string {
	initRoots()
	return sourceRoot
}

// ResourceRoot 返回只读资源根目录。
func ResourceRoot() string {
	initRoots()
	return resourceRoot
}

// InstanceRoot 返回实例目录；该目录保存配置、日志与数据库。
func InstanceRoot() string {
	initRoots()
	return instanceRoot
}

// Error 返回初始化期间产生的错误。
func Error() error {
	initRoots()
	return initErr
}

// Resource 拼接资源目录下的路径。
func Resource(parts ...string) string {
	return filepath.Join(append([]string{ResourceRoot()}, parts...)...)
}

// Instance 拼接实例目录下的路径。
func Instance(parts ...string) string {
	return filepath.Join(append([]string{InstanceRoot()}, parts...)...)
}

// Data 拼接 data 目录下的路径，并确保目录存在。
func Data(parts ...string) string {
	p := filepath.Join(append([]string{InstanceRoot(), "data"}, parts...)...)
	if len(parts) > 0 {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
	} else {
		_ = os.MkdirAll(p, 0o755)
	}
	return p
}

// Config 拼接 config 目录下的路径。
func Config(parts ...string) string {
	return filepath.Join(append([]string{InstanceRoot(), "config"}, parts...)...)
}

// Logs 返回日志目录并确保存在。
func Logs() string {
	p := filepath.Join(InstanceRoot(), "logs")
	_ = os.MkdirAll(p, 0o755)
	return p
}

// EnsureDir 创建目录并在失败时返回错误。
func EnsureDir(p string) error {
	return os.MkdirAll(p, 0o755)
}

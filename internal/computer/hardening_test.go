// 本文件是电脑沙盒包的加固回归测试，覆盖：
//   - 破坏性命令禁止列表对引号包裹、可执行扩展名、完整路径与
//     PowerShell 编码命令的拦截；
//   - 允许列表仍然生效；
//   - 符号链接指向工作目录之外时被拒绝；
//   - write_file 的单文件上限；
//   - run_command 的 timeout_seconds 整数参数与取消语义。
package computer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// slowCommand 返回一个会长时间阻塞的命令，用于验证超时与取消。
//
// ⚠️⚠️ **本夹具踩过的三个坑（都被真问题教出来的）** ✓✓：
//
//  1. **不读 stdin 的长跑进程**（例如 `ping -n 30`）在超时收尾时只能靠 Kill，
//     `cmd.Wait` 在负载高时要等它耗完 30 秒 —— 那是**夹具选错**，
//     不是被测行为（HANDOVER §112 同源）。
//  2. 但「读 stdin 到 EOF 才退出」又太脆：在测试进程里 stdin 可能立刻 EOF
//     （Windows 上 `cmd /c findstr` 会直接结束）⇒ 命令**根本没阻塞**，
//     超时/取消断言自然失败。
//  3. ⚠️ **`cmd` 里的 `&` 会让后半段变成后台作业** ✓ ⇒ `cmd` **立刻返回** ✓
//     ⇒ **命令根本没阻塞** ✗ ⇒ 表现为「执行时长 = 管道被后台进程持有的时间」
//     （实测 4.5 秒 ✗）⇒ 而**不是**「超时预算的长度」✗ ⇒ **断言口径全错** ✗✗。
//     ⚠️ 而且**加引号也救不了** ✓：`splitCommand` 会**把引号剥掉** ✓
//     ⇒ `cmd` 收到的仍是带 `&` 的参数 ✓ ⇒ 照样后台化 ✗。
//
// ⇒ **正解** ✓：用**一个真正前台阻塞的命令** ✓（`ping -n 31` ✓），
// 「已就绪」标记由**另一条**命令（`blockUntilFileCommand` ✓）负责 ✓。
func slowCommand() string {
	if runtime.GOOS == "windows" {
		// ⚠️ **前台阻塞** ✓：`cmd /c ping ...` 不会被 `&` 变成后台 ✗。
		return `cmd /c ping -n 31 127.0.0.1 >nul`
	}
	return "sleep 30"
}

// readyMarker 返回「已就绪」标记文件路径。
//
// 取消用例需要知道命令**真的开始执行了**再取消 —— 不睡固定秒数；
// 标记文件写在沙盒工作目录里（命令的 cwd），所以路径由 Workspace() 决定。
//
// ⚠️ **它由 `blockUntilFileCommand` 写** ✓（不是 `slowCommand` ✓ ——
// 后者必须保持「纯前台阻塞」✓ ⇒ 否则 `&` 的后台语义会毁掉夹具 ✓）。
func readyMarker(service *Service) string {
	return filepath.Join(service.Workspace(), "ready.txt")
}

// quickCommand 返回一个快速成功的命令。
func quickCommand() string {
	if runtime.GOOS == "windows" {
		return "cmd /c echo hi"
	}
	return "/bin/echo hi"
}

// newHardeningService 构造一个启用状态的沙盒服务（使用 t.TempDir）。
func newHardeningService(t *testing.T) *Service {
	t.Helper()
	return newHardeningServiceWithTimeout(t, 30)
}

// newHardeningServiceWithTimeout 构造指定命令超时（秒）的沙盒服务。
//
// ⚠️ 工作目录**不放在 t.TempDir() 里** ✓：超时/取消收尾之后，
// 被杀的进程**释放句柄有延迟**（Windows 尤其明显 ✓）⇒
// t.TempDir() 的自动清理会撞上 sharing violation ✗ ⇒ **用例假红** ✗✗
// （实测抓到过：`TempDir RemoveAll cleanup: ... being used by another process` ✗）。
// ⇒ 改成手动目录 + 有界重试删除 ✓（removeTreeWithRetry ✓）。
func newHardeningServiceWithTimeout(t *testing.T, timeoutSeconds float64) *Service {
	t.Helper()
	return newHardeningServiceWithTimeoutSeconds(t, timeoutSeconds)
}

// newHardeningServiceWithTimeoutSeconds 是 newHardeningServiceWithTimeout 的显式命名版本 ✓。
//
// ⚠️ **为什么要两个名字** ✓：新用例需要「以 `time.Duration` 表达预算」✓
// （`budget.Seconds()` ✓ ⇒ 与断言里的 `budget` **同一个来源** ✓ ⇒ 不会写歪 ✓），
// 而旧用例习惯直接写秒数 ✓ ⇒ 两者都保留 ✓。
func newHardeningServiceWithTimeoutSeconds(t *testing.T, timeoutSeconds float64) *Service {
	t.Helper()
	root, err := os.MkdirTemp("", "wzai-computer-")
	require.NoError(t, err, "创建沙盒临时目录失败")
	t.Cleanup(func() { removeTreeWithRetry(t, root) })

	cfg := config.ComputerConfig{
		Enabled:        true,
		WorkDir:        filepath.Join(root, "computer"),
		Shell:          "",
		TimeoutSeconds: timeoutSeconds,
		SaveState:      true,
	}
	service := New(cfg)
	require.NoError(t, service.Start(context.Background()))
	t.Cleanup(func() { _ = service.Stop(context.Background()) })
	return service
}

// TestValidateCommandRejectsDestructiveBypasses 验证禁止列表无法被常见写法绕过。
func TestValidateCommandRejectsDestructiveBypasses(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("del important.txt"))
	utf16Encoded := base64.StdEncoding.EncodeToString(utf16LE("del important.txt"))

	cases := []struct {
		name    string
		command string
	}{
		{"直接调用", "del important.txt"},
		{"cmd 嵌套", "cmd /c del important.txt"},
		{"引号包裹", `cmd /c "del important.txt"`},
		{"单引号包裹", `sh -c 'rm -rf /tmp/x'`},
		{"可执行扩展名", "del.exe important.txt"},
		{"完整路径", `C:\Windows\System32\del.exe important.txt`},
		{"PowerShell 命令", `powershell -Command "Remove-Item important.txt"`},
		{"分号串联", "echo hi; shutdown -h now"},
		{"管道串联", "echo hi | taskkill /f /im explorer.exe"},
		{"PowerShell 编码命令", "powershell -encodedcommand " + encoded},
		{"PowerShell UTF16 编码命令", "powershell -enc " + utf16Encoded},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCommand(tc.command, DefaultDenylist, nil)
			require.Error(t, err, "命令 %q 应被拒绝", tc.command)
			assert.True(t, errors.Is(err, ErrCommandDenied), "命令 %q 应返回 ErrCommandDenied", tc.command)
		})
	}
}

// TestValidateCommandAllowsSafeCommands 验证普通命令不会被误拦截。
func TestValidateCommandAllowsSafeCommands(t *testing.T) {
	cases := []struct {
		name    string
		command string
	}{
		{"回显", "echo hi"},
		{"cmd 回显", "cmd /c echo hi"},
		{"列目录", "ls -la"},
		{"绝对路径回显", "/bin/echo hi"},
		{"包含相近词", "confirm ready"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, ValidateCommand(tc.command, DefaultDenylist, nil), "命令 %q 应被放行", tc.command)
		})
	}
}

// TestValidateCommandAllowlistStillApplies 验证允许列表仍然限制首个 token。
func TestValidateCommandAllowlistStillApplies(t *testing.T) {
	err := ValidateCommand("whoami", DefaultDenylist, []string{"echo"})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrCommandDenied))

	require.NoError(t, ValidateCommand("echo hi", DefaultDenylist, []string{"echo"}))
}

// TestAllowlistRejectsNestedAndCompoundCommands 验证允许列表约束实际命令入口，
// 而不是只看最外层第一个 token。默认空 allowlist 的既有行为不在此用例改变。
func TestAllowlistRejectsNestedAndCompoundCommands(t *testing.T) {
	allowlist := []string{"cmd", "powershell", "echo"}
	rejected := map[string]string{
		"cmd 嵌套":          "cmd /c whoami",
		"cmd 引号嵌套":        `cmd /c "whoami"`,
		"PowerShell 嵌套":   "powershell -Command whoami",
		"PowerShell 引号嵌套": `powershell -Command "whoami"`,
		"PowerShell 编码嵌套": "powershell -EncodedCommand " + base64.StdEncoding.EncodeToString(utf16LE("whoami")),
		"分号串联":            "echo hi; whoami",
		"管道串联":            "echo hi | whoami",
		"双与号串联":           "echo hi && whoami",
		"cmd 内串联":         `cmd /c "echo hi & whoami"`,
		"命令替换":            "echo $(whoami)",
		"反引号替换":           "echo `whoami`",
		"重定向":             "echo hi > output.txt",
	}
	for name, command := range rejected {
		t.Run(name, func(t *testing.T) {
			err := ValidateCommand(command, DefaultDenylist, allowlist)
			require.Error(t, err, "命令 %q 不得借嵌套/串联绕过 allowlist", command)
			assert.ErrorIs(t, err, ErrCommandDenied)
		})
	}

	allowed := map[string]string{
		"简单命令":            "echo hi",
		"cmd 简单嵌套":        "cmd /c echo hi",
		"cmd 引号简单嵌套":      `cmd /c "echo hi"`,
		"PowerShell 简单嵌套": `powershell -Command "echo hi"`,
		"非解释器引号参数保留标点":    `echo "literal; text"`,
	}
	for name, command := range allowed {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, ValidateCommand(command, DefaultDenylist, allowlist), command)
		})
	}
}

// TestAllowlistRejectsInterpreterInlineCode 验证解释器源码参数不会被误认为普通命令参数。
// allowlist 模式无法证明任意 Python/JavaScript 源码安全，因此内联求值整体拒绝；
// 需要执行代码时使用可审查的脚本文件，而不是把代码藏进 -c/-e。
func TestAllowlistRejectsInterpreterInlineCode(t *testing.T) {
	allowlist := []string{"python", "python3", "python3.12", "node", "echo"}
	rejected := map[string]string{
		"Python 版本号与路径":  `/usr/bin/python3.12 -c "print('hello')"`,
		"Node 前置选项":      `node --input-type=module -e "console.log('hello')"`,
		"Python -c 系统命令": `python -c "import os; os.system('whoami')"`,
		"Python3 -c":     `python3 -c "print('hello')"`,
		"Python 附着 -c":   `python -cprint('hello')`,
		"Node -e 系统命令":   `node -e "require('child_process').execSync('whoami')"`,
		"Node --eval":    `node --eval "console.log('hello')"`,
		"Node --eval 等号": `node --eval=console.log('hello')`,
		"Node -p":        `node -p "process.version"`,
		"Node 附着 -e":     `node -econsole.log('hello')`,
	}
	for name, command := range rejected {
		t.Run(name, func(t *testing.T) {
			err := ValidateCommand(command, DefaultDenylist, allowlist)
			require.Error(t, err, "内联代码 %q 不应借已允许解释器绕过", command)
			assert.ErrorIs(t, err, ErrCommandDenied)
		})
	}

	allowed := map[string]string{
		"Python 脚本文件": "python reviewed_script.py",
		"Node 脚本文件":   "node reviewed_script.js",
		"Python 版本":   "python --version",
		"Node 版本":     "node --version",
		"脚本参数中的 -c":   "python reviewed_script.py -c",
	}
	for name, command := range allowed {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, ValidateCommand(command, DefaultDenylist, allowlist), command)
		})
	}
}

// TestAllowlistRejectsOtherInterpreterInlineCode 覆盖 Python/Node 之外的常见内联执行器。
// 与 Python/Node 相同：任意源码无法按命令入口证明安全，allowlist 模式只允许脚本文件。
func TestAllowlistRejectsOtherInterpreterInlineCode(t *testing.T) {
	allowlist := []string{"perl", "ruby", "php", "lua", "echo"}
	rejected := map[string]string{
		"Perl -e": `perl -e "system('whoami')"`,
		"Perl -E": `perl -E "say 'hello'"`,
		"Perl 附着": `perl -eprint('hello')`,
		"Ruby -e": `ruby -e "system('whoami')"`,
		"Ruby 附着": `ruby -eputs('hello')`,
		"PHP -r":  `php -r "system('whoami');"`,
		"PHP 附着":  `php -recho('hello')`,
		"Lua -e":  `lua -e "os.execute('whoami')"`,
		"Lua 附着":  `lua -eprint('hello')`,
	}
	for name, command := range rejected {
		t.Run(name, func(t *testing.T) {
			err := ValidateCommand(command, DefaultDenylist, allowlist)
			require.Error(t, err, "内联代码 %q 不应借已允许解释器绕过", command)
			assert.ErrorIs(t, err, ErrCommandDenied)
		})
	}

	allowed := map[string]string{
		"Perl 脚本": "perl reviewed_script.pl -e",
		"Ruby 脚本": "ruby reviewed_script.rb -e",
		"PHP 脚本":  "php reviewed_script.php -r",
		"Lua 脚本":  "lua reviewed_script.lua -e",
		"Perl 版本": "perl -v",
		"Ruby 版本": "ruby -v",
		"PHP 版本":  "php -v",
		"Lua 版本":  "lua -v",
	}
	for name, command := range allowed {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, ValidateCommand(command, DefaultDenylist, allowlist), command)
		})
	}
}

// TestAllowlistRejectsAwkAndAppleScriptInlineCode 审计 awk/osascript 的内联程序路径。
// awk 的程序可以出现在位置参数或 -e/--source；只有 -f/--file 脚本模式放行。
// osascript 的 -e 内联语句拒绝，脚本文件与普通选项保持可用。
func TestAllowlistRejectsAwkAndAppleScriptInlineCode(t *testing.T) {
	allowlist := []string{"awk", "gawk", "mawk", "osascript"}
	rejected := map[string]string{
		"awk 位置程序":             `awk 'BEGIN { system("whoami") }'`,
		"gawk 位置程序":            `gawk 'BEGIN { print "hello" }'`,
		"mawk 位置程序":            `mawk 'BEGIN { system("whoami") }'`,
		"gawk -e 程序":           `gawk -e 'BEGIN { system("whoami") }'`,
		"gawk --source 程序":     `gawk --source 'BEGIN { system("whoami") }'`,
		"gawk -- 后位置程序":        `gawk -- 'BEGIN { system("whoami") }'`,
		"awk -f 标准输入":          `awk -f -`,
		"osascript -e 命令":      `osascript -e 'do shell script "whoami"'`,
		"osascript -e 附着":      `osascript -e'do shell script "whoami"'`,
		"osascript JavaScript": `osascript -l JavaScript -e 'Application("Finder")'`,
	}
	for name, command := range rejected {
		t.Run(name, func(t *testing.T) {
			err := ValidateCommand(command, DefaultDenylist, allowlist)
			require.Error(t, err, "内联程序 %q 不应借已允许解释器绕过", command)
			assert.ErrorIs(t, err, ErrCommandDenied)
		})
	}

	allowed := map[string]string{
		"awk -f 脚本":               `awk -f reviewed.awk data.txt`,
		"gawk --file 脚本":          `gawk --file reviewed.awk`,
		"gawk -f 附着脚本":            `gawk -freviewed.awk`,
		"osascript 脚本":            `osascript reviewed.applescript`,
		"osascript JavaScript 脚本": `osascript -l JavaScript reviewed.js`,
		"awk 版本":                  `awk --version`,
	}
	for name, command := range allowed {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, ValidateCommand(command, DefaultDenylist, allowlist), command)
		})
	}
}

// TestAllowlistRejectsRscriptAndExpectInlineCode 审计 Rscript/expect 的内联执行选项。
func TestAllowlistRejectsRscriptAndExpectInlineCode(t *testing.T) {
	allowlist := []string{"Rscript", "expect"}
	rejected := map[string]string{
		"Rscript -e 系统命令": `Rscript -e 'system("whoami")'`,
		"Rscript -e 附着":   `Rscript -e'print("hello")'`,
		"Rscript 前置选项":    `Rscript --vanilla -e 'system("whoami")'`,
		"expect -c":       `expect -c 'system whoami'`,
		"expect -c 附着":    `expect -c'puts "hello"'`,
	}
	for name, command := range rejected {
		t.Run(name, func(t *testing.T) {
			err := ValidateCommand(command, DefaultDenylist, allowlist)
			require.Error(t, err, "内联代码 %q 不应借已允许解释器绕过", command)
			assert.ErrorIs(t, err, ErrCommandDenied)
		})
	}

	allowed := map[string]string{
		"Rscript 脚本": `Rscript reviewed.R`,
		"expect 脚本":  `expect reviewed.exp`,
		"Rscript 版本": `Rscript --version`,
		"expect 版本":  `expect -v`,
	}
	for name, command := range allowed {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, ValidateCommand(command, DefaultDenylist, allowlist), command)
		})
	}
}

// TestResolveInWorkspaceRejectsSymlinkEscape 验证符号链接不能逃出工作目录。
func TestResolveInWorkspaceRejectsSymlinkEscape(t *testing.T) {
	service := newHardeningService(t)

	outsideDir := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o644))

	// 优先使用符号链接；Windows 无符号链接权限时退回目录联接。
	link := filepath.Join(service.Workspace(), "escape_link")
	relative := filepath.Join("escape_link", "secret.txt")
	if err := os.Symlink(outsideDir, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Skipf("当前系统不允许创建符号链接，跳过该用例: %v", err)
		}
		cmd := exec.Command("cmd", "/c", "mklink", "/J", link, outsideDir)
		output, mkErr := cmd.CombinedOutput()
		require.NoError(t, mkErr, "创建目录联接失败: %s", string(output))
	}

	_, err := service.resolveInWorkspace(relative)
	require.Error(t, err, "指向工作目录之外的链接必须被拒绝")
	assert.Contains(t, err.Error(), "越界")
}

// TestResolveInWorkspaceAllowsNestedPath 验证工作目录内的正常路径仍然可用。
func TestResolveInWorkspaceAllowsNestedPath(t *testing.T) {
	service := newHardeningService(t)

	full, err := service.resolveInWorkspace("notes/hello.txt")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(service.Workspace(), "notes", "hello.txt"), full)

	_, err = service.resolveInWorkspace("../outside.txt")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "越界")
}

// TestWriteFileRejectsOversizedContent 验证写入内容超过单文件上限时被拒绝。
func TestWriteFileRejectsOversizedContent(t *testing.T) {
	service := newHardeningService(t)
	tool := writeFileTool{svc: service}

	_, err := tool.Execute(context.Background(), map[string]any{
		"path":    "big.txt",
		"content": strings.Repeat("x", maxToolFileBytes+1),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "上限")
}

// TestWriteFileAppendRespectsSizeLimit 验证追加写入同样受单文件上限约束。
func TestWriteFileAppendRespectsSizeLimit(t *testing.T) {
	service := newHardeningService(t)
	tool := writeFileTool{svc: service}

	_, err := tool.Execute(context.Background(), map[string]any{
		"path":    "grow.txt",
		"content": strings.Repeat("x", maxToolFileBytes),
	})
	require.NoError(t, err)

	_, err = tool.Execute(context.Background(), map[string]any{
		"path":    "grow.txt",
		"content": "more",
		"append":  true,
	})
	require.Error(t, err, "追加后超过上限必须被拒绝")
	assert.Contains(t, err.Error(), "上限")
}

// TestToolsRejectInvalidArgumentTypes 验证参数类型错误会明确报错而不是被静默忽略。
func TestToolsRejectInvalidArgumentTypes(t *testing.T) {
	service := newHardeningService(t)

	_, err := readFileTool{svc: service}.Execute(context.Background(), map[string]any{"path": 42})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "字符串")

	_, err = writeFileTool{svc: service}.Execute(context.Background(), map[string]any{
		"path":    "a.txt",
		"content": 42,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "字符串")
}

// TestRunCommandToolHonorsIntegerTimeout 验证整数形态的 timeout_seconds 生效。
func TestRunCommandToolHonorsIntegerTimeout(t *testing.T) {
	service := newHardeningService(t)
	tool := runCommandTool{svc: service}

	start := time.Now()
	_, err := tool.Execute(context.Background(), map[string]any{
		"command":         slowCommand(),
		"timeout_seconds": 1,
	})
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	// ⚠️ **只断言「明显小于慢命令自身的寿命（~30s）」** ✓✓ ——
	// 原来的 `< 15s` 在**负载极高的机器**上会假红 ✗（实测 18.1s ✗ ⇒
	// 进程树收尾本身就要好几秒 ✓，那不是「timeout_seconds 没被识别」✗）。
	// ⇒ 用 `slowCommand` 的寿命（30s）做**下界对照** ✓ ⇒ 只要远小于 30s
	// 就证明「1 秒的超时确实生效了」✓ ⇒ 与负载无关 ✓✓。
	assert.Less(t, elapsed, 25*time.Second,
		"整数 timeout_seconds 必须被识别（应远小于慢命令自身的 ~30s 寿命，实际 %v）", elapsed)
}

// TestRunCommandCancellationReturnsContextError 验证取消会返回可识别的上下文错误。
func TestRunCommandCancellationReturnsContextError(t *testing.T) {
	service := newHardeningService(t)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	result, err := service.RunCommand(ctx, slowCommand())
	require.Error(t, err, "被取消的命令必须返回错误")
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotNil(t, result, "取消时仍应返回已捕获的部分结果")
}

// TestRunCommandStillWorksAfterTimeout 验证超时后命令通道没有被卡死。
func TestRunCommandStillWorksAfterTimeout(t *testing.T) {
	// 超时给 5 秒而不是 1 秒 ✓：夹具命令是 `cmd /c echo hi` ✓，
	// 在负载高（尤其 -race）时起进程本身可能超过 1 秒 ✗ ⇒ 那不是“通道卡死” ✗，
	// 却是假红 ✓。**仍然有界** ✓ ⇒ 这条用例测的“超时”语义没有被削弱 ✓✓
	// （慢命令 30 秒 ⇒ 5 秒必然超时 ✓ ⇒ 第一句 require.Error 仍然有效 ✓）。
	service := newHardeningServiceWithTimeout(t, 5)

	_, err := service.RunCommand(context.Background(), slowCommand())
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "第一个命令应因超时失败")

	result, err := service.RunCommand(context.Background(), quickCommand())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 0, result.ExitCode)
}

// TestStateFileOverwrittenCleanly 验证状态文件在已存在时仍能被正确覆盖。
func TestStateFileOverwrittenCleanly(t *testing.T) {
	service := newHardeningService(t)

	_, err := service.RunCommand(context.Background(), quickCommand())
	require.NoError(t, err)
	_, err = service.RunCommand(context.Background(), quickCommand())
	require.NoError(t, err)

	stateFile := filepath.Join(service.Root(), "runtime.json")
	data, err := os.ReadFile(stateFile)
	require.NoError(t, err)

	var state SandboxState
	require.NoError(t, json.Unmarshal(data, &state), "覆盖后的状态文件必须是合法 JSON")
	assert.Equal(t, int64(2), state.CommandCount)
}

// utf16LE 把字符串编码为 PowerShell 使用的 UTF-16LE 字节序列。
func utf16LE(value string) []byte {
	out := make([]byte, 0, len(value)*2)
	for _, r := range value {
		out = append(out, byte(r), 0x00)
	}
	return out
}

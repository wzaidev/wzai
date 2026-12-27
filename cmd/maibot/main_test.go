package main

// 命令行入口的分派测试（main.go）。
//
// 关键不变量：
//   - 未知命令必须**干净地失败**（打印提示 + 返回非零），不能 panic、不能启动主程序；
//   - usage 里列出的命令必须与 `run` 真正分派的命令**一致**
//     —— 否则用户照着帮助敲一个不存在的子命令。
//
// 注意：这里**不测试** `run` 子命令本身（它会真的把 bot 启动起来）。

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureOutput 捕获 fn 写到 stdout **与 stderr** 的内容。
//
// 错误提示（未知命令）走的是 stderr，只抓 stdout 会漏掉它。
func captureOutput(t *testing.T, fn func()) string {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	errR, errW, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout, os.Stderr = outW, errW
	defer func() { os.Stdout, os.Stderr = origOut, origErr }()

	fn()
	require.NoError(t, outW.Close())
	require.NoError(t, errW.Close())
	outData, err := io.ReadAll(outR)
	require.NoError(t, err)
	errData, err := io.ReadAll(errR)
	require.NoError(t, err)
	return string(outData) + string(errData)
}

// TestRunDispatchesKnownCommands 验证命令分派：已知命令成功，未知命令干净失败。
func TestRunDispatchesKnownCommands(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
	}{
		{"版本命令", []string{"version"}, 0, "wzai"},
		{"长选项版本", []string{"--version"}, 0, "wzai"},
		{"短选项版本", []string{"-v"}, 0, "wzai"},
		{"帮助命令", []string{"help"}, 0, "用法:"},
		{"长选项帮助", []string{"--help"}, 0, "用法:"},
		{"短选项帮助", []string{"-h"}, 0, "用法:"},
		{"未知命令", []string{"不存在的命令"}, 2, "未知命令"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var code int
			out := captureOutput(t, func() {
				code = run(tc.args)
			})
			assert.Equal(t, tc.wantCode, code, "退出码不符")
			assert.Contains(t, out, tc.wantOut, "输出不符")
		})
	}
}

// TestUnknownCommandDoesNotStartTheBot 验证未知命令不会误启动主程序。
//
// `run` 子命令会真的把主系统跑起来；未知命令必须停在分派层，
// 绝不能因为参数拼错就把 bot 启动（更糟的是把它当成了默认行为）。
//
// 判据是**立刻返回**且退出码为 2 —— 真启动了主程序的话，这个测试会挂住
// （而不是失败），所以它的失败形态本身就是「误启动」。
func TestUnknownCommandDoesNotStartTheBot(t *testing.T) {
	var code int
	out := captureOutput(t, func() {
		code = run([]string{"ruuun"}) // 故意拼错
	})
	assert.Equal(t, 2, code)
	assert.Contains(t, out, "未知命令")
	// 未知命令的输出应是「提示 + 帮助」，而不是主程序的启动日志。
	assert.Contains(t, out, "用法:", "未知命令应打印帮助")
}

// TestUsageListsEveryDispatchedCommand 验证 usage 与真实分派一致。
//
// 分派里新增了子命令却忘了写进帮助，用户就只能靠试错；
// 反过来，帮助里写了但分派里没有，用户敲了会得到「未知命令」。
func TestUsageListsEveryDispatchedCommand(t *testing.T) {
	out := captureOutput(t, func() { usage() })
	require.NotEmpty(t, out)

	// 分派里真正支持的子命令。
	//
	// 帮助里的命令名是**实际可执行文件名**（不写死）——
	// 同一个二进制被装成不同名字时，帮助依然与真实用法一致。
	dispatched := []string{"run", "version", "config", "db", "plugin"}
	name := binaryName()
	for _, cmd := range dispatched {
		assert.Contains(t, out, name+" "+cmd,
			"usage 里应列出子命令 %q（分派里有、帮助里没有）", cmd)
	}
}

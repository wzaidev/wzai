package paths

// 路径解析的单元测试（paths.go）。
//
// 这些函数决定了「配置 / 日志 / 数据库 / 资源」落在哪里 ——
// 解析错了，轻则数据写到别处，重则越权读写。
//
// 注意：根目录只在进程内解析一次（rootOnce），所以环境变量必须在
// **第一次调用之前**设置 —— 这里放在 TestMain 里做。

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain 在任何路径解析之前设置实例目录与资源目录。
func TestMain(m *testing.M) {
	instance, err := os.MkdirTemp("", "paths-instance-*")
	if err != nil {
		panic(err)
	}
	resource, err := os.MkdirTemp("", "paths-resource-*")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv(InstanceDirectoryEnv, instance)
	_ = os.Setenv(ResourceDirectoryEnv, resource)
	code := m.Run()
	_ = os.RemoveAll(instance)
	_ = os.RemoveAll(resource)
	os.Exit(code)
}

// TestInstanceRootHonoursEnv 验证实例目录环境变量生效。
func TestInstanceRootHonoursEnv(t *testing.T) {
	root := InstanceRoot()
	require.NotEmpty(t, root)
	assert.True(t, filepath.IsAbs(root), "实例目录应是绝对路径: %q", root)
	assert.Equal(t, os.Getenv(InstanceDirectoryEnv), root)
}

// TestResourceRootHonoursEnv 验证资源目录环境变量生效。
func TestResourceRootHonoursEnv(t *testing.T) {
	root := ResourceRoot()
	require.NotEmpty(t, root)
	assert.True(t, filepath.IsAbs(root), "资源目录应是绝对路径: %q", root)
	assert.Equal(t, os.Getenv(ResourceDirectoryEnv), root)
}

// TestErrorIsNilNormally 验证正常情况下没有初始化错误。
func TestErrorIsNilNormally(t *testing.T) {
	assert.NoError(t, Error())
}

// TestResourceAndInstanceJoin 验证路径拼接。
func TestResourceAndInstanceJoin(t *testing.T) {
	assert.Equal(t, filepath.Join(ResourceRoot(), "prompts", "a.prompt"), Resource("prompts", "a.prompt"))
	assert.Equal(t, filepath.Join(InstanceRoot(), "config", "bot_config.toml"), Instance("config", "bot_config.toml"))
}

// TestDataCreatesDirectory 验证 Data 会把目录建出来。
func TestDataCreatesDirectory(t *testing.T) {
	p := Data("images")
	assert.Equal(t, filepath.Join(InstanceRoot(), "data", "images"), p)
	dir := filepath.Dir(p)
	info, err := os.Stat(dir)
	require.NoError(t, err, "data 目录应被创建")
	assert.True(t, info.IsDir())
}

// TestLogsCreatesDirectory 验证日志目录会被创建。
func TestLogsCreatesDirectory(t *testing.T) {
	p := Logs()
	assert.Equal(t, filepath.Join(InstanceRoot(), "logs"), p)
	info, err := os.Stat(p)
	require.NoError(t, err, "日志目录应被创建")
	assert.True(t, info.IsDir())
}

// TestConfigJoin 验证配置路径拼接（不创建目录）。
func TestConfigJoin(t *testing.T) {
	assert.Equal(t, filepath.Join(InstanceRoot(), "config", "bot_config.toml"),
		Config("bot_config.toml"))
}

// TestEnsureDirCreatesNested 验证 EnsureDir 能创建多级目录。
func TestEnsureDirCreatesNested(t *testing.T) {
	target := filepath.Join(t.TempDir(), "a", "b", "c")
	require.NoError(t, EnsureDir(target))
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

// TestFindSourceRootFindsGoMod 验证向上寻找 go.mod。
func TestFindSourceRootFindsGoMod(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n"), 0o644))
	nested := filepath.Join(root, "a", "b")
	require.NoError(t, os.MkdirAll(nested, 0o755))

	found := findSourceRoot(nested, filepath.Join(root, "exe"))
	assert.Equal(t, root, found)
}

// TestFindSourceRootFindsPyproject 验证也认 pyproject.toml。
func TestFindSourceRootFindsPyproject(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "pyproject.toml"), []byte("[project]\n"), 0o644))
	nested := filepath.Join(root, "x")
	require.NoError(t, os.MkdirAll(nested, 0o755))

	found := findSourceRoot(nested, filepath.Join(root, "exe"))
	assert.Equal(t, root, found)
}

// TestFindSourceRootFallsBackToExeDir 验证找不到时回退到可执行文件目录。
func TestFindSourceRootFallsBackToExeDir(t *testing.T) {
	empty := t.TempDir()
	exeDir := filepath.Join(empty, "bin")
	require.NoError(t, os.MkdirAll(exeDir, 0o755))

	found := findSourceRoot(empty, exeDir)
	assert.Equal(t, exeDir, found, "找不到仓库根时应回退到可执行文件目录")
}

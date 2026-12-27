package pluginhost

import (
	"os"
	"path/filepath"
	"testing"
)

// TestIsGoSharedLibrary 验证 Go c-shared 插件识别逻辑。
//
// wzai/plugins_ext/echo.dll 是用 -buildmode=c-shared 编译的 Go 插件，
// 必须被识别为 Go c-shared（不能 FreeLibrary/dlclose）；
// 而普通 C 插件、以及不存在的文件，必须被识别为「可以安全卸载」。
func TestIsGoSharedLibrary(t *testing.T) {
	goShared := filepath.Join("..", "plugins_ext", "echo.dll")
	if _, err := os.Stat(goShared); err != nil {
		t.Skipf("Go c-shared 样例插件不存在: %v", err)
	}
	if !isGoSharedLibrary(goShared) {
		t.Fatalf("Go c-shared 插件应被识别: %s", goShared)
	}

	// 不存在的文件 -> 非 Go c-shared（可安全卸载）。
	if isGoSharedLibrary(filepath.Join(t.TempDir(), "missing.dll")) {
		t.Fatal("不存在的文件不应被识别为 Go c-shared")
	}

	// 纯文本文件（不是 PE）-> 非 Go c-shared。
	fake := filepath.Join(t.TempDir(), "fake.dll")
	if err := os.WriteFile(fake, []byte("not a PE file"), 0o644); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	if isGoSharedLibrary(fake) {
		t.Fatal("非 Go 文件不应被识别为 Go c-shared")
	}
}

// TestIsPluginFile 验证插件文件名的识别规则。
func TestIsPluginFile(t *testing.T) {
	cases := map[string]bool{
		"echo.dll":   true,
		"echo.DLL":   true,
		"echo.so":    true,
		"echo.dylib": true,
		"echo.txt":   false,
		"echo":       false,
	}
	for name, want := range cases {
		if got := IsPluginFile(name); got != want {
			t.Fatalf("IsPluginFile(%q) = %v, 期望 %v", name, got, want)
		}
	}
}

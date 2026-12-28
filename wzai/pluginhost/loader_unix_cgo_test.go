//go:build unix && cgo && !race

package pluginhost_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wzai/wzai/pluginhost"
)

// findUnixCC returns a C compiler for building a tiny native plugin, or "" to
// skip when no toolchain is available.
func findUnixCC() string {
	for _, name := range []string{"cc", "gcc", "clang"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func buildUnixTestPlugin(t *testing.T, source string) string {
	t.Helper()
	cc := findUnixCC()
	if cc == "" {
		t.Skip("no C compiler available for unix native plugin test")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "plugin.c")
	if err := os.WriteFile(src, []byte(source), 0o644); err != nil {
		t.Fatalf("write plugin source: %v", err)
	}
	ext := ".so"
	args := []string{"-shared", "-fPIC"}
	if runtime.GOOS == "darwin" {
		ext = ".dylib"
		args = []string{"-dynamiclib", "-fPIC"}
	}
	out := filepath.Join(dir, "plugin"+ext)
	args = append(args, "-o", out, src)
	cmd := exec.Command(cc, args...)
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build unix native plugin with %s: %v: %s", cc, err, combined)
	}
	return out
}

const exportedSymbolPluginC = `
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
    uint64_t abi;
    uintptr_t call_fn;
    uint64_t slot;
} host_api_t;

typedef struct {
    uint64_t abi;
    uintptr_t call_fn;
    uintptr_t shut_fn;
} plugin_api_t;

int wzai_plugin_init(const host_api_t *host, plugin_api_t **out) {
    (void)host;
    plugin_api_t *api = (plugin_api_t*)calloc(1, sizeof(plugin_api_t));
    if (!api) return 1;
    api->abi = 1;
    api->call_fn = 0;   /* rely on exported plugin_call */
    api->shut_fn = 0;   /* rely on exported plugin_shutdown */
    *out = api;
    return 0;
}

const char* plugin_call(const char* method, const char* payload) {
    (void)payload;
    if (strcmp(method, "plugin.register") == 0) {
        return "{\"name\":\"unix_sym\",\"version\":\"1.0.0\",\"permissions\":[\"events\"]}";
    }
    if (strcmp(method, "plugin.setup") == 0) {
        return "{\"ok\":true}";
    }
    if (strcmp(method, "plugin.shutdown") == 0) {
        return "{\"ok\":true}";
    }
    return "{\"error\":\"unknown method\"}";
}

void plugin_shutdown(void) {}
`

const missingCallPluginC = `
#include <stdint.h>
#include <stdlib.h>

typedef struct {
    uint64_t abi;
    uintptr_t call_fn;
    uint64_t slot;
} host_api_t;

typedef struct {
    uint64_t abi;
    uintptr_t call_fn;
    uintptr_t shut_fn;
} plugin_api_t;

int wzai_plugin_init(const host_api_t *host, plugin_api_t **out) {
    (void)host;
    plugin_api_t *api = (plugin_api_t*)calloc(1, sizeof(plugin_api_t));
    if (!api) return 1;
    api->abi = 1;
    api->call_fn = 0;
    api->shut_fn = 0;
    *out = api;
    return 0;
}
`

// TestUnixExportedSymbolPlugin verifies the Unix loader accepts a plugin that
// returns callFn == 0 and resolves plugin_call by dlsym (Go c-shared style).
func TestUnixExportedSymbolPlugin(t *testing.T) {
	libPath := buildUnixTestPlugin(t, exportedSymbolPluginC)
	host := pluginhost.New(nil)
	handle, err := host.Load(libPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	info, err := handle.Register()
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	if info.Name != "unix_sym" {
		t.Fatalf("unexpected plugin name %q", info.Name)
	}
	if err := handle.Setup(nil); err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	host.UnloadPath(libPath)
}

// TestUnixMissingPluginCallReportsError verifies lookup errors are explicit
// when a plugin returns callFn == 0 but does not export plugin_call.
func TestUnixMissingPluginCallReportsError(t *testing.T) {
	libPath := buildUnixTestPlugin(t, missingCallPluginC)
	host := pluginhost.New(nil)
	handle, err := host.Load(libPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	defer handle.Unload()
	_, err = handle.Register()
	if err == nil {
		t.Fatal("expected error for missing plugin_call symbol")
	}
	if !strings.Contains(err.Error(), "plugin_call") {
		t.Fatalf("error should mention missing symbol, got: %v", err)
	}
}

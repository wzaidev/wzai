// echo.c - Simple external plugin for wzai in pure C
// Compile: gcc -shared -o echo.dll echo.c

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#if defined(_WIN32)
#define WZAI_EXPORT __declspec(dllexport)
#else
#define WZAI_EXPORT __attribute__((visibility("default")))
#endif

// Permissions are declared in plugin.register ("permissions" array):
//   basic:     events, send_message, log, config, service, adapter
//   sensitive: terminal, network, filesystem
// Sensitive permissions must be granted by wzai (persisted in
// data/plugin_permissions.json); otherwise this plugin is held in a pending
// state and plugin.setup is not called. Legacy plugins that omit permissions
// keep basic host APIs but are denied terminal/network/filesystem by default.
//
// If this plugin needed sensitive capabilities it would declare e.g.
//   "permissions":["events","send_message","terminal","network","filesystem"]
// and call the corresponding host methods (only after approval):
//   host.exec      {"command":"echo","args":["hi"],"timeout_ms":2000}
//                  -> {"stdout":"hi\n","stderr":"","exit_code":0}
//   host.http      {"method":"GET","url":"https://example.com/"}
//                  -> {"status":200,"headers":{...},"body":"..."}
//   host.readFile  {"path":"notes.txt"}   -> {"content":"...","size":n}
//   host.writeFile {"path":"notes.txt","content":"hi"} -> {"ok":true,"bytes":2}
// These paths are restricted to the plugin sandbox work directory
// (data/plugins/<name>); traversal and symlink escapes are rejected.

// Host API struct handed to us by wzai
typedef struct {
    uint64_t abi;
    uintptr_t call_fn;  // host call function pointer (unused for now)
    uint64_t slot;
} host_api_t;

typedef struct {
    uint64_t abi;
    uintptr_t call_fn;
    uintptr_t shut_fn;
} plugin_api_t;

static host_api_t* g_host = NULL;

// Forward declarations
const char* plugin_call(const char* method, const char* payload);
void plugin_shutdown(void);

WZAI_EXPORT
int wzai_plugin_init(const host_api_t* host, plugin_api_t** out) {
    g_host = (host_api_t*)host;
    plugin_api_t* api = (plugin_api_t*)calloc(1, sizeof(plugin_api_t));
    api->abi = 1;
    api->call_fn = (uintptr_t)plugin_call;
    api->shut_fn = (uintptr_t)plugin_shutdown;
    *out = api;
    return 0;
}

WZAI_EXPORT
const char* plugin_call(const char* method, const char* payload) {
    if (strcmp(method, "plugin.register") == 0) {
        return "{\"name\":\"echo\",\"version\":\"1.0.0\",\"description\":\"Echo plugin (C)\",\"events\":[\"message\"],\"permissions\":[\"events\",\"send_message\"]}";
    }
    if (strcmp(method, "plugin.setup") == 0) {
        return "{\"ok\":true}";
    }
    if (strcmp(method, "plugin.shutdown") == 0) {
        return "{\"ok\":true}";
    }
    if (strcmp(method, "event.dispatch") == 0) {
        // Parse payload to check for "ping" text
        if (payload && strstr(payload, "\"text\":\"ping\"")) {
            // Return host call to reply pong
            return "{\"result\":\"ok\",\"host\":[{\"id\":\"h1\",\"method\":\"host.reply\",\"payload\":{\"bot_id\":\"stdin\",\"adapter\":\"stdin\",\"target\":{\"type\":\"private\",\"user_id\":\"stdin\"},\"message\":\"pong (from C plugin)\"}}]}";
        }
        return "{\"ok\":true}";
    }
    return "{\"error\":\"unknown method\"}";
}

WZAI_EXPORT
void plugin_shutdown(void) {
    // cleanup
}

// echo.c - Simple external plugin for wzai in pure C
// Compile: gcc -shared -o echo.dll echo.c

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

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

__declspec(dllexport)
int wzai_plugin_init(const host_api_t* host, plugin_api_t** out) {
    g_host = (host_api_t*)host;
    plugin_api_t* api = (plugin_api_t*)calloc(1, sizeof(plugin_api_t));
    api->abi = 1;
    api->call_fn = (uintptr_t)plugin_call;
    api->shut_fn = (uintptr_t)plugin_shutdown;
    *out = api;
    return 0;
}

__declspec(dllexport)
const char* plugin_call(const char* method, const char* payload) {
    if (strcmp(method, "plugin.register") == 0) {
        return "{\"name\":\"echo\",\"version\":\"1.0.0\",\"description\":\"Echo plugin (C)\",\"events\":[\"message\"]}";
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

__declspec(dllexport)
void plugin_shutdown(void) {
    // cleanup
}

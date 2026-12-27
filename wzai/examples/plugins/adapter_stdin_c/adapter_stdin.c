// adapter_stdin.c — example external wzai *adapter* (kind "adapter") in pure C.
//
// It registers a second console adapter named "stdin_c". Config comes from
// wzai.yaml: adapters.stdin_c.instances[]. Instances only have one optional
// field "nick". On adapter.start it emits bot_connected; the host then
// dispatches no further work (this demo never receives stdin lines — see
// adapter/stdin for the real builtin console adapter). It demonstrates the
// full ABI: register/schema/validate/start/stop/instances/send.
//
// Build (Windows, mingw-w64):
//   gcc -shared -o plugins_ext/stdin_c.dll examples/plugins/adapter_stdin_c/adapter_stdin.c

#include <stdint.h>
#include <stdio.h>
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

static host_api_t* g_host = NULL;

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

static const char* REGISTER_JSON =
    "{"
    "\"name\":\"stdin_c\","
    "\"version\":\"1.0.0\","
    "\"description\":\"External C console adapter (demo)\","
    "\"kind\":\"adapter\","
    "\"schema\":{"
      "\"instance_fields\":["
        "{\"key\":\"nick\",\"label\":\"Nickname\",\"type\":\"text\",\"default\":\"stdin_c\"}"
      "],"
      "\"instance_default\":{\"nick\":\"stdin_c\"}"
    "}"
    "}";

__declspec(dllexport)
const char* plugin_call(const char* method, const char* payload) {
    if (strcmp(method, "plugin.register") == 0) {
        return REGISTER_JSON;
    }
    if (strcmp(method, "adapter.validate") == 0) {
        // require an "instances" array
        if (payload && strstr(payload, "\"instances\"")) return "{\"ok\":true}";
        return "{\"error\":\"stdin_c: adapters.stdin_c.instances is required\"}";
    }
    if (strcmp(method, "adapter.start") == 0) {
        // Bots are registered via adapter.emit batched host calls:
        return "{\"result\":\"ok\",\"host\":[{\"id\":\"e1\",\"method\":\"adapter.emit\",\"payload\":{\"action\":\"bot_connected\",\"bot_id\":\"stdin_c\",\"nickname\":\"stdin_c\"}}]}";
    }
    if (strcmp(method, "adapter.stop") == 0) {
        return "{\"ok\":true}";
    }
    if (strcmp(method, "adapter.instances") == 0) {
        return "[{\"name\":\"console\",\"bot_id\":\"stdin_c\",\"online\":true}]";
    }
    if (strcmp(method, "adapter.send") == 0) {
        // In a real adapter we would print to the console here.
        return "{\"message_id\":\"0\"}";
    }
    if (strcmp(method, "plugin.setup") == 0 || strcmp(method, "plugin.shutdown") == 0) {
        return "{\"ok\":true}";
    }
    return "{\"error\":\"unknown method\"}";
}

__declspec(dllexport)
void plugin_shutdown(void) {}

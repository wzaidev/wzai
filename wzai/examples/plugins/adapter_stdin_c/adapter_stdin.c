// adapter_stdin.c — example external wzai *adapter* (kind "adapter") in pure C.
//
// It registers an adapter named "stdin_c". Config comes from wzai.yaml:
//   adapters:
//     stdin_c:
//       instances:
//         - nick: stdin_c
//
// Protocol demonstrated:
//   - plugin.register returns kind:"adapter" and a config schema.
//   - adapter.validate requires an "instances" array.
//   - adapter.start returns a batch of host calls in the response "host"
//     array: adapter.emit bot_connected registers the bot with the host.
//   - adapter.send logs the outgoing message to stderr, returns a SentMessage
//     in "result", and emits an adapter.emit log call in the response "host"
//     array (proving host calls are served from adapter.* responses too).
//   - adapter.stop emits bot_disconnected through the response "host" array.
//   - adapter.instances returns a bare JSON array of AdapterInstanceInfo.
//   - adapter.poll drains asynchronously queued plugin -> host calls and
//     returns them in the response "host" array (empty here, demonstrating
//     compatibility with hosts that poll even when a plugin has no background
//     events yet).
//
// Real stdin reading / async events (limitation and protocol):
//   A background thread can only call the host when the host supplied a
//   non-zero host->plugin call_fn in host_api_t (cgo builds do; no-cgo builds
//   pass 0). With call_fn == 0 the plugin has no way to synchronously call the
//   host from an arbitrary thread, so this demo does not spawn a reader thread
//   and instead expects the host to drive it via adapter.* calls.
//
//   Instead, a plugin can keep a thread-safe queue of adapter.emit payloads
//   (login completion, inbound messages, logs) filled by background threads.
//   The host calls adapter.poll periodically (CGO_ENABLED=0 hosts included)
//   and the plugin returns everything currently queued in the standard "host"
//   response array:
//
//     {"host":[
//       {"id":"evt-1","method":"adapter.emit","payload":{"action":"bot_connected","bot_id":"12345","nickname":"bot"}},
//       {"id":"evt-2","method":"adapter.emit","payload":{"action":"event","event":{
//         "kind":"message","type":"message.group","bot_id":"12345",
//         "message_type":"group","sub_type":"normal","user_id":"2000",
//         "group_id":"999000","group_name":"Demo","message_id":"55",
//         "time":1710000000,"raw_message":"hi",
//         "sender":{"user_id":"2000","nickname":"nick","card":"card","role":"owner"},
//         "message":[{"type":"text","data":{"text":"hi"}}]
//       }}}
//     ],"result":"ok"}
//
//   Polling must return quickly when the queue is empty ({"host":[]}); the
//   host sleeps between polls and never busy-spins. If a legacy plugin does
//   not implement adapter.poll it may return {"error":"unknown method"} (the
//   host detects "unsupported"/"unknown method" and stops polling quietly), or
//   simply return an empty host array.
//   For a full stdin console adapter see the builtin adapter/stdin package.
//
// Build:
//   Windows (mingw-w64):
//     gcc -shared -o plugins_ext/stdin_c.dll examples/plugins/adapter_stdin_c/adapter_stdin.c
//   Linux:
//     gcc -shared -fPIC -o plugins_ext/stdin_c.so examples/plugins/adapter_stdin_c/adapter_stdin.c
//   macOS:
//     clang -shared -fPIC -o plugins_ext/stdin_c.dylib examples/plugins/adapter_stdin_c/adapter_stdin.c
//
// Permissions:
//   This adapter only uses basic capabilities, declared below as
//   ["adapter","log","events"]. If it needed terminal/network/filesystem it
//   would declare them in "permissions"; wzai would then hold adapter.start
//   (pending permission approval) until an administrator grants them in
//   data/plugin_permissions.json. The host exec/http/fs methods are also
//   permission-checked on every call.
//
// See examples/plugins/README.md for more details.

#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#if defined(_WIN32)
#define WZAI_EXPORT __declspec(dllexport)
#else
#define WZAI_EXPORT __attribute__((visibility("default")))
#endif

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
static int g_started = 0;
static unsigned long g_send_count = 0;
static char g_send_response[1024];

WZAI_EXPORT const char* plugin_call(const char* method, const char* payload);
WZAI_EXPORT void plugin_shutdown(void);

WZAI_EXPORT
int wzai_plugin_init(const host_api_t* host, plugin_api_t** out) {
    g_host = (host_api_t*)host;
    plugin_api_t* api = (plugin_api_t*)calloc(1, sizeof(plugin_api_t));
    if (!api) return 1;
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
    "\"permissions\":[\"adapter\",\"log\",\"events\"],"
    "\"schema\":{"
      "\"instance_fields\":["
        "{\"key\":\"nick\",\"label\":\"Nickname\",\"type\":\"text\",\"default\":\"stdin_c\"}"
      "],"
      "\"instance_default\":{\"nick\":\"stdin_c\"}"
    "}"
    "}";

WZAI_EXPORT
const char* plugin_call(const char* method, const char* payload) {
    (void)payload;

    if (strcmp(method, "plugin.register") == 0) {
        return REGISTER_JSON;
    }
    if (strcmp(method, "adapter.validate") == 0) {
        // require an "instances" array
        if (payload && strstr(payload, "\"instances\"")) return "{\"ok\":true}";
        return "{\"error\":\"stdin_c: adapters.stdin_c.instances is required\"}";
    }
    if (strcmp(method, "adapter.start") == 0) {
        // Bots are registered via adapter.emit batched host calls. The host
        // serves this "host" array synchronously while handling adapter.start.
        g_started = 1;
        return "{"
            "\"result\":\"ok\","
            "\"host\":["
              "{\"id\":\"start-bot\",\"method\":\"adapter.emit\","
               "\"payload\":{\"action\":\"bot_connected\",\"bot_id\":\"stdin_c\","
                            "\"nickname\":\"stdin_c\"}},"
              "{\"id\":\"start-log\",\"method\":\"adapter.emit\","
               "\"payload\":{\"action\":\"log\",\"msg\":\"stdin_c adapter started\"}}"
            "]"
        "}";
    }
    if (strcmp(method, "adapter.stop") == 0) {
        g_started = 0;
        return "{"
            "\"result\":\"ok\","
            "\"host\":["
              "{\"id\":\"stop-bot\",\"method\":\"adapter.emit\","
               "\"payload\":{\"action\":\"bot_disconnected\",\"bot_id\":\"stdin_c\","
                            "\"reason\":\"adapter.stop\"}}"
            "]"
        "}";
    }
    if (strcmp(method, "adapter.instances") == 0) {
        // Bare JSON array (not wrapped in a response envelope).
        return "[{\"name\":\"console\",\"bot_id\":\"stdin_c\",\"online\":true}]";
    }
    if (strcmp(method, "adapter.send") == 0) {
        // A real adapter would print the message to the console/stdin here.
        // Demo: log to stderr, record the call, and return both a result and
        // an adapter.emit log host call.
        fprintf(stderr, "[stdin_c] adapter.send: %s\n", payload ? payload : "");
        g_send_count++;
        snprintf(g_send_response, sizeof(g_send_response),
            "{"
              "\"result\":{\"message_id\":\"stdin_c-%lu\"},"
              "\"host\":["
                "{\"id\":\"send-log\",\"method\":\"adapter.emit\","
                 "\"payload\":{\"action\":\"log\",\"msg\":\"stdin_c send handled\"}}"
              "]"
            "}",
            g_send_count);
        return g_send_response;
    }
    if (strcmp(method, "adapter.api") == 0) {
        return "{\"result\":{\"ok\":true}}";
    }
    if (strcmp(method, "adapter.poll") == 0) {
        // Async events would be drained from a thread-safe queue here and
        // returned in the "host" array; this demo has none queued yet.
        // Always return quickly so the host poll loop stays idle-friendly.
        return "{\"host\":[],\"result\":\"ok\"}";
    }
    if (strcmp(method, "plugin.setup") == 0) {
        return "{\"ok\":true}";
    }
    if (strcmp(method, "plugin.shutdown") == 0) {
        g_started = 0;
        return "{\"ok\":true}";
    }
    return "{\"error\":\"unknown method\"}";
}

WZAI_EXPORT
void plugin_shutdown(void) {
    // Keep in sync with the plugin.shutdown RPC path above.
    g_started = 0;
}

# External wzai plugin examples

These examples speak the JSON-RPC / C ABI in `pluginabi` and `pluginhost`.
Place built libraries in `plugins_ext/` (or `external_dir` in `wzai.yaml`).

## Build

### Pure C plugins (`echo_c`, `adapter_stdin_c`)

```sh
# Linux
gcc -shared -fPIC -o plugins_ext/echo.so examples/plugins/echo_c/echo.c
gcc -shared -fPIC -o plugins_ext/stdin_c.so examples/plugins/adapter_stdin_c/adapter_stdin.c

# macOS
clang -shared -fPIC -o plugins_ext/echo.dylib examples/plugins/echo_c/echo.c
clang -shared -fPIC -o plugins_ext/stdin_c.dylib examples/plugins/adapter_stdin_c/adapter_stdin.c

# Windows (mingw-w64)
gcc -shared -o plugins_ext/echo.dll examples/plugins/echo_c/echo.c
gcc -shared -o plugins_ext/stdin_c.dll examples/plugins/adapter_stdin_c/adapter_stdin.c
```

The examples use `WZAI_EXPORT` (`__declspec(dllexport)` on Windows,
`__attribute__((visibility("default")))` elsewhere), so the same source builds
on all three platforms.

### Go c-shared plugins (`echo`)

```sh
cd examples/plugins/echo
go build -buildmode=c-shared -o ../../../plugins_ext/echo.dll
```

(use `.so` on Linux, `.dylib` on macOS). The Go example's protocol logic is
cgo-free so `go build ./...` with `CGO_ENABLED=0` still checks it.

## Protocol notes

Host-to-plugin calls are `plugin_call(method, payload)`; plugin-to-host batched
calls are returned in the response envelope:

```json
{"result": ..., "host": [{"id": "h1", "method": "host.log", "payload": {...}}]}
```

The `host` array is served for every method, including `adapter.start`,
`adapter.stop`, `adapter.send`, `adapter.api`, `adapter.instances`,
`event.dispatch` and `plugin.setup`. A non-empty top-level `"error"` field is
treated as a protocol error (including from `plugin.setup` /
`plugin.shutdown`).

Plugins without cgo can also callback the host synchronously through the
`host.call` method. Payload:

```json
{"slot": 1, "id": "h1", "method": "host.log", "payload": {"level": "info", "msg": "hi"}}
```

The host routes it to the `onCall` handler registered for `slot` and returns an
`RPCResponse` JSON document (`{"id":"h1","result":...}` or
`{"id":"h1","error":"..."}`). An unknown slot returns a Go-side error
`host.call: invalid slot N`.

`adapter_stdin_c` demonstrates `adapter.start` registering a bot via
`adapter.emit bot_connected`, `adapter.send` logging and returning a result +
`adapter.emit log`, `adapter.stop` emitting `bot_disconnected`, and
`adapter.poll` returning an empty queue (`{"host":[],"result":"ok"}`). It does
not spawn a real stdin reader thread: with `host_api_t.call_fn == 0` (no-cgo
host) the plugin has no synchronous host entry to call from a background
thread; see the comments in `adapter_stdin_c/adapter_stdin.c`.

## Asynchronous adapter events: `adapter.poll`

A plugin may have background threads (network clients, stdin readers, login
flows) that produce events when the host has `call_fn == 0` (for example
Windows/Linux hosts built with `CGO_ENABLED=0`). The host polls the plugin
periodically with `adapter.poll` so the plugin never needs a synchronous
host-call entry point from those threads.

Protocol:

- Host -> plugin method: `adapter.poll`, payload is empty or `{}`.
- Plugin -> host response: the same envelope used by every method, with a
  `host` array of batched `RPCRequest`s. The host executes them through the
  normal `adapter.emit` handler (register/disconnect bots, dispatch events,
  log) and applies the handle's permission checks exactly like any other
  `host` array.
- Empty queue: return quickly with `{"host":[]}` or `{"host":[],"result":"ok"}`.
  Do not block waiting for an event; the host sleeps between polls (default
  50 ms, configurable with `poll_interval_ms` / `poll_interval` in the adapter
  config, disabled with `poll: false`) and does not busy-spin.
- Background threads enqueue `adapter.emit` payloads into their own
  thread-safe queue; `adapter.poll` drains the queue atomically and returns the
  entries. Multiple events may be returned per poll.
- Legacy plugins without `adapter.poll`: return
  `{"error":"unknown method"}` (or include `unsupported` / `not implemented`).
  The host then stops polling and logs at debug level once. The host also
  stops polling if `adapter.poll` exceeds its timeout (`poll_timeout_ms`,
  default 2000 ms) or repeats errors, backing off instead of spamming logs.
- On `Stop`, the host first stops and waits for the poll goroutine, then calls
  `adapter.stop` (serving any `host` array in its response), so polling never
  races with stop or an unloaded handle.

Async event example (login completion and a group message):

```json
// adapter.poll response
{
  "result": "ok",
  "host": [
    {
      "id": "evt-login",
      "method": "adapter.emit",
      "payload": {
        "action": "bot_connected",
        "bot_id": "12345",
        "nickname": "DemoBot"
      }
    },
    {
      "id": "evt-msg",
      "method": "adapter.emit",
      "payload": {
        "action": "event",
        "event": {
          "kind": "message",
          "type": "message.group",
          "bot_id": "12345",
          "message_type": "group",
          "sub_type": "normal",
          "user_id": "2000",
          "group_id": "999000",
          "group_name": "Demo Group",
          "message_id": "55",
          "time": 1710000000,
          "raw_message": "hi [@bot]",
          "sender": {
            "user_id": "2000",
            "nickname": "nick",
            "card": "card",
            "role": "owner"
          },
          "message": [
            {"type": "text", "data": {"text": "hi "}},
            {"type": "at", "data": {"qq": "12345", "display": "@bot"}}
          ]
        }
      }
    }
  ]
}
```

Event field mapping notes (accepted by `dispatchEvent`):

- `bot_id` (string or number) selects the registered bot; when omitted, the
  event has no bot instead of arbitrarily using the first registered bot.
- `sender.role` or top-level `role` carries the group role
  (`owner` / `admin` / `member`, with common aliases normalized) and is copied
  to `core.Event.Sender.Role` so plugins such as Human Agent `.group manage`
  can verify group permissions. Other sender fields: `sender.user_id`,
  `sender.card`, `sender.nickname` / `name`.
- `group_id`, `group_name`, `message_type` (`group` / `private`), `sub_type`,
  `user_id`, `message_id`, `raw_message` and `time` (Unix seconds; numeric or
  string millisecond timestamps are normalized to seconds) are mapped.
- `message` / `segments` accept a string, a segment array, or a `core.Message`
  object (`{"segments":[{"type":"text","data":{"text":"..."}}, ...]}`). Text,
  At (`qq`), reply (`id`) and image/file (`file`, `url`, `id`, `name`, `size`,
  `attachment` metadata) segments are preserved. `at` and `mentioned`
  (arrays, comma-separated strings, or `{"bot":true,...}` objects) also feed
  `Event.At` and `Event.IsToMe`. Reply segments fill `Event.QuoteID`.
- `action: "bot_disconnected"` removes the bot and triggers
  `bot:disconnected`; `action: "log"` accepts `level` and `msg`.

## Ordinary external plugins: async `plugin.poll` and host results

Regular external plugins (`kind` omitted or `"plugin"`) get the same two-way
polling bridge as adapters when the host has no synchronous host-call entry
point (`host_api.call_fn == 0`, e.g. `CGO_ENABLED=0` builds).

Protocol:

- Host -> plugin method: `plugin.poll`, payload is `{}` when there are no
  pending host-call results, otherwise:
  ```json
  {"responses":[
    {"id":"req1","result":{"version":"wzai"},"error":""}
  ]}
  ```
- Plugin response: the standard envelope, optionally carrying `host` calls:
  ```json
  {"result":"ok","host":[
    {"id":"req2","method":"host.api","payload":{"action":"get_status"}}
  ]}
  ```
- Host-call result capture: every host call in a response `host` array (and
  from the synchronous `host.call` fallback) that has a non-empty `id` is
  executed normally and its result (`RPCResponse.Result` raw JSON, or `error`)
  is queued for that handle. On the next `plugin.poll` the queued entries are
  sent in `responses` and the queue is cleared. Calls with an empty `id` are
  not queued. At most 256 newest results are retained if the plugin never
  polls. This works for `event.dispatch`, `plugin.setup`, `plugin.poll` and
  other responses.
- Polling defaults to every 50 ms with a 2 s per-call timeout. Configure per
  plugin under `external.<name>.config`: `poll_interval_ms` (e.g. `20`) or
  `poll_interval` (e.g. `"20ms"`), timeout `poll_timeout_ms` / `poll_timeout`,
  and disable with `poll: false`. An empty queue returns `{}`; do not block
  inside `plugin.poll`.
- Legacy plugins without `plugin.poll` reply with
  `{"error":"unknown method"}` (or `unsupported` / `not implemented`); the
  host stops polling quietly after one attempt and logs at debug level.
- Lifecycle: `plugin.poll` and `event.dispatch` are serialized so the native
  plugin is never entered concurrently. On cleanup/Stop the host stops and
  waits for the poll goroutine before `plugin.shutdown` and unload.
- `plugin.register` may return `"priority": <number>` (lower runs earlier;
  default 100). A non-zero `external.<name>.priority` in config overrides it.

### Event dispatch result and stop propagation

Ordinary plugin `event.dispatch` responses may return `result` as
`{"handled":true}` (or `{"stop":true}`). When the host sees `handled: true` or
top-level `stop: true` in the unwrapped result, it marks the event stopped
(`Event.Stop()`), and the event bus does not run later priority/route groups.
Handlers already running in the same group are not cancelled. Batched `host`
calls in the same response still execute. The serialized event sent to plugins
includes `quote_id` as well as reply segments inside `message.segments`.

## New basic host methods (ordinary plugins)

These methods require no sensitive permission (legacy plugins without
`permissions` can call them). They are served through the normal `host` array
and `host.call` paths:

### `host.screenshot`

Payload:

```json
{"html":"<html>...</html>","width":800,"height":600,"full_page":true,
 "type":"png|jpeg","quality":90,"wait_until":"load|networkidle","timeout_seconds":30}
```

`html` must be non-empty and at most 2 MiB. Calls the runtime `screenshot`
service with a timeout defaulting to 30 s (max 120 s), reads the generated
image, deletes the temporary file, and returns base64 bytes — never a local
path:

```json
{"data":"<base64>","mime":"image/png (or image/jpeg)","size":12345}
```

Errors (validation, missing service, backend failure) are returned as a
truncated `error` string. No screenshot service responds with
`screenshot service unavailable`.

### `host.api`

Payload:

```json
{"adapter":"onebotv11","bot_id":"12345","action":"set_group_ban",
 "params":{"group_id":1,"user_id":2,"duration":60}}
```

`adapter` and `bot_id` may be empty to use the same bot lookup as `host.reply`.
`action` is required and `params` defaults to `{}`. The host calls the bot's
`SendAPI(action, params, &out)` and returns the adapter API data JSON directly
as `result` (or `null` if the adapter returned no data). Adapter errors become
`error`.

### `host.runtimeInfo`

Payload is ignored. Returns non-sensitive runtime metadata:

```json
{"version":"wzai","uptime_seconds":123.4,"started_at":1700000000,
 "bots":[{"bot_id":"12345","adapter":"onebotv11","nickname":"Bot","online":true}],
 "plugins":[{"name":"echo","version":"1.0.0","external":true,"priority":100}],
 "plugin_count":1,"external_plugins":1,
 "adapters":["onebotv11"],"owners":["10001"],"admins":["20002"]}
```

## Bundles (multiple adapters in one library)

A single native library can expose multiple logical adapters that share one
Go runtime / dynamic library (for example 19 adapters compiled into one
`wzai-adapters.dll`). In `plugin.register` return `"kind": "bundle"` and an
`"adapters"` array instead of a single adapter:

```json
{
  "name": "wzai-adapters",
  "kind": "bundle",
  "version": "1.0.0",
  "description": "bundled adapters",
  "adapters": [
    {
      "name": "telegram",
      "version": "1.0.0",
      "description": "Telegram adapter",
      "permissions": ["network", "events", "send_message", "adapter"],
      "schema": {"instance_fields": []},
      "license": "MIT",
      "tags": ["im"]
    }
  ]
}
```

Each adapter name must be non-empty, contain no whitespace/control characters
or `/` `\`, and be unique within the bundle. Invalid declarations make
`plugin.register` fail with an error (the host does not crash). Bundle adapters
are always treated as adapters (`kind: "adapter"`); the top-level `kind` must be
`"bundle"` (or omitted when `adapters` is present, which is normalized to
`"bundle"`).

### Dispatch protocol

For any adapter-scoped host call (`plugin.setup`, `plugin.shutdown`,
`adapter.validate/start/stop/send/api/instances/poll`, `event.dispatch`, ...)
the host derives a logical adapter handle and invokes the bundle library's
single `bundle.dispatch` method instead of calling the original method
directly. Payload:

```json
{"adapter":"telegram","method":"adapter.start","payload":"{\"instances\":[]}"}
```

`payload` is the original payload as a string (empty string when there was no
payload). The bundle implements `bundle.dispatch` by decoding the envelope and
calling the named sub-adapter's `handleCall(method, payload)`, returning that
sub-adapter's **raw response envelope unchanged** (`{result, host, error}`).
The host then processes the envelope on the derived handle, so the `host` array
runs against that adapter's own `onCall` handler and permission grants. The
bundle's own exported `plugin_shutdown`/library-wide shutdown is only called
when the last derived adapter handle is unloaded.

### Host lifecycle and permissions

- Each declared adapter gets its own `PluginInfo`, schema, declared/granted
  permissions, host-call handler, permission-pending state and config. Granting
  or denying one adapter's sensitive permissions does not affect siblings.
- Bundle root handles are never registered as runtime plugins. Derived handles
  share a reference-counted native parent: skipping a disabled/pending/shadowed
  adapter releases only that derived handle; the underlying library is unloaded
  (and its host slot freed) once every derived handle has been unloaded. For Go
  c-shared libraries this remains a logical unload (no `FreeLibrary`/`dlclose`).
- Native calls from all derived adapters of one bundle are serialized by a
  shared lock; response envelope processing (including `host` callbacks) runs
  after the native call returns, so callbacks cannot deadlock the lock.
- `plugin.register` validation rejects duplicate/empty/illegal adapter names.
- Rescans (`ReloadExternalPlugins`, e.g. after granting a pending permission)
  reuse the already-loaded bundle library per path; already-registered adapters
  keep their existing definitions and newly-approved adapters are derived from
  the same shared parent.
- Permission observations, WebUI entries and logs use the adapter name as the
  key and the bundle library path as `path`.

## Plugin permissions

A plugin declares the capabilities it wants in `plugin.register` by adding a
`permissions` array to the returned JSON:

```json
{
  "name": "echo",
  "version": "1.0.0",
  "events": ["message"],
  "permissions": ["events", "send_message"]
}
```

Permission names:

| Permission | Kind | Meaning |
| --- | --- | --- |
| `events` | basic | receive `event.dispatch` |
| `send_message` | basic | `host.reply` / `host.send` |
| `log` | basic | `host.log` |
| `config` | basic | `host.getConfig` / `host.getPluginConfig` |
| `service` | basic | `host.getService` / `host.screenshot` |
| `adapter` | basic | adapter protocol (`adapter.*`, `adapter.emit`, `host.api`) |
| — | basic | `host.runtimeInfo` (no permission required) |
| `terminal` | **sensitive** | `host.exec` / `host.terminal` |
| `network` | **sensitive** | `host.http` / `host.network` |
| `filesystem` | **sensitive** | `host.readFile` / `host.writeFile` / `host.fs` |

Basic permissions are informational and keep legacy plugins working: a plugin
that omits `permissions` (or declares only basic ones) runs exactly as before,
but sensitive host methods are still **denied by default** at the host API
layer.

A plugin that declares a sensitive permission (`terminal`, `network`,
`filesystem`) is **not loaded and `plugin.setup` / `adapter.start` are not
called** until wzai has explicitly granted the permission. Startup logs list
the pending permissions (e.g. `pending_permissions: [terminal]`), and the
state is queryable via `ListPluginPermissionStates(cwd)`. The same applies to
external adapters: a pending adapter definition is registered but `Start`
fails before `adapter.start` is sent. Legacy plugins remain compatible.

### Grant / revoke (audit file)

Grants are persisted atomically in `data/plugin_permissions.json` under the
deployment directory (runtime cwd):

```json
{
  "version": 1,
  "plugins": {
    "echo": {
      "permissions": ["terminal", "network"],
      "approved_by": "admin",
      "approved_at": "2026-01-01T00:00:00Z",
      "updated_at": "2026-01-01T00:00:00Z",
      "history": [
        {
          "action": "grant",
          "permissions": ["terminal", "network"],
          "actor": "admin",
          "time": "2026-01-01T00:00:00Z"
        }
      ]
    }
  }
}
```

Go helpers for the CLI/WebUI (`wzai` package):

```go
ListPluginPermissionStates(cwd)              // pending / granted / denied / error / disabled
GrantPluginPermissions(cwd, name, perms, actor)
RevokePluginPermissions(cwd, name, perms, actor)
CheckPluginPermission(cwd, name, perm)
```

After granting, reload the plugin (`reloadExternalPlugin` / runtime
`reloadExternalPlugin` or restart); `Runtime.ReloadExternalPlugins()` rescans
pending entries without requiring a process restart where the host supports
it. A corrupt permission file fails closed: no sensitive permission is
treated as granted and grants/revokes return an error rather than overwriting
the broken audit file. Revoking a permission takes effect on the next reload /
start; already-granted handles keep their in-memory grant until reloaded.

## Sensitive host API protocol

All three capabilities are permission-checked on every path — batched `"host"`
arrays, the cgo trampoline, and the no-cgo `host.call` fallback. The
`host.call` fallback also rejects a slot that does not belong to the calling
handle, so one plugin cannot borrow another plugin's grants. Unauthorized
calls return `{"error":"permission denied: terminal|network|filesystem"}`
without executing anything.

### `host.exec` (permission `terminal`)

Payload is a JSON object (or a JSON string shorthand):

```json
{"command": "echo", "args": ["hi"], "cwd": ".", "timeout_ms": 2000}
```

Executed directly with `exec.CommandContext` (no shell, strict argument
array), cwd restricted to the plugin work directory, timeout capped at 60s
(default 10s), stdout/stderr capped at 64 KiB each (configurable via
`SandboxConfig`). Result:

```json
{"stdout": "hi\n", "stderr": "", "exit_code": 0, "truncated": false}
```

Timeouts return `timed_out: true` with `exit_code: -1`.

### `host.http` (permission `network`)

```json
{"method": "GET", "url": "https://example.com/", "headers": {"Accept": "*/*"},
 "body": "", "timeout_ms": 5000}
```

Only `http`/`https`; standard methods only; credentials in URL rejected;
timeout capped at 60s (default 10s); response body capped at 1 MiB. Private /
link-local / unspecified / multicast destinations are blocked by default
(SSRF mitigation); loopback is allowed by default for local integrations and
can be blocked with `BlockLoopback`. Both are configurable via
`pluginhost.SandboxConfig`. Result:

```json
{"status": 200, "headers": {"Content-Type": "text/plain"}, "body": "..."}
```

### `host.readFile` / `host.writeFile` / `host.fs` (permission `filesystem`)

The filesystem root is the plugin work directory
`data/plugins/<sanitized-plugin-name>` under the deployment directory. Paths
are relative to that root (or absolute paths inside it); `..` traversal and
symlink escapes are rejected. File size is capped at 4 MiB by default.

```json
// host.readFile
{"path": "notes.txt"}
// -> {"content": "hello", "size": 5}

// host.writeFile
{"path": "sub/notes.txt", "content": "hello"}
// or {"path": "bin.dat", "content_base64": "AAEC"}
// -> {"ok": true, "bytes": 5}

// host.fs
{"op": "read", "path": "notes.txt"}
{"op": "write", "path": "notes.txt", "content": "hello"}
```

## Security limitation

Permission checks are enforced at the wzai host API boundary and at plugin
load/start time. They are **not** an OS-level sandbox: a native plugin (C or
Go c-shared) loaded into the wzai process still runs in-process and can call
OS APIs directly without going through `host.*`. Only grant sensitive
permissions to plugins whose code you trust; use OS containers/users for hard
isolation.

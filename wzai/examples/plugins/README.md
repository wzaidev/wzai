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
`adapter.emit log`, and `adapter.stop` emitting `bot_disconnected`. It does not
spawn a real stdin reader thread: with `host_api_t.call_fn == 0` (no-cgo host)
the plugin has no synchronous host entry to call from a background thread; see
the comments in `adapter_stdin_c/adapter_stdin.c`.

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
| `service` | basic | `host.getService` |
| `adapter` | basic | adapter protocol (`adapter.*`, `adapter.emit`) |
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

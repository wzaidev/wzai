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

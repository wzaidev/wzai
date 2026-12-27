//go:build cgo

package pluginhost

/*
#include <stdlib.h>
#include <stdint.h>

// Go export implemented below.
extern char* wzai_go_host_call(uint64_t slot, char* method, char* payload);

static uintptr_t wzai_host_call_addr(void) {
	return (uintptr_t)&wzai_go_host_call;
}
*/
import "C"

func init() { hostBridgeInitCgo() }

func hostBridgeInitCgo() {
	// Hand native plugins a real callable pointer so cgo builds support
	// host_call_fn(slot, method, payload) from any thread. On no-cgo builds
	// callFn stays 0 and plugins use the host.call fallback instead.
	hostBridgeImpl = uintptr(C.wzai_host_call_addr())
}

//export wzai_go_host_call
func wzai_go_host_call(slot C.uint64_t, method *C.char, payload *C.char) *C.char {
	m := C.GoString(method)
	p := C.GoString(payload)
	res := hostCall(uint64(slot), m, p)
	if res == "" {
		return nil
	}
	return C.CString(res)
}

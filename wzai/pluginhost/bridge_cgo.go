//go:build cgo

package pluginhost

/*
#include <stdlib.h>
#include <stdint.h>

// Go export implemented below.
extern char* wzai_go_host_call(uint64_t slot, char* method, char* payload);
*/
import "C"

func init() { hostBridgeInitCgo() }

func hostBridgeInitCgo() {
	hostBridgeImpl = 0 // cgo exports are resolved by symbol name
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

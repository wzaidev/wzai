package main

/*
#include <stdint.h>
#include <stdlib.h>
typedef const char* (*host_call_fn)(unsigned long long slot, const char* method, const char* payload);
// fn 是宿主写入 C 结构体的函数指针地址（uintptr_t），不是 Go 堆对象指针，
// 它的生命周期由宿主/插件 ABI 负责管理。因此 Go 侧不应（也不能安全地）把它
// 还原成 unsafe.Pointer：uintptr 不携带 GC 可见的指针信息，一旦对象被回收，
// 还原出来的指针就是悬垂指针。
// 这里改为在 C 侧接收 uintptr_t 并在 C 语言内部完成“整数 -> 函数指针”的转换，
// Go 侧全程只有 Go 指针 -> uintptr 的单向转换，从而消除 vet 的
// "possible misuse of unsafe.Pointer" 告警。
static const char* do_call(uintptr_t fn, unsigned long long slot, const char* m, const char* p) {
	return ((host_call_fn)fn)(slot, m, p);
}
*/
import "C"

import "unsafe"

// callPtr performs an indirect call through the raw function pointer.
//
// 安全说明：fn 来自宿主 C 结构体字段 gHost.callFn（uintptr_t），并非 Go 堆对象
// 地址，所以不需要用 Go 变量去“保活”它；真正危险的是在 Go 侧执行
// unsafe.Pointer(uintptr) 这种还原操作。此处把 fn 作为整数原样交给 C，
// 由 C 完成函数指针还原，整个调用过程中不产生指向 Go 堆的悬垂指针。
func callPtr(fn, slot uintptr, method, payload string) string {
	m := C.CString(method)
	defer C.free(unsafe.Pointer(m))
	p := C.CString(payload)
	defer C.free(unsafe.Pointer(p))
	ret := C.do_call(C.uintptr_t(fn), C.ulonglong(slot), m, p)
	if ret == nil {
		return ""
	}
	return C.GoString(ret)
}

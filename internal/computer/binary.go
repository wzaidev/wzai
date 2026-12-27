// 本文件实现“拒绝往二进制文件里写文本”（对应 Hermes file_tools_write_guards.py:486-549）。
//
// 背景：往 PDF / SQLite / 图片 / 压缩包 / 可执行文件里“写文本”只会**破坏文件** ✗
// —— SQLite 尤其危险：把垃圾 WAL 放在活跃数据库旁边，下次打开数据库就损坏 ✗✗。
//
// 判定口径：**扩展名 + 文件头** 两条一起看 ✓ ——
//   - 扩展名命中清单 ⇒ 认为是二进制（但只对**已存在**的目标拒 ——
//     新建同名文件是允许的：也确实存在文本版 .db 之类的夹具 ✓）；
//   - 没有扩展名（或扩展名不在清单里）的**已存在**目标 ⇒ 看**文件头** ✓：
//     前 512 字节里有 NUL，或不可打印字节超过 30% ⇒ 判为二进制 ✓。
package computer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// binaryExtensions 是“按扩展名判定为二进制”的后缀。
var binaryExtensions = map[string]struct{}{
	// 文档 / 表格
	".pdf": {}, ".doc": {}, ".docx": {}, ".xls": {}, ".xlsx": {},
	".ppt": {}, ".pptx": {}, ".odt": {}, ".ods": {}, ".rtf": {},
	// 压缩包
	".zip": {}, ".gz": {}, ".tgz": {}, ".bz2": {}, ".xz": {},
	".7z": {}, ".rar": {}, ".tar": {}, ".jar": {}, ".war": {},
	// 图片 / 音视频
	".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {}, ".bmp": {}, ".ico": {},
	".webp": {}, ".tiff": {}, ".psd": {}, ".mp3": {}, ".wav": {}, ".flac": {},
	".ogg": {}, ".mp4": {}, ".avi": {}, ".mov": {}, ".mkv": {}, ".webm": {},
	// 数据库 / 数据文件
	".sqlite": {}, ".sqlite3": {}, ".db": {}, ".dat": {}, ".idx": {},
	// 可执行文件 / 编译产物
	".exe": {}, ".dll": {}, ".so": {}, ".dylib": {}, ".class": {},
	".wasm": {}, ".bin": {}, ".o": {}, ".a": {}, ".obj": {}, ".pyc": {}, ".pyd": {},
	// 字体
	".ttf": {}, ".otf": {}, ".woff": {}, ".woff2": {}, ".eot": {},
}

// sqliteSidecarSuffixes 是 SQLite 数据库的边车文件后缀。
var sqliteSidecarSuffixes = []string{"-wal", "-shm", "-journal"}

// binaryProbeBytes 是文件头探测的字节数。
const binaryProbeBytes = 512

// checkBinaryTarget 判断写入目标是不是二进制文件。
//
// 只对**已存在**的目标按扩展名 / 文件头判定（新建文件没有内容可判 ✓）。
// SQLite 边车文件例外：只要对应的数据库在，就一律拒（哪怕边车还不存在 ✗ ✓）。
func checkBinaryTarget(full string) error {
	base := filepath.Base(full)

	// SQLite 边车文件：按名字判定 —— 往活跃数据库旁边放垃圾 WAL 会损坏数据库。
	if isSQLiteSidecar(full) {
		return fmt.Errorf("拒绝写入二进制文件（%s）：这是 SQLite 数据库的边车文件，写入文本会损坏数据库", base)
	}

	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		// 目标不存在（新建）⇒ 没有内容可判，放行。
		return nil
	}

	// ① 扩展名命中清单。
	ext := strings.ToLower(filepath.Ext(full))
	if _, ok := binaryExtensions[ext]; ok {
		return fmt.Errorf("拒绝写入二进制文件（%s）：该扩展名属于二进制文件，写入文本会破坏文件", base)
	}

	// ② 文件头看着不是文本。
	head, readErr := readFileHead(full, binaryProbeBytes)
	if readErr == nil && looksBinary(head) {
		return fmt.Errorf("拒绝写入二进制文件（%s）：文件内容不是文本，写入文本会破坏文件", base)
	}
	return nil
}

// isSQLiteSidecar 判断目标是否是某个已存在 SQLite 数据库的边车文件。
//
// 边车名形如 "<db>.db-wal"：去掉边车后缀后仍然是一个存在的文件 ⇒ 判定为边车 ✓。
// 这样不会误伤普通名字里带 "-wal" 的文件 ✓。
func isSQLiteSidecar(full string) bool {
	lower := strings.ToLower(full)
	for _, suffix := range sqliteSidecarSuffixes {
		if !strings.HasSuffix(lower, suffix) {
			continue
		}
		dbPath := strings.TrimSuffix(lower, suffix)
		if info, err := os.Stat(dbPath); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// readFileHead 读取文件的前 n 个字节（文件更短就返回全部）。
func readFileHead(path string, n int) ([]byte, error) {
	handle, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = handle.Close() }()
	buf := make([]byte, n)
	read, err := handle.Read(buf)
	if read == 0 && err != nil {
		return nil, err
	}
	return buf[:read], nil
}

// looksBinary 判断一段内容是否像二进制。
//
// 判据：出现 NUL 字节 ⇒ 一定是二进制 ✓；
// 不可打印字节（控制字符 / DEL）占比超过 30% ⇒ 判为二进制 ✓
// （这是 file(1) 一类工具的经典启发式 ✓）。
func looksBinary(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	nonPrintable := 0
	for _, b := range data {
		if b == 0 {
			return true
		}
		if b < 0x09 || (b > 0x0d && b < 0x20) || b == 0x7f {
			nonPrintable++
		}
	}
	return nonPrintable*100/len(data) > 30
}

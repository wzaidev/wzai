// 本文件实现沙盒的「先读再写」保护（对应 Hermes tools/file_tools_write_guards.py:560-615
// 与 tools/file_tools_read_tracking.py:278-351）。
//
// 背景：write_file 之前是**无条件 truncate** —— 模型可以覆盖一个它**从没读过**的文件，
// 用户的配置、别人的代码会被无声抹掉，而且没有任何痕迹。
//
// 判定口径：
//   - 目标**不存在** → 允许（新建文件始终允许，不给正常使用添阻力）；
//   - 目标存在，且有基线（read_file 读过，或本沙盒自己写过）且内容**没漂移** → 允许；
//   - 目标存在，但**没有基线** → 拒绝（先读再写）；
//   - 目标存在，有基线但内容**漂移**（读之后被别人改过）→ 拒绝（基线漂移）。
//
// 「读过」按**内容指纹**判定，不看“读没读过”这种时间戳：
// 读完之后文件被别人改了，写的时候必须能发现 —— 所以基线里存了
// 内容 SHA-256 + 大小 + mtime，写入前逐项核对。
//
// 基线登记在**沙盒实例**维度：当前沙盒工具没有会话上下文可用
// （context 里没有会话键），因此“读过”以本沙盒工作目录为准。
package computer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// maxFileBaselines 是基线登记表的最大条目数（防止无限增长）。
const maxFileBaselines = 512

// fileBaseline 是某个文件在某次读取/写入后的内容指纹。
type fileBaseline struct {
	hash    string    // 内容 SHA-256
	size    int64     // 字节数
	modTime time.Time // 修改时间
	seq     uint64    // 登记序号（容量淘汰用）
}

// baselineStore 保存文件基线。
type baselineStore struct {
	mu    sync.Mutex
	items map[string]fileBaseline
	seq   uint64
}

// newBaselineStore 创建空的基线表。
func newBaselineStore() *baselineStore {
	return &baselineStore{items: make(map[string]fileBaseline)}
}

// get 取某个路径的基线。
func (s *baselineStore) get(path string) (fileBaseline, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[baselineKey(path)]
	return item, ok
}

// put 登记（或更新）某个路径的基线；超出容量时淘汰最旧的一条。
func (s *baselineStore) put(path string, item fileBaseline) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	item.seq = s.seq
	s.items[baselineKey(path)] = item
	for len(s.items) > maxFileBaselines {
		oldestPath := ""
		var oldestSeq uint64
		for key, value := range s.items {
			if oldestPath == "" || value.seq < oldestSeq {
				oldestPath, oldestSeq = key, value.seq
			}
		}
		if oldestPath == "" {
			return
		}
		delete(s.items, oldestPath)
	}
}

// baselineKey 归一化基线表的键（Windows 上路径不区分大小写）。
func baselineKey(path string) string {
	cleaned := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

// hashBytes 返回内容的 SHA-256 十六进制指纹。
func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// baselineOf 按内容与 stat 信息生成基线。
func baselineOf(data []byte, info os.FileInfo) fileBaseline {
	return fileBaseline{
		hash:    hashBytes(data),
		size:    info.Size(),
		modTime: info.ModTime(),
	}
}

// checkWriteBaseline 校验写入目标是否满足“先读再写”。
//
// info 必须是目标文件的当前 stat（由调用方保证是写之前的快照）。
func (s *Service) checkWriteBaseline(full string, info os.FileInfo) error {
	baseline, ok := s.baselines.get(full)
	if !ok {
		// 区分「从没读过」与「只读了一部分」✓ —— 两者的补救办法不一样 ✓✓：
		// 后者要**分段读完整个文件**（不是“再读一遍”就够 ✓ ✗）。
		if ranges, totalLines, truncatedLines, read := s.reads.coverageInfo(full); read {
			extra := ""
			if truncatedLines {
				extra = fmt.Sprintf("（该文件有超长行被截断，%s 行以上的内容无法完整读到）", "超出单行上限")
			}
			return fmt.Errorf("拒绝覆盖只读了一部分的已有文件（%s）：%s%s；"+
				"整篇覆盖前请先用 read_file 分段读完整个文件",
				filepath.Base(full), describeCoverage(ranges, totalLines), extra)
		}
		return fmt.Errorf("拒绝覆盖未读取过的已有文件（%s）：请先用 read_file 读一遍再写；"+
			"确实要新建请换一个文件名", filepath.Base(full))
	}
	// 快速路径：大小或 mtime 变了 → 基线漂移。
	if info.Size() != baseline.size || !info.ModTime().Equal(baseline.modTime) {
		return fmt.Errorf("拒绝写入：文件在读取之后被修改过（%s）：请重新 read_file 读一遍再写",
			filepath.Base(full))
	}
	// 兜底：同一时间戳粒度内的修改 mtime 看不出来，用内容指纹确认。
	data, err := os.ReadFile(full)
	if err != nil {
		return fmt.Errorf("拒绝写入：无法校验文件内容是否漂移（%s）: %w", filepath.Base(full), err)
	}
	if hashBytes(data) != baseline.hash {
		return fmt.Errorf("拒绝写入：文件内容在读取之后发生了变化（%s）：请重新 read_file 读一遍再写",
			filepath.Base(full))
	}
	return nil
}

// registerBaseline 按当前磁盘内容登记基线（读成功 / 写成功之后调用）。
//
// 超过单文件上限的文件不登记：基线核对要读回内容，不能留一个必然失败的基线。
func (s *Service) registerBaseline(full string) {
	info, err := os.Stat(full)
	if err != nil || info.IsDir() || info.Size() > maxToolFileBytes {
		return
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return
	}
	s.baselines.put(full, baselineOf(data, info))
}

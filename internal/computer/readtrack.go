// 本文件实现读取去重与分段读取记账（对应 Hermes tools/file_tools_read_tracking.py
// 与 tools/file_tools.py:501-531 的 _dedup_stub_or_block）。
//
// 目的**不是安全，是上下文体积** ✓：同一个文件被反复读时，
// 每次都把全文塞进模型的上下文 ⇒ token 成本爆炸 ✓。
// Hermes 的做法：文件没变时再读 ⇒ 只回一条**不含正文**的摘要 ✓。
//
// 去重粒度（照 Hermes 的口径 ✓）：
//   - Hermes 的键是 `(resolved_path, offset, limit)` ✓ —— 即“按文件 + 按区间”✓；
//   - 本包实现了 read_file 的 offset/limit ✓ ⇒ 键就是**路径 + 区间** ✓✓
//     （同一文件的两个不同区间**各自独立记账** ✓✓ —— 读了 0-100 再读 100-200
//     **不是重复** ✓，两个都能拿到全文 ✓）。
//
// 失效条件（照 Hermes 的口径 ✓）：
//   - **文件变了**（内容指纹不一致 ✓）⇒ 摘要失效，重新给全文 ✓；
//   - **连续读了 4 次以上**（Hermes 的 count < 4 ✓）⇒ 不再缓存摘要，每次都给全文 ✓；
//   - 连续回摘要到第 2 次 ⇒ **直接拒绝**（Hermes 的 hits >= 2 ⇒ BLOCKED ✓）。
//
// 另一件事：Hermes 的 read_coverage ✓ —— 分段读过的行区间要合并记账 ✓，
// 整篇都读过了才允许“整篇覆盖”（写入基线 ✓）✓。
//
// ⚠️ 与 Hermes 的一处**必要差异** ✓：Hermes 的记账是**按会话（task_id）**的 ✓，
// 所以“先前那次读取”一定在本会话里 ✓；本包没有会话上下文可用 ✓（沙盒工具是实例级的 ✓），
// 因此记账是**按沙盒实例**的 ✓ ⇒ 摘要里的话不能说“本次对话中先前的结果” ✓ ——
// 措辞按“先前已读过”来说 ✓，避免误导 ✓。
package computer

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// maxReadTrackerItems 是读取记账表的最大条目数（防止无限增长）。
const maxReadTrackerItems = 512

// dedupDecision 是重复读取的处理决定。
type dedupDecision int

const (
	// dedupServeFull：给全文（首次读、文件变了、连续读太多次）。
	dedupServeFull dedupDecision = iota
	// dedupServeSummary：文件没变且这个区间已经读过 ⇒ 只回摘要（不含正文）。
	dedupServeSummary
	// dedupBlock：连续重复读取且文件一直没变 ⇒ 拒绝（Hermes 同款升级）。
	dedupBlock
)

// readRegion 是一个读取区间（offset/limit ✓ —— 与 Hermes 的键一致 ✓）。
type readRegion struct {
	offset int
	limit  int
}

// key 返回区间的键（Hermes 的 (offset, limit) ✓）。
func (r readRegion) key() string {
	return fmt.Sprintf("%d:%d", r.offset, r.limit)
}

// regionState 是某个区间的去重状态。
type regionState struct {
	stubHits int // 连续回摘要的次数
	reads    int // 连续真实读取该区间的次数
}

// lineRange 是一个闭区间 [start, end]（行号 1 基 ✓）。
type lineRange struct {
	start int
	end   int
}

// fileState 是一个文件的读取记账。
type fileState struct {
	version    fileBaseline           // 最近一次真实读取时的内容指纹
	regions    map[string]regionState // 各区间的去重状态
	coverage   []lineRange            // 已读过的行区间（合并后 ✓）
	totalLines int                    // 最近一次读到的总行数 ✓
	// truncatedLines 表示这个文件有**超长行被截断** ✓ ——
	// 那样整篇就并没有被完整读到 ✓ ⇒ 不能给“整篇覆盖”背书 ✓✓
	// （Hermes 同款：带 truncated_lines 的页面不记 full_write_baseline ✓ ✓）。
	truncatedLines bool
}

// readTracker 保存各文件的读取记账。
type readTracker struct {
	mu    sync.Mutex
	items map[string]*fileState
	seq   uint64
	order map[string]uint64
}

// newReadTracker 创建空的读取记账表。
func newReadTracker() *readTracker {
	return &readTracker{items: make(map[string]*fileState), order: make(map[string]uint64)}
}

// sameVersion 判断两个内容指纹是否一致（内容哈希 + 大小 + mtime）。
func sameVersion(a, b fileBaseline) bool {
	return a.hash == b.hash && a.size == b.size && a.modTime.Equal(b.modTime)
}

// decide 决定这次读取怎么处理，并更新记账。
//
// region 是本次请求的区间 ✓ ⇒ **不同区间互不影响** ✓✓。
//
// 第二个返回值是连续回摘要的次数（0 表示这次给的是全文 ✓）✓。
func (t *readTracker) decide(path string, region readRegion, version fileBaseline) (dedupDecision, int) {
	t.mu.Lock()
	defer t.mu.Unlock()

	state, ok := t.items[path]
	if !ok {
		state = &fileState{version: version, regions: make(map[string]regionState)}
		t.put(path, state)
	}
	if !sameVersion(state.version, version) {
		// 文件变了 ⇒ 摘要失效，重新给全文（区间状态也一起重置 ✓）。
		state.version = version
		state.regions = make(map[string]regionState)
		state.coverage = nil
		t.put(path, state)
		return dedupServeFull, 0
	}
	entry, seen := state.regions[region.key()]
	if !seen {
		// 这个区间第一次读 ⇒ 给全文并记账 ✓
		// （Hermes 是在“成功读取之后”才记 dedup ✓ ✓ —— 所以第一次必然是全文 ✓）。
		entry = regionState{reads: 1}
		state.regions[region.key()] = entry
		t.put(path, state)
		return dedupServeFull, 0
	}
	if entry.reads >= 4 {
		// 连续读了 4 次以上：不再缓存摘要，每次都给全文（Hermes 的 count < 4 规则）。
		entry.reads++
		entry.stubHits = 0
		state.regions[region.key()] = entry
		t.put(path, state)
		return dedupServeFull, 0
	}
	// 文件没变 ⇒ 回摘要；连续回摘要到第 2 次则拒绝（Hermes 的 hits >= 2）。
	entry.stubHits++
	entry.reads++
	state.regions[region.key()] = entry
	t.put(path, state)
	if entry.stubHits >= 2 {
		return dedupBlock, entry.stubHits
	}
	return dedupServeSummary, entry.stubHits
}

// noteCoverage 记录本次真正读到的行区间，并返回“整篇是否都已读过”。
//
// Hermes 的 read_coverage ✓：分段读过的区间合并起来 ✓，
// 覆盖了整篇才允许“整篇覆盖”（写入基线 ✓）✓。
// 文件变了 ⇒ 覆盖记录作废 ✓（版本对不上就重来 ✓）。
func (t *readTracker) noteCoverage(path string, version fileBaseline, start, end, totalLines int,
	hasTruncatedLines bool) bool {
	if start > end || totalLines <= 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	state, ok := t.items[path]
	if !ok {
		state = &fileState{version: version, regions: make(map[string]regionState)}
		t.put(path, state)
	}
	if !sameVersion(state.version, version) {
		state.version = version
		state.regions = make(map[string]regionState)
		state.coverage = nil
		state.truncatedLines = false
	}
	if hasTruncatedLines {
		// 这一页有超长行被截断 ⇒ **不算读过** ✓（否则会误以为整篇都读过了 ✗✗）。
		state.truncatedLines = true
		t.put(path, state)
		return false
	}
	state.coverage = mergeLineRange(state.coverage, lineRange{start: start, end: end})
	state.totalLines = totalLines
	t.put(path, state)
	return coverageComplete(state.coverage, totalLines)
}

// coverageInfo 返回某个文件已覆盖的行区间、总行数，以及是否有超长行被截断。
//
// 没读过 ⇒ read=false ✓；读过但没覆盖全 ⇒ ranges 是已覆盖的区间 ✓
// （写前的提示要靠它告诉模型“还差多少”✓ ✓）。
func (t *readTracker) coverageInfo(path string) ([]lineRange, int, bool, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	state, ok := t.items[path]
	if !ok {
		return nil, 0, false, false
	}
	return state.coverage, state.totalLines, state.truncatedLines, true
}

// missingRanges 返回未被覆盖的行区间 ✓。
func missingRanges(ranges []lineRange, totalLines int) []lineRange {
	var missing []lineRange
	next := 1
	for _, item := range ranges {
		if item.start > next {
			missing = append(missing, lineRange{start: next, end: item.start - 1})
		}
		if item.end+1 > next {
			next = item.end + 1
		}
	}
	if next <= totalLines {
		missing = append(missing, lineRange{start: next, end: totalLines})
	}
	return missing
}

// describeRanges 把行区间列表描述成 "1-2000、3000-3500" 这样的字符串 ✓。
func describeRanges(ranges []lineRange) string {
	parts := make([]string, 0, len(ranges))
	for _, item := range ranges {
		if item.start == item.end {
			parts = append(parts, fmt.Sprintf("%d", item.start))
			continue
		}
		parts = append(parts, fmt.Sprintf("%d-%d", item.start, item.end))
	}
	return strings.Join(parts, "、")
}

// describeCoverage 把覆盖情况描述成人话 ✓ ——
// 模型要知道“已读到哪、还差多少”才能自己纠正 ✓✓（否则会反复重试同一段 ✗）。
func describeCoverage(ranges []lineRange, totalLines int) string {
	if totalLines <= 0 {
		return "只读了一部分"
	}
	if len(ranges) == 0 {
		return fmt.Sprintf("还没有完整读过任何一行（共 %d 行）", totalLines)
	}
	covered := describeRanges(ranges)
	missing := describeRanges(missingRanges(ranges, totalLines))
	if missing == "" {
		return fmt.Sprintf("已覆盖 %s（共 %d 行）", covered, totalLines)
	}
	return fmt.Sprintf("已覆盖 %s（共 %d 行），还差 %s", covered, totalLines, missing)
}

// mergeLineRange 把新区间并进已有区间列表（合并重叠与相邻的 ✓）。
func mergeLineRange(ranges []lineRange, added lineRange) []lineRange {
	merged := make([]lineRange, 0, len(ranges)+1)
	merged = append(merged, ranges...)
	merged = append(merged, added)
	sort.Slice(merged, func(i, j int) bool { return merged[i].start < merged[j].start })
	result := make([]lineRange, 0, len(merged))
	for _, item := range merged {
		if len(result) == 0 {
			result = append(result, item)
			continue
		}
		last := &result[len(result)-1]
		if item.start <= last.end+1 {
			if item.end > last.end {
				last.end = item.end
			}
			continue
		}
		result = append(result, item)
	}
	return result
}

// coverageComplete 判断区间是否已经覆盖了整篇 ✓（从第 1 行到最后一行 ✓）。
func coverageComplete(ranges []lineRange, totalLines int) bool {
	if len(ranges) == 0 {
		return false
	}
	return ranges[0].start <= 1 && ranges[0].end >= totalLines
}

// put 写入一条记账并做容量淘汰（超限时淘汰最旧的一条）。
func (t *readTracker) put(path string, state *fileState) {
	t.seq++
	t.order[path] = t.seq
	t.items[path] = state
	for len(t.items) > maxReadTrackerItems {
		oldestPath := ""
		var oldestSeq uint64
		for key, seq := range t.order {
			if oldestPath == "" || seq < oldestSeq {
				oldestPath, oldestSeq = key, seq
			}
		}
		if oldestPath == "" {
			return
		}
		delete(t.items, oldestPath)
		delete(t.order, oldestPath)
	}
}

// reset 清空记账。
func (t *readTracker) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.items = make(map[string]*fileState)
	t.order = make(map[string]uint64)
}

// readUnchangedSummary 是“文件没变”时的摘要。
//
// ⚠️ **摘要里绝不能塞正文** ✓ —— 那就白做了 ✓（上下文一点没省 ✗）。
// 这里只有状态、路径和一句提示 ✓ ✓（与 Hermes 的 stub 同形 ✓）。
func readUnchangedSummary(path string) map[string]any {
	return map[string]any{
		"status":  "unchanged",
		"message": "文件自上次读取以来没有变化，内容仍是当前版本；先前已读过它，请复用先前拿到的内容，不要重复读取。",
		"path":    path,
		"dedup":   true,
		// 明确告诉调用方：这次**没有**返回正文 ✓。
		"content_returned": false,
	}
}

// readRepeatedBlockedError 是连续重复读取同一文件时的拒绝信息
// （对应 Hermes 的 hits >= 2 ⇒ BLOCKED ✓）。
func readRepeatedBlockedError(path string, hits int) error {
	return fmt.Errorf("BLOCKED: 你已经对 %s 调用 read_file %d 次，文件始终没有变化。"+
		"停止对它重复调用 read_file —— 先前读到的内容仍然是当前版本，请直接用那些内容继续任务。",
		path, hits)
}

// ResetReadTracking 清空读取去重记账。
//
// 对应 Hermes 的“上下文压缩后重置去重代次”（reset_file_dedup ✓ —— 压缩后
// 第一次读仍然给全文，因为摘要可能已经把精确字节丢掉了 ✓）。
//
// 压缩之后模型可能已经**丢掉了先前读到的内容** ✓ ⇒ 这时必须重新给全文 ✓，
// 否则模型会去引用它已经看不到的内容 ✗ ✗。
//
// ⚠️ 本包**不知道**上下文压缩事件 ✗（压缩在 maisaka 层 ✓）⇒ 需要上层接线 ✓。
func (s *Service) ResetReadTracking() {
	s.reads.reset()
}

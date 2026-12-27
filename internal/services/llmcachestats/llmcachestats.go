package llmcachestats

// LLM prompt cache 统计的接口定义。
//
// 对应 Python 版 src/services/llm_cache_stats.py：
// Python 版实现了详细的 prompt cache 统计与诊断。
// Go 版定义统计结构与记录接口，具体实现由 app 层按需注入。

import (
	"sort"
	"sync"
)

// maxRecorderEntries 是统计表的最大条目数。
//
// 统计键里带 sessionID，而会话数没有上限 —— 不加限制的话，
// 一个长期运行的 bot 会让这张表无限增长（内存泄漏）。
// 超限时淘汰最早录入的条目。
const maxRecorderEntries = 2000

// Stat 是一次调用的 prompt cache 统计，对应 Python 版 LLMCacheStat。
type Stat struct {
	TaskName           string
	RequestType        string
	ModelName          string
	SessionID          string
	Calls              int
	CacheReportedCalls int
	PromptTokens       int
	CacheHitTokens     int
	CacheMissTokens    int
}

// Recorder 是统计记录器。
type Recorder struct {
	mu    sync.Mutex
	stats map[string]*Stat
	// order 记录录入顺序（用于淘汰最旧的条目）。
	order []string
}

// NewRecorder 创建记录器。
func NewRecorder() *Recorder {
	return &Recorder{stats: map[string]*Stat{}}
}

// Record 记录一次调用。
func (r *Recorder) Record(taskName, requestType, modelName, sessionID string, promptTokens, hitTokens, missTokens int, cacheReported bool) {
	key := taskName + "|" + requestType + "|" + modelName + "|" + sessionID
	r.mu.Lock()
	defer r.mu.Unlock()
	stat, ok := r.stats[key]
	if !ok {
		// 超过上限时淘汰最早录入的条目，避免表无限增长。
		for len(r.order) >= maxRecorderEntries {
			oldest := r.order[0]
			r.order = r.order[1:]
			delete(r.stats, oldest)
		}
		stat = &Stat{TaskName: taskName, RequestType: requestType, ModelName: modelName, SessionID: sessionID}
		r.stats[key] = stat
		r.order = append(r.order, key)
	}
	stat.Calls++
	if cacheReported {
		stat.CacheReportedCalls++
	}
	stat.PromptTokens += promptTokens
	stat.CacheHitTokens += hitTokens
	stat.CacheMissTokens += missTokens
}

// Snapshot 返回统计快照。
//
// 结果按（任务、请求类型、模型、会话）排序 ——
// map 的遍历顺序是随机的，不排序的话每次调用看到的顺序都不一样，
// 看板上的行会不停乱跳。
func (r *Recorder) Snapshot() []Stat {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Stat, 0, len(r.stats))
	for _, s := range r.stats {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.TaskName != b.TaskName {
			return a.TaskName < b.TaskName
		}
		if a.RequestType != b.RequestType {
			return a.RequestType < b.RequestType
		}
		if a.ModelName != b.ModelName {
			return a.ModelName < b.ModelName
		}
		return a.SessionID < b.SessionID
	})
	return out
}

// Reset 清空统计（仅供测试与重新初始化使用）。
func (r *Recorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats = map[string]*Stat{}
	r.order = nil
}

// Default 是默认记录器实例。
var Default = NewRecorder()

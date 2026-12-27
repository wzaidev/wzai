// Package serviceconfig is the mioku-service-config port: per-plugin JSON
// config files under <cwd>/config/<plugin>/<name>.json with defaults-merge
// and hot-reload via polling.
package serviceconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

type changeCallback func(data map[string]any)

// callbackEntry 为回调分配唯一 ID，避免用函数指针比较来退订（同一函数
// 字面量产生的不同闭包共享代码指针，按指针比较会误删其它订阅）。
type callbackEntry struct {
	id uint64
	fn changeCallback
}

type entry struct {
	plugin, name string
	path         string
	defaults     map[string]any
	data         map[string]any
	// contentHash 是磁盘文件最后一次成功加载时内容的摘要，用于识别
	// "内容真的变了"（fsnotify 会为一次写入送来多个事件）。
	contentHash string
	callbacks   []callbackEntry
}

// Service is the ConfigService equivalent.
type Service struct {
	mu       sync.Mutex
	dir      string
	entries  map[string]*entry // key: plugin/name
	stopCh   chan struct{}
	doneCh   chan struct{}
	startOne sync.Once
	closeOne sync.Once
	doneOne  sync.Once
	started  bool
	seq      uint64
	// lastErr 是最近一次热加载失败的原因。热加载失败必须能被上层看到，
	// 否则磁盘上的坏配置会被静默忽略。
	lastErr error
}

func New(cwd string) *Service {
	return &Service{
		dir:     filepath.Join(cwd, "config"),
		entries: map[string]*entry{},
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
}

// Start begins the hot-reload watcher. Repeated calls are no-ops so that
// only one watcher goroutine is ever running.
func (s *Service) Start() {
	s.startOne.Do(func() {
		s.mu.Lock()
		s.started = true
		s.mu.Unlock()
		go s.watchLoop()
	})
}

// Close stops the watcher. It is safe to call multiple times and safe to
// call without a preceding Start.
func (s *Service) Close() {
	s.closeOne.Do(func() { close(s.stopCh) })
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		s.doneOne.Do(func() { close(s.doneCh) })
		return
	}
	select {
	case <-s.doneCh:
	case <-time.After(3 * time.Second):
	}
}

func (s *Service) key(plugin, name string) string { return plugin + "/" + name }

// ConfigRef identifies one plugin config file.
type ConfigRef = [2]string

// ListConfigs returns every registered (plugin, name) pair, sorted. The webui
// uses it to build the config index instead of probing 404s.
func (s *Service) ListConfigs() []ConfigRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ConfigRef, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, ConfigRef{e.plugin, e.name})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

// validateID 拒绝可能逃出配置根目录的插件名/配置名。
func validateID(kind, v string) error {
	if v == "" {
		return fmt.Errorf("config %s name must not be empty", kind)
	}
	if v == "." || v == ".." || strings.Contains(v, "..") {
		return fmt.Errorf("config %s name %q is invalid", kind, v)
	}
	if strings.ContainsAny(v, `/\`) || strings.ContainsRune(v, os.PathSeparator) {
		return fmt.Errorf("config %s name %q must not contain path separators", kind, v)
	}
	if strings.ContainsAny(v, "\x00") {
		return fmt.Errorf("config %s name %q contains a NUL byte", kind, v)
	}
	return nil
}

func (s *Service) pathFor(plugin, name string) string {
	return filepath.Join(s.dir, plugin, name+".json")
}

// RegisterConfig merges defaults into the config file (top-level keys:
// existing values win, missing keys restored from defaults) and starts
// watching. Returns the effective config.
func (s *Service) RegisterConfig(plugin, name string, defaults map[string]any) (map[string]any, error) {
	if err := validateID("plugin", plugin); err != nil {
		return nil, err
	}
	if err := validateID("name", name); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	key := s.key(plugin, name)
	if e, ok := s.entries[key]; ok {
		return copyMap(e.data), nil
	}
	path := s.pathFor(plugin, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	merged := copyMap(defaults)
	raw, err := os.ReadFile(path)
	switch {
	case err == nil && len(strings.TrimSpace(string(raw))) > 0:
		var onDisk map[string]any
		if err := json.Unmarshal(raw, &onDisk); err != nil {
			// 磁盘上的配置损坏时必须报错，否则默认值会被悄悄写回覆盖用户数据。
			return nil, fmt.Errorf("config %s/%s contains invalid JSON: %w", plugin, name, err)
		}
		for k, v := range onDisk {
			merged[k] = v
		}
	case err != nil && !os.IsNotExist(err):
		return nil, err
	}
	// 磁盘上的值类型必须与默认值一致：类型不符的配置会让插件拿到错误
	// 类型（例如把布尔开关写成字符串），必须报错而不是照单全收。
	if err := validateTypes(defaults, merged); err != nil {
		return nil, fmt.Errorf("config %s/%s has invalid value types: %w", plugin, name, err)
	}
	e := &entry{plugin: plugin, name: name, path: path, defaults: copyMap(defaults), data: merged}
	// 先落盘再登记：写盘失败时不应留下一个"已注册"的半成品条目。
	if err := s.persistData(path, merged); err != nil {
		return nil, err
	}
	// 记录当前生效值的摘要，避免首次 fsnotify 事件被当成"用户改动"。
	e.contentHash = configHash(merged)
	s.entries[key] = e
	return copyMap(merged), nil
}

// GetConfig returns a copy of the effective config so that callers can never
// mutate the service's shared map while it is being reloaded.
func (s *Service) GetConfig(plugin, name string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[s.key(plugin, name)]; ok {
		return copyMap(e.data), true
	}
	return nil, false
}

// UpdateConfig applies updates, persists, and notifies callbacks.
func (s *Service) UpdateConfig(plugin, name string, updates map[string]any) error {
	s.mu.Lock()
	e, ok := s.entries[s.key(plugin, name)]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("config %s/%s not registered", plugin, name)
	}
	// 先在副本上合并，写盘成功后再切换内存状态，避免写盘失败时内存与磁盘不一致。
	next := copyMap(e.data)
	for k, v := range updates {
		next[k] = v
	}
	// 值类型必须与默认值一致：写进磁盘的类型错误配置会让后续的热加载
	// 整体失败，也会让插件拿到错误类型。
	if err := validateTypes(e.defaults, next); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("config %s/%s has invalid value types: %w", plugin, name, err)
	}
	if err := s.persistData(e.path, next); err != nil {
		s.mu.Unlock()
		return err
	}
	e.data = next
	// 记录写盘后的生效值摘要，避免监听器把这次自身写入再当成"外部改动"
	// 重复通知订阅者。
	e.contentHash = configHash(next)
	callbacks := append([]callbackEntry{}, e.callbacks...)
	data := copyMap(next)
	s.mu.Unlock()
	for _, cb := range callbacks {
		safeInvoke(cb.fn, data)
	}
	return nil
}

// configHash 计算配置"生效值"的摘要：先把 map 规范化成 JSON（键排序、
// 数字统一），再取哈希。这样只有真正影响配置的改动才会触发通知，
// 纯格式变化（缩进、键序）不会打扰订阅者。
func configHash(m map[string]any) string {
	raw, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// OnConfigChange subscribes to changes (hot reload + programmatic updates).
func (s *Service) OnConfigChange(plugin, name string, cb changeCallback) func() {
	if cb == nil {
		return func() {}
	}
	s.mu.Lock()
	e, ok := s.entries[s.key(plugin, name)]
	if !ok {
		s.mu.Unlock()
		return func() {}
	}
	s.seq++
	id := s.seq
	e.callbacks = append(e.callbacks, callbackEntry{id: id, fn: cb})
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			for i, c := range e.callbacks {
				if c.id == id {
					e.callbacks = append(e.callbacks[:i], e.callbacks[i+1:]...)
					return
				}
			}
		})
	}
}

// safeInvoke 隔离插件回调里的 panic，避免单个订阅者拖垮配置服务。
func safeInvoke(cb changeCallback, data map[string]any) {
	defer func() { _ = recover() }()
	cb(data)
}

// persistData 以"临时文件 + 原子改名"的方式写入 JSON，避免读到半截文件。
func (s *Service) persistData(path string, data map[string]any) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func (s *Service) watchLoop() {
	defer s.doneOne.Do(func() { close(s.doneCh) })

	// Use fsnotify for instant config reload instead of polling.
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		// fall back to polling if fsnotify fails (e.g. unsupported platform)
		s.watchLoopPoll()
		return
	}
	defer watcher.Close()

	// Watch the config root directory and all plugin subdirectories.
	configRoot := s.dir
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		s.watchLoopPoll()
		return
	}
	if err := watcher.Add(configRoot); err != nil {
		s.watchLoopPoll()
		return
	}
	s.addSubDirs(watcher, configRoot)

	// 兜底轮询：fsnotify 只监听已存在的目录，且原子改名写入在部分平台
	// 只产生 Rename 事件；周期性重扫可保证新目录与新配置也能热加载。
	backstop := time.NewTicker(time.Second)
	defer backstop.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-backstop.C:
			s.addSubDirs(watcher, configRoot)
			s.pollEntries()
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}
			// 原子写入用的临时文件会产生大量一次性事件，忽略以免状态表无限增长。
			if strings.Contains(filepath.Base(event.Name), ".tmp-") {
				continue
			}
			// 失败原因已经记在 LastError() 里，监听循环本身不中断。
			_ = s.reloadFile(event.Name)
		case _, ok := <-watcher.Errors:
			if !ok {
				return
			}
		}
	}
}

// addSubDirs 监听 config 根目录下新建的插件子目录。
func (s *Service) addSubDirs(watcher *fsnotify.Watcher, root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		_ = watcher.Add(filepath.Join(root, e.Name()))
	}
}

// pollEntries 重新读取所有已登记配置，用于 fsnotify 漏事件时的兜底。
func (s *Service) pollEntries() {
	s.mu.Lock()
	entries := make([]*entry, 0, len(s.entries))
	for _, e := range s.entries {
		entries = append(entries, e)
	}
	s.mu.Unlock()
	for _, e := range entries {
		// 失败原因已经记在 LastError() 里，轮询本身不中断。
		_ = s.reloadFile(e.path)
	}
}

// reloadFile reloads a single config file if its effective content changed.
//
// 失败时保留上一份有效配置并返回错误：磁盘上的坏配置既不能让运行中的
// 机器人回落到默认值（那等于静默重置配置），也不能被静默忽略。
func (s *Service) reloadFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// 原子改名写入时旧文件会短暂消失，这不是错误。
			return nil
		}
		return s.reportReloadError(fmt.Errorf("config: read %s: %w", path, err))
	}
	var fresh map[string]any
	if err := json.Unmarshal(raw, &fresh); err != nil {
		// 损坏的配置文件保持旧值，等用户修复后再次热加载。
		return s.reportReloadError(fmt.Errorf("config: %s contains invalid JSON: %w", path, err))
	}

	s.mu.Lock()
	var target *entry
	for _, e := range s.entries {
		if e.path == path {
			target = e
			break
		}
	}
	if target == nil {
		s.mu.Unlock()
		return nil
	}
	// 重新合并默认值：磁盘上删掉的键应回落到默认值，而不是残留旧值。
	next := copyMap(target.defaults)
	for k, v := range fresh {
		next[k] = v
	}
	// 类型必须与默认值一致：类型不符的配置会让插件拿到错误类型
	// （例如把布尔开关写成字符串），必须整体拒绝而不是半截生效。
	if err := validateTypes(target.defaults, next); err != nil {
		s.mu.Unlock()
		return s.reportReloadError(fmt.Errorf("config: %s has invalid value types: %w", path, err))
	}
	hash := configHash(next)
	if target.contentHash == hash {
		// 生效值没变（fsnotify 对一次写入会送来多个事件，或只是格式变化），
		// 不重复通知。
		s.lastErr = nil
		s.mu.Unlock()
		return nil
	}
	target.data = next
	target.contentHash = hash
	callbacks := append([]callbackEntry{}, target.callbacks...)
	data := copyMap(next)
	// 成功加载后清除上一次错误。
	s.lastErr = nil
	s.mu.Unlock()
	for _, cb := range callbacks {
		safeInvoke(cb.fn, data)
	}
	return nil
}

// reportReloadError 记录最近一次热加载失败的原因，并原样返回该错误。
func (s *Service) reportReloadError(err error) error {
	s.mu.Lock()
	s.lastErr = err
	s.mu.Unlock()
	return err
}

// LastError 返回最近一次热加载失败的原因。文件被修复后该错误会被清除。
func (s *Service) LastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

// validateTypes 校验 values 里的值类型是否与 defaults 一致。
//
// 只检查默认值里出现过的键：默认值没有给出类型信息（nil）时不做限制，
// 磁盘上新增的键也一律放行。嵌套对象会递归检查同名子键。
func validateTypes(defaults, values map[string]any) error {
	for key, want := range defaults {
		got, ok := values[key]
		if !ok {
			continue
		}
		if err := checkType(key, want, got); err != nil {
			return err
		}
	}
	return nil
}

// checkType 校验单个值的类型是否兼容；嵌套对象递归检查同名子键。
func checkType(path string, want, got any) error {
	wantKind, gotKind := jsonKind(want), jsonKind(got)
	if wantKind == "null" {
		// 默认值没有类型信息，什么类型都接受。
		return nil
	}
	if wantKind != gotKind {
		return fmt.Errorf("%s expects %s but got %s", path, wantKind, gotKind)
	}
	if wantKind != "object" {
		return nil
	}
	wantMap, okWant := want.(map[string]any)
	gotMap, okGot := got.(map[string]any)
	if !okWant || !okGot {
		return nil
	}
	for k, wv := range wantMap {
		gv, ok := gotMap[k]
		if !ok {
			continue
		}
		if err := checkType(path+"."+k, wv, gv); err != nil {
			return err
		}
	}
	return nil
}

// jsonKind 返回值在 JSON 里的类型名。
func jsonKind(v any) string {
	if v == nil {
		return "null"
	}
	switch reflect.TypeOf(v).Kind() {
	case reflect.Bool:
		return "bool"
	case reflect.String:
		return "string"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Map:
		return "object"
	case reflect.Slice, reflect.Array:
		return "array"
	default:
		return reflect.TypeOf(v).String()
	}
}

// watchLoopPoll is the fallback polling loop.
func (s *Service) watchLoopPoll() {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-tick.C:
		}
		s.pollEntries()
	}
}

// copyMap 深拷贝顶层 map 以及其中的嵌套 map/slice，避免调用方与服务共享
// 同一份可变数据而在热加载时产生数据竞争。
func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = copyValue(v)
	}
	return out
}

func copyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return copyMap(t)
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = copyValue(item)
		}
		return out
	default:
		return v
	}
}

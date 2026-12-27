// 本文件对应 Python 版 src/desktop_pet/service.py：
// 由主程序管理桌宠生命周期、状态查询与页面接口。
//
// Python 版通过独立窗口进程收发 JSON 指令；Go 版改为内嵌 HTTP 页面，
// 页面轮询 /desktop-pet/state 与 /desktop-pet/todos。

package desktoppet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/paths"
)

// PetMessage 是一条桌宠气泡消息。
type PetMessage struct {
	ID        string    `json:"id"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at"`
}

// Service 是桌宠服务。
type Service struct {
	cfg  config.DesktopPetConfig
	root string

	store *TodoStore
	hooks *HookBus

	mu       sync.Mutex
	started  bool
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	messages []PetMessage
	clock    func() time.Time
	loadErr  error
}

// New 创建桌宠服务，数据目录为 data/desktop_pet。
func New(cfg config.DesktopPetConfig) *Service {
	return NewWithRoot(cfg, filepath.Join(paths.Data("desktop_pet")))
}

// NewWithRoot 使用指定数据目录创建服务（便于测试与多实例隔离）。
func NewWithRoot(cfg config.DesktopPetConfig, root string) *Service {
	service := &Service{
		cfg:   cfg,
		root:  root,
		hooks: NewHookBus(),
		clock: time.Now,
	}
	store, err := NewTodoStore(filepath.Join(root, "todos.json"))
	if err != nil {
		service.loadErr = err
	} else {
		service.store = store
		store.SetClock(time.Now)
	}
	return service
}

// Root 返回数据目录。
func (s *Service) Root() string { return s.root }

// Todos 返回待办存储；加载失败时返回 nil。
func (s *Service) Todos() *TodoStore { return s.store }

// Hooks 返回事件总线。
func (s *Service) Hooks() *HookBus { return s.hooks }

// SetClock 替换服务时钟，便于测试。
func (s *Service) SetClock(clock func() time.Time) {
	if clock == nil {
		clock = time.Now
	}
	s.mu.Lock()
	s.clock = clock
	s.mu.Unlock()
	if s.store != nil {
		s.store.SetClock(clock)
	}
}

func (s *Service) now() time.Time {
	s.mu.Lock()
	clock := s.clock
	s.mu.Unlock()
	return clock()
}

// Enabled 返回配置是否启用桌宠。
func (s *Service) Enabled() bool { return s.cfg.Enabled }

// Start 启动桌宠服务与到期提醒扫描。
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	loadErr := s.loadErr
	s.mu.Unlock()
	if loadErr != nil {
		return loadErr
	}
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return fmt.Errorf("创建桌宠数据目录失败: %w", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.cancel = cancel
	s.started = true
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.store.StartReminderLoop(runCtx, 15*time.Second)
	}()
	s.hooks.Emit(runCtx, "ready", nil)
	return nil
}

// Stop 停止提醒扫描并发布 closed 事件。
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	cancel := s.cancel
	s.cancel = nil
	s.started = false
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	s.hooks.Emit(ctx, "closed", map[string]any{"reason": "stopped"})
	return nil
}

// State 返回桌宠状态快照。
func (s *Service) State() map[string]any {
	s.mu.Lock()
	started := s.started
	messages := append([]PetMessage(nil), s.messages...)
	s.mu.Unlock()

	todos := []Todo{}
	if s.store != nil {
		todos = s.store.List()
	}
	completed := 0
	for _, item := range todos {
		if item.Completed {
			completed++
		}
	}
	lastMessage := ""
	if len(messages) > 0 {
		lastMessage = messages[len(messages)-1].Text
	}
	return map[string]any{
		"enabled":         s.cfg.Enabled,
		"running":         started,
		"skin_id":         s.cfg.Skin,
		"always_on_top":   s.cfg.AlwaysOnTop,
		"width":           s.cfg.Width,
		"height":          s.cfg.Height,
		"opacity":         s.cfg.Opacity,
		"todo_count":      len(todos),
		"completed_count": completed,
		"message_count":   len(messages),
		"last_message":    lastMessage,
		"hooks":           s.hooks.Status(),
	}
}

// Say 让桌宠显示一条气泡消息。
func (s *Service) Say(text string) (PetMessage, error) {
	trimmed := strings.TrimSpace(text)
	if len([]rune(trimmed)) < 1 || len([]rune(trimmed)) > 2000 {
		return PetMessage{}, fmt.Errorf("桌宠消息必须为 1 至 2000 字")
	}
	id, err := randomID()
	if err != nil {
		return PetMessage{}, err
	}
	message := PetMessage{ID: id, Text: trimmed, CreatedAt: s.now()}
	s.mu.Lock()
	s.messages = append(s.messages, message)
	if len(s.messages) > 100 {
		s.messages = append([]PetMessage(nil), s.messages[len(s.messages)-100:]...)
	}
	s.mu.Unlock()
	s.hooks.Emit(context.Background(), "message", map[string]any{"text": trimmed})
	return message, nil
}

// Messages 返回最近的气泡消息。
func (s *Service) Messages() []PetMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]PetMessage, len(s.messages))
	copy(out, s.messages)
	return out
}

// Reminders 返回到期提醒通道。
func (s *Service) Reminders() <-chan Todo {
	if s.store == nil {
		ch := make(chan Todo)
		close(ch)
		return ch
	}
	return s.store.Reminders()
}

// RegisterTools 注册待办工具与 pet_message 工具。
func (s *Service) RegisterTools(reg contracts.ToolRegistry) error {
	if err := registerTodoTools(reg, s); err != nil {
		return err
	}
	return registerChatTools(reg, s)
}

// RegisterRoutes 注册桌宠页面与 JSON 接口。
//
//	GET    /desktop-pet          内嵌页面
//	GET    /desktop-pet/state    状态 JSON
//	GET    /desktop-pet/todos    待办列表
//	POST   /desktop-pet/todos    新增待办
//	PATCH  /desktop-pet/todos    完成/取消完成
//	DELETE /desktop-pet/todos    删除待办
func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.HandleFunc("/desktop-pet", s.handlePage)
	mux.HandleFunc("/desktop-pet/", s.handlePage)
	mux.HandleFunc("/desktop-pet/state", s.handleState)
	mux.HandleFunc("/desktop-pet/todos", s.handleTodos)
	mux.HandleFunc("/desktop-pet/messages", s.handleMessages)
}

func (s *Service) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "只支持 GET", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != "/desktop-pet" && r.URL.Path != "/desktop-pet/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(petPageHTML))
}

func (s *Service) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "只支持 GET", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, s.State())
}

func (s *Service) handleTodos(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		http.Error(w, "待办存储不可用", http.StatusInternalServerError)
		return
	}
	switch r.Method {
	case http.MethodGet:
		items := s.store.List()
		writeJSON(w, http.StatusOK, map[string]any{"todos": items, "total": len(items)})
	case http.MethodPost:
		var body struct {
			Text  string  `json:"text"`
			DueAt *string `json:"due_at,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "解析请求失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		var due *time.Time
		if body.DueAt != nil && strings.TrimSpace(*body.DueAt) != "" {
			parsed, err := time.Parse(time.RFC3339, *body.DueAt)
			if err != nil {
				http.Error(w, "due_at 必须为 RFC3339 时间", http.StatusBadRequest)
				return
			}
			due = &parsed
		}
		item, err := s.store.AddWithDue(body.Text, due)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.hooks.Emit(r.Context(), "todo_added", map[string]any{"id": item.ID, "text": item.Text})
		writeJSON(w, http.StatusCreated, item)
	case http.MethodPatch:
		var body struct {
			ID        string `json:"id"`
			Completed *bool  `json:"completed,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "解析请求失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		var item Todo
		var err error
		if body.Completed != nil && !*body.Completed {
			item, err = s.store.Uncomplete(body.ID)
		} else {
			item, err = s.store.Complete(body.ID)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		s.hooks.Emit(r.Context(), "todo_completed", map[string]any{"id": item.ID})
		writeJSON(w, http.StatusOK, item)
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if strings.TrimSpace(id) == "" {
			http.Error(w, "缺少 id 参数", http.StatusBadRequest)
			return
		}
		if err := s.store.Delete(id); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		s.hooks.Emit(r.Context(), "todo_deleted", map[string]any{"id": id})
		writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
	default:
		w.Header().Set("Allow", "GET, POST, PATCH, DELETE")
		http.Error(w, "不支持的方法", http.StatusMethodNotAllowed)
	}
}

func (s *Service) handleMessages(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"messages": s.Messages()})
	case http.MethodPost:
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "解析请求失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		message, err := s.Say(body.Text)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, message)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "不支持的方法", http.StatusMethodNotAllowed)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

package wzai

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/wzai/wzai/core"
)

// RestartMarker records why and where the bot restarted, so the first message
// after start can confirm "重启成功" in the originating chat (karin behaviour).
type RestartMarker struct {
	At        int64  `json:"at"`
	Reason    string `json:"reason,omitempty"`
	Adapter   string `json:"adapter,omitempty"`
	BotID     string `json:"bot_id,omitempty"`
	GroupID   string `json:"group_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	// ElapsedMs is filled on the next start.
	ElapsedMs int64 `json:"elapsed_ms,omitempty"`
}

func restartMarkerPath(cwd string) string {
	return filepath.Join(cwd, "data", "restart.json")
}

// WriteRestartMarker persists a restart notice before exiting.
func WriteRestartMarker(cwd string, m RestartMarker) error {
	m.At = time.Now().UnixMilli()
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := restartMarkerPath(cwd)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

// consumeRestartMarker reads and deletes the marker, returning nil when there
// is no recent one (older than 5 minutes is ignored).
func consumeRestartMarker(cwd string) *RestartMarker {
	path := restartMarkerPath(cwd)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	_ = os.Remove(path)
	var m RestartMarker
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	elapsed := time.Now().UnixMilli() - m.At
	if elapsed < 0 || elapsed > int64(5*time.Minute/time.Millisecond) {
		return nil
	}
	m.ElapsedMs = elapsed
	return &m
}

// notifyRestart confirms a restart in the chat that requested it, once a bot
// is online.
func (r *Runtime) notifyRestart(m *RestartMarker) {
	if m == nil {
		return
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var bot *core.Bot
		for _, b := range r.Bots() {
			if m.Adapter == "" || b.Adapter == m.Adapter {
				bot = b
				break
			}
		}
		if bot == nil {
			bot = r.FirstBot()
		}
		if bot != nil {
			text := "♻️ 重启成功（耗时 " + formatDuration(time.Duration(m.ElapsedMs)*time.Millisecond) + "）"
			var err error
			switch {
			case m.GroupID != "":
				_, err = bot.SendToGroup(m.GroupID, text)
			case m.UserID != "":
				_, err = bot.SendToUser(m.UserID, text)
			default:
				err = nil
			}
			if err == nil {
				return
			}
		}
		time.Sleep(2 * time.Second)
	}
}

// formatDuration renders a short human duration.
func formatDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(10 * time.Millisecond).String()
	}
	return d.Round(100 * time.Millisecond).String()
}

// RequestRestart marks the process for restart and signals the host app.
// The embedder decides whether to re-exec; `Options.OnRestart` receives the
// reason and location.
func (r *Runtime) RequestRestart(e *core.Event, reason string) error {
	m := RestartMarker{Reason: reason}
	if e != nil {
		m.Adapter = e.Adapter
		m.BotID = e.BotID
		m.GroupID = e.GroupID
		m.UserID = e.UserID
		m.MessageID = e.MessageID
	}
	if err := WriteRestartMarker(r.cwd, m); err != nil {
		return err
	}
	if r.onRestart != nil {
		go r.onRestart(reason)
	}
	return nil
}

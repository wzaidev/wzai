package webui

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/paths"
)

// logLinePattern 匹配日志文件中的行格式：
// 2026-01-01 12:00:00.000 [INFO] module: message
var logLinePattern = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?)\s+\[([A-Z]+)\]\s+([^:]+):\s?(.*)$`)

// registerLogRoutes 注册日志读取与 WebSocket 推送路由。
func registerLogRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/logs/recent", a.handleLogsRecent)
	g.GET("/ws/logs", a.handleLogsWS)
}

// WebUI 日志面板读取的日志文件名。
const (
	// logFileName 是当前使用的日志文件名。
	logFileName = "wzai.log"
	// legacyLogFileName 是旧的日志文件名（已弃用）。
	// 日志写入方（internal/common/logger）完成改名后即可移除该回退。
	legacyLogFileName = "maibot.log"
)

// logFilePath 返回实际存在的日志文件路径：
// 优先 wzai.log，其次回退到旧的 maibot.log（弃用兼容），都不存在时返回主文件名。
func logFilePath() string {
	dir := paths.Logs()
	primary := filepath.Join(dir, logFileName)
	if _, err := os.Stat(primary); err == nil {
		return primary
	}
	legacy := filepath.Join(dir, legacyLogFileName)
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return primary
}

// handleLogsRecent 读取日志文件末尾若干行。
func (a *api) handleLogsRecent(c *gin.Context) {
	limit := queryInt(c, "limit", 200, 1, 2000)
	path := logFilePath()

	lines, err := tailLines(path, limit)
	if err != nil {
		if os.IsNotExist(err) {
			c.JSON(http.StatusOK, gin.H{"entries": []any{}, "total": 0, "path": path})
			return
		}
		jsonError(c, http.StatusInternalServerError, "read_failed", "读取日志失败: "+err.Error())
		return
	}
	entries := make([]logger.Entry, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		entries = append(entries, parseLogLine(line))
	}
	c.JSON(http.StatusOK, gin.H{"entries": entries, "total": len(entries), "path": path})
}

// tailLines 读取文件末尾的若干行。
func tailLines(path string, limit int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// 逐行扫描对日志量很大的实例来说太慢，先按行数上限粗略定位。
	const maxScanBytes = 4 << 20
	offset := info.Size() - maxScanBytes
	if offset < 0 {
		offset = 0
	}
	if _, err := f.Seek(offset, 0); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	ring := make([]string, 0, limit)
	for scanner.Scan() {
		line := scanner.Text()
		if len(ring) == limit {
			copy(ring, ring[1:])
			ring[len(ring)-1] = line
			continue
		}
		ring = append(ring, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	// 若从文件中间开始，首行可能是半行，丢弃。
	if offset > 0 && len(ring) > 0 && !logLinePattern.MatchString(ring[0]) {
		ring = ring[1:]
	}
	return ring, nil
}

// parseLogLine 把一行文本解析为结构化日志条目。
func parseLogLine(line string) logger.Entry {
	if m := logLinePattern.FindStringSubmatch(line); m != nil {
		ts, err := time.ParseInLocation("2006-01-02 15:04:05.000", m[1], time.Local)
		if err != nil {
			ts, _ = time.ParseInLocation("2006-01-02 15:04:05", m[1], time.Local)
		}
		return logger.Entry{
			Time:    ts,
			Level:   strings.ToUpper(strings.TrimSpace(m[2])),
			Module:  strings.TrimSpace(m[3]),
			Message: m[4],
		}
	}
	return logger.Entry{Time: time.Now(), Level: "INFO", Module: "webui", Message: line}
}

// logUpgrader 是日志 WebSocket 升级器。
//
// CheckOrigin 校验浏览器发来的 Origin 是否与请求主机一致，
// 避免其它站点借用户浏览器发起跨站 WebSocket 劫持。
var logUpgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 4096,
	CheckOrigin:     checkWebSocketOrigin,
}

// checkWebSocketOrigin 校验 WebSocket 握手来源。
//
// 非浏览器客户端不发送 Origin 头，此时按“非跨站请求”处理；
// 带 Origin 的请求必须与当前 Host 同源。
func checkWebSocketOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return false
	}
	if parsed.Host == "" || r.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

// handleLogsWS 通过 WebSocket 实时推送日志（30 秒 ping 保活）。
func (a *api) handleLogsWS(c *gin.Context) {
	conn, err := logUpgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	// **先订阅，再补发历史** ——
	// 顺序反过来（先补历史、后订阅）会在两步之间留一个窗口：
	// 这段时间产生的日志**既不在历史里、也还没进订阅** ⇒ 凭空丢失。
	// 先订阅最坏只是接缝处可能重复一两行，而丢日志是不可接受的。
	ch := make(chan logger.Entry, 512)
	unsubscribe := logger.Subscribe(func(entry logger.Entry) {
		select {
		case ch <- entry:
		default:
			// 客户端过慢时丢弃，避免阻塞日志写入线程。
		}
	})
	defer unsubscribe()

	// 再发送最近日志，避免前端打开面板后空白。
	if lines, err := tailLines(logFilePath(), 100); err == nil {
		for _, line := range lines {
			if strings.TrimSpace(line) == "" {
				continue
			}
			if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				logger.Get("webui").Debugf("设置 WebSocket 写超时失败: %v", err)
				return
			}
			if err := conn.WriteJSON(parseLogLine(line)); err != nil {
				return
			}
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-done:
			return
		case entry := <-ch:
			if err := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
				logger.Get("webui").Debugf("设置 WebSocket 写超时失败: %v", err)
				return
			}
			data, marshalErr := json.Marshal(entry)
			if marshalErr != nil {
				continue
			}
			if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		case <-ping.C:
			if err := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
				logger.Get("webui").Debugf("设置 WebSocket 写超时失败: %v", err)
				return
			}
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

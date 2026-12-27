// Package logger 提供带模块别名、彩色终端输出与轮转文件输出的日志设施。
//
// 对应 Python 版 src/common/logger.py 的核心能力：
//   - 模块级 logger（按模块名着色）
//   - 同时写终端与 logs/ 下的轮转文件
//   - 支持运行期修改日志级别、广播到 WebSocket 订阅者
package logger

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/paths"
)

// Level 是日志级别。
type Level int

// 日志级别由低到高。
const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarning
	LevelError
	LevelCritical
)

// ParseLevel 解析配置中的级别字符串。
func ParseLevel(s string) Level {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "DEBUG":
		return LevelDebug
	case "INFO", "":
		return LevelInfo
	case "WARNING", "WARN":
		return LevelWarning
	case "ERROR":
		return LevelError
	case "CRITICAL", "FATAL":
		return LevelCritical
	default:
		return LevelInfo
	}
}

// String 返回级别名称。
func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarning:
		return "WARNING"
	case LevelError:
		return "ERROR"
	case LevelCritical:
		return "CRITICAL"
	default:
		return "INFO"
	}
}

const (
	colorReset  = "\x1b[0m"
	colorRed    = "\x1b[31m"
	colorGreen  = "\x1b[32m"
	colorYellow = "\x1b[33m"
	colorBlue   = "\x1b[34m"
	colorPurple = "\x1b[35m"
	colorCyan   = "\x1b[36m"
	colorGray   = "\x1b[90m"
)

// moduleAliases 把内部模块名映射成人类可读的短名。
var moduleAliases = map[string]string{
	"main":            "主程序",
	"config":          "配置",
	"database":        "数据库",
	"chat_manager":    "聊天管理",
	"chat_message":    "消息",
	"heartflow":       "心流",
	"maisaka.runtime": "Maisaka",
	"emoji":           "表情",
	"memory":          "记忆",
	"llm":             "模型",
	"webui":           "WebUI",
	"plugin":          "插件",
}

// Entry 是一条结构化日志。
type Entry struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Module  string    `json:"module"`
	Message string    `json:"message"`
}

// Subscriber 接收日志广播（WebSocket 推送等）。
type Subscriber func(Entry)

// LogFileName 是轮转日志的文件名。
//
// internal/webui 的"最近日志"读的就是这个文件，两边必须同名，
// 否则 WebUI 面板会读不到刚写出来的日志。
const LogFileName = "wzai.log"

// Options 控制日志初始化参数。
type Options struct {
	ConsoleLevel Level
	FileLevel    Level
	MaxBytes     int64
	BackupCount  int
	Color        bool
}

var (
	mu          sync.RWMutex
	consoleLvl            = LevelInfo
	fileLvl               = LevelInfo
	consoleOut  io.Writer = os.Stdout
	fileWriter  *rotatingWriter
	subscribers []Subscriber
	initialized bool
	colorOn     = true
)

// Initialize 初始化日志系统。重复调用只会更新级别。
func Initialize(opts Options) error {
	mu.Lock()
	defer mu.Unlock()

	consoleLvl = opts.ConsoleLevel
	fileLvl = opts.FileLevel
	colorOn = opts.Color
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = 5 * 1024 * 1024
	}
	if opts.BackupCount <= 0 {
		opts.BackupCount = 30
	}
	if fileWriter == nil {
		w, err := newRotatingWriter(filepath.Join(paths.Logs(), LogFileName), opts.MaxBytes, opts.BackupCount)
		if err != nil {
			return err
		}
		fileWriter = w
	}
	initialized = true
	return nil
}

// SetConsoleWriter 替换终端输出目标（测试或重定向用）。
func SetConsoleWriter(w io.Writer) {
	mu.Lock()
	defer mu.Unlock()
	consoleOut = w
}

// SetLevels 在运行期调整级别。
func SetLevels(console, file Level) {
	mu.Lock()
	defer mu.Unlock()
	consoleLvl = console
	fileLvl = file
}

// Subscribe 注册日志订阅者，返回取消函数。
func Subscribe(fn Subscriber) func() {
	mu.Lock()
	defer mu.Unlock()
	idx := len(subscribers)
	subscribers = append(subscribers, fn)
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if idx < len(subscribers) {
			subscribers[idx] = nil
		}
	}
}

// Flush 刷新文件缓冲。
func Flush() {
	mu.Lock()
	defer mu.Unlock()
	if fileWriter != nil {
		_ = fileWriter.Flush()
	}
}

// Shutdown 关闭日志系统。
func Shutdown() {
	mu.Lock()
	defer mu.Unlock()
	if fileWriter != nil {
		_ = fileWriter.Close()
		fileWriter = nil
	}
	initialized = false
}

// Logger 是带模块名的日志器。
type Logger struct {
	module string
}

// Get 返回指定模块的日志器。
func Get(module string) *Logger { return &Logger{module: module} }

// Debug 记录调试日志。
func (l *Logger) Debug(args ...any) { l.log(LevelDebug, fmt.Sprint(args...)) }

// Debugf 记录格式化调试日志。
func (l *Logger) Debugf(format string, args ...any) { l.log(LevelDebug, fmt.Sprintf(format, args...)) }

// Info 记录信息日志。
func (l *Logger) Info(args ...any) { l.log(LevelInfo, fmt.Sprint(args...)) }

// Infof 记录格式化信息日志。
func (l *Logger) Infof(format string, args ...any) { l.log(LevelInfo, fmt.Sprintf(format, args...)) }

// Warn 记录警告日志。
func (l *Logger) Warn(args ...any) { l.log(LevelWarning, fmt.Sprint(args...)) }

// Warnf 记录格式化警告日志。
func (l *Logger) Warnf(format string, args ...any) { l.log(LevelWarning, fmt.Sprintf(format, args...)) }

// Error 记录错误日志。
func (l *Logger) Error(args ...any) { l.log(LevelError, fmt.Sprint(args...)) }

// Errorf 记录格式化错误日志。
func (l *Logger) Errorf(format string, args ...any) { l.log(LevelError, fmt.Sprintf(format, args...)) }

// Critical 记录严重错误日志。
func (l *Logger) Critical(args ...any) { l.log(LevelCritical, fmt.Sprint(args...)) }

// Criticalf 记录格式化严重错误日志。
func (l *Logger) Criticalf(format string, args ...any) {
	l.log(LevelCritical, fmt.Sprintf(format, args...))
}

// Module 返回模块名。
func (l *Logger) Module() string { return l.module }

func (l *Logger) log(level Level, msg string) {
	entry := Entry{Time: time.Now(), Level: level.String(), Module: l.module, Message: msg}

	mu.Lock()
	cOut := consoleOut
	cLvl := consoleLvl
	fLvl := fileLvl
	fw := fileWriter
	useColor := colorOn
	subs := make([]Subscriber, 0, len(subscribers))
	for _, s := range subscribers {
		if s != nil {
			subs = append(subs, s)
		}
	}
	mu.Unlock()

	if level >= cLvl && cOut != nil {
		line := formatConsole(entry, useColor)
		_, _ = io.WriteString(cOut, line)
	}
	if level >= fLvl && fw != nil {
		line := fmt.Sprintf("%s [%s] %s: %s\n",
			entry.Time.Format("2006-01-02 15:04:05.000"), entry.Level, entry.Module, entry.Message)
		fw.WriteString(line)
	}
	for _, s := range subs {
		s(entry)
	}
}

func formatConsole(e Entry, useColor bool) string {
	name := e.Module
	if alias, ok := moduleAliases[e.Module]; ok {
		name = alias
	}
	var lvlColor string
	switch e.Level {
	case "DEBUG":
		lvlColor = colorGray
	case "INFO":
		lvlColor = colorGreen
	case "WARNING":
		lvlColor = colorYellow
	case "ERROR":
		lvlColor = colorRed
	case "CRITICAL":
		lvlColor = colorPurple
	}
	if !useColor {
		return fmt.Sprintf("%s [%s] %s: %s\n", e.Time.Format("15:04:05"), e.Level, name, e.Message)
	}
	return fmt.Sprintf("%s%s%s [%s%s%s] %s%s%s: %s\n",
		colorGray, e.Time.Format("15:04:05"), colorReset,
		lvlColor, e.Level, colorReset,
		colorCyan, name, colorReset,
		e.Message)
}

// EntryJSON 把日志条目编码为 WebUI 需要的 JSON 行。
func EntryJSON(e Entry) string {
	b, err := json.Marshal(e)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// SnapshotModules 返回已知模块别名，供 WebUI 展示。
func SnapshotModules() []string {
	out := make([]string, 0, len(moduleAliases))
	for k := range moduleAliases {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

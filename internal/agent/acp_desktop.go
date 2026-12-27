package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 的 connect_desktop 增量：
// 读取 dsh Desktop 本机桥接文件、校验协议版本/地址/令牌，并经 TCP 完成
// 令牌握手后接管为 ACP 字节流传输（不托管桌面进程）。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// DesktopManifestData 是 dsh Desktop 桥接文件的已校验内容。
type DesktopManifestData struct {
	Version int
	Host    string
	Port    int
	Token   string
}

// formatManifestValue 近似 Python str(value)，用于错误消息。
func formatManifestValue(value any, present bool) string {
	if !present || value == nil {
		return "None"
	}
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		if v {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(v)
	}
}

// LoadDesktopManifest 读取并校验 dsh Desktop 桥接文件。
func LoadDesktopManifest(manifestPath string) (DesktopManifestData, error) {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DesktopManifestData{}, fmt.Errorf(
				"未找到 dsh Desktop 桥接文件：%s；请先在 Desktop 安装并启用 dsh-maibot-bridge 插件。", manifestPath)
		}
		return DesktopManifestData{}, fmt.Errorf("无法读取 dsh Desktop 桥接文件：%s", manifestPath)
	}
	var parsed any
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return DesktopManifestData{}, fmt.Errorf("无法读取 dsh Desktop 桥接文件：%s", manifestPath)
	}
	manifest, ok := parsed.(map[string]any)
	if !ok {
		return DesktopManifestData{}, fmt.Errorf("dsh Desktop 桥接文件格式无效：%s", manifestPath)
	}
	versionValue, hasVersion := manifest["version"]
	versionOK := false
	if num, ok := versionValue.(json.Number); ok {
		if i, err := num.Int64(); err == nil && i == 1 {
			versionOK = true
		} else if f, err := num.Float64(); err == nil && f == 1 {
			versionOK = true
		}
	}
	if !versionOK {
		return DesktopManifestData{}, fmt.Errorf("不支持的 dsh Desktop 桥接协议版本：%s",
			formatManifestValue(versionValue, hasVersion))
	}
	host, _ := manifest["host"].(string)
	portValue := manifest["port"]
	port := 0
	portOK := false
	if num, ok := portValue.(json.Number); ok {
		if i, err := num.Int64(); err == nil {
			port = int(i)
			portOK = true
		}
	}
	if host != "127.0.0.1" || !portOK || port < 1 || port > 65535 {
		return DesktopManifestData{}, fmt.Errorf("dsh Desktop 桥接地址必须是本机端口：%s", manifestPath)
	}
	token, _ := manifest["token"].(string)
	if token == "" {
		return DesktopManifestData{}, fmt.Errorf("dsh Desktop 桥接文件缺少令牌：%s", manifestPath)
	}
	return DesktopManifestData{Version: 1, Host: host, Port: port, Token: token}, nil
}

// desktopConnTransport 包装已完成令牌握手的 TCP 连接。
type desktopConnTransport struct {
	conn net.Conn
}

func (t *desktopConnTransport) Read(p []byte) (int, error)  { return t.conn.Read(p) }
func (t *desktopConnTransport) Write(p []byte) (int, error) { return t.conn.Write(p) }
func (t *desktopConnTransport) Close() error                { return t.conn.Close() }

// ConnectDesktopTransport 连接并鉴权 dsh Desktop 本机桥接端口。
func ConnectDesktopTransport(ctx context.Context, manifestPath string, timeout time.Duration) (Transport, error) {
	manifest, err := LoadDesktopManifest(manifestPath)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	addr := net.JoinHostPort(manifest.Host, strconv.Itoa(manifest.Port))
	dialer := &net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf(
			"无法连接 dsh Desktop 桥接端口 %s:%d，请确认 Desktop 已启动并启用 dsh-maibot-bridge 插件。",
			manifest.Host, manifest.Port)
	}
	cleanup := func() {
		_ = conn.Close()
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		cleanup()
		return nil, fmt.Errorf("设置 dsh Desktop 桥接超时失败: %w", err)
	}
	authLine := marshalCompactJSON(map[string]any{"token": manifest.Token}) + "\n"
	if _, err := io.WriteString(conn, authLine); err != nil {
		cleanup()
		return nil, fmt.Errorf("连接 dsh Desktop 桥接端口 %s:%d 时握手失败: %w", manifest.Host, manifest.Port, err)
	}
	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := reader.ReadBytes('\n')
	if len(bytes.TrimSpace(line)) == 0 {
		cleanup()
		if err == nil || errors.Is(err, io.EOF) {
			return nil, errors.New("dsh Desktop 桥接拒绝了连接，请重启 Desktop 后重试。")
		}
		return nil, fmt.Errorf("连接 dsh Desktop 桥接端口 %s:%d 时握手失败: %w", manifest.Host, manifest.Port, err)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		cleanup()
		return nil, fmt.Errorf("连接 dsh Desktop 桥接端口 %s:%d 时握手失败: %w", manifest.Host, manifest.Port, err)
	}
	var reply any
	replyDec := json.NewDecoder(strings.NewReader(string(line)))
	replyDec.UseNumber()
	if err := replyDec.Decode(&reply); err != nil {
		cleanup()
		return nil, fmt.Errorf("解析 dsh Desktop 桥接鉴权响应失败: %w", err)
	}
	replyMap, isMap := reply.(map[string]any)
	if !isMap {
		cleanup()
		return nil, errors.New("dsh Desktop 桥接鉴权失败：未知错误")
	}
	authenticated, _ := replyMap["authenticated"].(bool)
	okFlag, _ := replyMap["ok"].(bool)
	if !authenticated && !okFlag {
		errMsg := "未知错误"
		if value, exists := replyMap["error"]; exists && value != nil {
			errMsg = formatManifestValue(value, true)
		}
		cleanup()
		return nil, fmt.Errorf("dsh Desktop 桥接鉴权失败：%s", errMsg)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		cleanup()
		return nil, fmt.Errorf("清除 dsh Desktop 桥接超时失败: %w", err)
	}
	// 握手期间 bufio.Reader 可能已预读协议数据；若存在需交还给连接读取方。
	if reader.Buffered() > 0 {
		return &bufferedDesktopTransport{conn: conn, reader: reader}, nil
	}
	return &desktopConnTransport{conn: conn}, nil
}

type bufferedDesktopTransport struct {
	conn   net.Conn
	reader *bufio.Reader
}

func (t *bufferedDesktopTransport) Read(p []byte) (int, error)  { return t.reader.Read(p) }
func (t *bufferedDesktopTransport) Write(p []byte) (int, error) { return t.conn.Write(p) }
func (t *bufferedDesktopTransport) Close() error                { return t.conn.Close() }

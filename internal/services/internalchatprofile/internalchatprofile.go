// Package internalchatprofile 管理内部聊天的共享主人昵称。
//
// 对应 Python 版 src/services/internal_chat_profile.py：
//   - get_internal_chat_user_name
//   - set_internal_chat_user_name
package internalchatprofile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/paths"
)

// DefaultUserName 是默认昵称。
const DefaultUserName = "人类"

var (
	mu   sync.Mutex
	once sync.Once
	path string
)

// profilePath 返回昵称文件路径。
func profilePath() string {
	once.Do(func() {
		path = filepath.Join(paths.Data(), "internal_chat_profile.json")
	})
	return path
}

// GetUserName 获取昵称，对应 Python 版 get_internal_chat_user_name。
func GetUserName(initialName string) (string, error) {
	mu.Lock()
	defer mu.Unlock()
	p := profilePath()
	data, err := os.ReadFile(p)
	if err == nil {
		var profile struct {
			UserName string `json:"user_name"`
		}
		if err := json.Unmarshal(data, &profile); err != nil {
			return "", fmt.Errorf("内部聊天昵称必须是字符串: %w", err)
		}
		return validateName(profile.UserName)
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	if initialName != "" {
		// 注意：这里**不能**调用 SetUserName ——
		// GetUserName 已经持有 mu，而 sync.Mutex 不可重入，
		// 那样会直接死锁（进程永久挂起）。
		return writeUserNameLocked(initialName)
	}
	return DefaultUserName, nil
}

// SetUserName 保存昵称，对应 Python 版 set_internal_chat_user_name。
func SetUserName(name string) (string, error) {
	normalized, err := validateName(name)
	if err != nil {
		return "", err
	}
	mu.Lock()
	defer mu.Unlock()
	return writeUserNameLocked(normalized)
}

// writeUserNameLocked 在**已持有 mu** 的前提下写昵称文件。
//
// 调用方负责加锁 —— 拆成独立函数是为了让 GetUserName 在已持锁时
// 复用同一段写文件逻辑，而不会二次加锁造成死锁。
func writeUserNameLocked(name string) (string, error) {
	normalized, err := validateName(name)
	if err != nil {
		return "", err
	}
	p := profilePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	profile := map[string]string{"user_name": normalized}
	data, err := json.Marshal(profile)
	if err != nil {
		return "", err
	}
	// 原子写入。
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, p); err != nil {
		return "", err
	}
	return normalized, nil
}

// setProfilePathForTest 仅供测试替换昵称文件路径。
func setProfilePathForTest(p string) {
	mu.Lock()
	defer mu.Unlock()
	// 消耗掉 once，避免 profilePath 再把路径覆盖回默认位置。
	once.Do(func() {})
	path = p
}

// validateName 校验昵称长度。
func validateName(name string) (string, error) {
	normalized := trimSpace(name)
	runeCount := len([]rune(normalized))
	if runeCount < 1 || runeCount > 64 {
		return "", fmt.Errorf("内部聊天昵称长度必须为 1～64 个字符")
	}
	return normalized, nil
}

// trimSpace 去除首尾空白。
//
// 用 strings.TrimSpace 而不是手写循环：手写版本只认 ASCII 空白，
// 全角空格（U+3000）、不换行空格（U+00A0）这些 Unicode 空白会留在昵称里。
func trimSpace(s string) string {
	return strings.TrimSpace(s)
}

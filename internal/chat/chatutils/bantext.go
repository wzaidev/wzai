package chatutils

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/maibot/maibot/internal/config"
)

// BanFilter 是消息过滤词/正则检查器。
//
// 对应 Python：src/common/utils/utils_message.py 的 MessageUtils.check_ban_words
// 与 check_ban_regex。Python 版直接读取 global_config.message_receive；
// Go 版把配置显式传入，便于热重载与测试。
type BanFilter struct {
	Words   []string
	Regexes []*regexp.Regexp
}

// NewBanFilter 根据配置构建过滤器。
func NewBanFilter(cfg config.MessageReceiveConfig) (*BanFilter, error) {
	f := &BanFilter{Words: append([]string(nil), cfg.BanWords...)}
	for _, pattern := range cfg.BanMsgsRegex {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("编译消息过滤正则 %q 失败: %w", pattern, err)
		}
		f.Regexes = append(f.Regexes, re)
	}
	return f, nil
}

// CheckBanWords 检查文本是否包含过滤词，返回命中的词。
//
// 对应 Python：check_ban_words。空文本直接放行。
func (f *BanFilter) CheckBanWords(text string) (bool, string) {
	if f == nil || text == "" {
		return false, ""
	}
	for _, word := range f.Words {
		if word != "" && strings.Contains(text, word) {
			return true, word
		}
	}
	return false, ""
}

// CheckBanRegex 检查文本是否匹配过滤正则，返回命中的表达式。
//
// 对应 Python：check_ban_regex。空文本直接放行。
func (f *BanFilter) CheckBanRegex(text string) (bool, string) {
	if f == nil || text == "" {
		return false, ""
	}
	for _, re := range f.Regexes {
		if re.MatchString(text) {
			return true, re.String()
		}
	}
	return false, ""
}

// Check 依次执行过滤词与正则检查，返回是否被过滤、命中项与类型。
func (f *BanFilter) Check(text string) (banned bool, hit string, kind string) {
	if banned, hit = f.CheckBanWords(text); banned {
		return true, hit, "word"
	}
	if banned, hit = f.CheckBanRegex(text); banned {
		return true, hit, "regex"
	}
	return false, "", ""
}

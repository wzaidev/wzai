package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 中的 stderr 清洗逻辑：
// 长度截断、主目录折叠与基础凭据脱敏。

import (
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxStderrLineChars       = 4096
	oversizedStderrNotice    = "… [truncated]"
	stderrSecretKeyAlt       = `x-api-key|api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|client[_-]?secret|secret|password|passwd|token`
	stderrAuthHeaderPattern  = `(?i)(?P<prefix>\bauthorization\s*[:=]\s*)(?P<scheme>[A-Za-z][A-Za-z0-9._-]{0,31}[ \t]+)?(?P<val>[^\s"',;}\])]+)`
	stderrBearerPattern      = `(?i)\bBearer\s+[A-Za-z0-9._\-+=/]+`
	stderrURLPattern         = `(?i)https?://[^\s]+`
	stderrSecretTokenPattern = `\b(sk-[A-Za-z0-9][A-Za-z0-9_-]{7,}|ghp_[A-Za-z0-9]+|xox[a-zA-Z]-[A-Za-z0-9-]+)\b`
)

var (
	reStderrURL         = regexp.MustCompile(stderrURLPattern)
	reStderrBearer      = regexp.MustCompile(stderrBearerPattern)
	reStderrAuthHeader  = regexp.MustCompile(stderrAuthHeaderPattern)
	reStderrSecretToken = regexp.MustCompile(stderrSecretTokenPattern)

	// (?i)((?:\\")?(?:authorization|ALT)(?:\\")?\s*[:=]\s*\\")((?:\\\\|\\[^"\\]|[^"\\])*)(\\"|"|$)
	reStderrEscapedD = regexp.MustCompile(
		`(?i)(?P<prefix>(\\")?(authorization|` + stderrSecretKeyAlt + `)(\\")?\s*[:=]\s*\\")` +
			`(?P<body>(\\\\|\\[^"\\]|[^"\\])*)(?P<delim>\\"|"|$)`)
	// (?i)("?(?:authorization|ALT)"?\s*[:=]\s*")((?:\\.|[^"\\])*)(?:"|$)
	reStderrQuotedD = regexp.MustCompile(
		`(?i)(?P<prefix>"?(authorization|` + stderrSecretKeyAlt + `)"?\s*[:=]\s*")(?P<body>(\\.|[^"\\])*)(?:"|$)`)
	// (?i)('?(?:authorization|ALT)'?\s*[:=]\s*')((?:\\.|[^'\\])*)(?:'|$)
	reStderrQuotedS = regexp.MustCompile(
		`(?i)(?P<prefix>'?(authorization|` + stderrSecretKeyAlt + `)'?\s*[:=]\s*')(?P<body>(\\.|[^'\\])*)(?:'|$)`)
	// (?i)(["']?(?:ALT)["']?\s*[:=]\s*)([^\s"',;}{&]+)
	reStderrUnquoted = regexp.MustCompile(
		`(?i)(?P<prefix>["']?(?:` + stderrSecretKeyAlt + `)["']?\s*[:=]\s*)(?P<body>[^\s"',;}{&]+)`)
)

var stderrSensitiveQueryKeys = map[string]struct{}{
	"token":         {},
	"access_token":  {},
	"refresh_token": {},
	"auth_token":    {},
	"api_key":       {},
	"apikey":        {},
	"key":           {},
	"secret":        {},
	"client_secret": {},
	"password":      {},
	"passwd":        {},
	"auth":          {},
	"sig":           {},
	"signature":     {},
}

// redactStderrURL 对齐 Python 版 _redact_stderr_url：
// 配对 URL / Google 登录 URL 整体替换；否则折叠 userinfo 并脱敏敏感查询参数。
func redactStderrURL(raw string) string {
	lowered := strings.ToLower(raw)
	if strings.Contains(lowered, "/pair#") {
		return "[pairing-url]"
	}
	if strings.HasPrefix(lowered, "https://accounts.google.com") ||
		strings.HasPrefix(lowered, "http://accounts.google.com") {
		return "[sign-in-url]"
	}
	if !strings.Contains(raw, "?") && !strings.Contains(raw, "@") {
		return raw
	}

	scheme := ""
	rest := raw
	if idx := strings.Index(raw, "://"); idx >= 0 {
		scheme = raw[:idx+3]
		rest = raw[idx+3:]
	}
	origAuthority := ""
	origQuery := ""
	authority := ""
	pathAndMore := rest
	if scheme != "" {
		authEnd := len(rest)
		for i := 0; i < len(rest); i++ {
			if rest[i] == '/' || rest[i] == '?' || rest[i] == '#' {
				authEnd = i
				break
			}
		}
		origAuthority = rest[:authEnd]
		authority = origAuthority
		pathAndMore = rest[authEnd:]
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			authority = "[redacted]@" + authority[at+1:]
		}
	}
	path := pathAndMore
	fragment := ""
	if h := strings.Index(path, "#"); h >= 0 {
		fragment = path[h:]
		path = path[:h]
	}
	query := ""
	querySuffix := ""
	if q := strings.Index(path, "?"); q >= 0 {
		query = path[q+1:]
		querySuffix = "?"
		path = path[:q]
	}
	origQuery = query
	if query != "" {
		parts := strings.Split(query, "&")
		changed := false
		for i, part := range parts {
			keyRaw, _, _ := strings.Cut(part, "=")
			keyDecoded, err := url.QueryUnescape(keyRaw)
			if err != nil {
				keyDecoded = keyRaw
			}
			if _, sensitive := stderrSensitiveQueryKeys[strings.ToLower(keyDecoded)]; sensitive {
				parts[i] = keyRaw + "=" + url.QueryEscape("[redacted]")
				changed = true
			}
		}
		if changed {
			query = strings.Join(parts, "&")
		}
	}
	if authority == origAuthority && query == origQuery {
		return raw
	}
	rebuilt := scheme + authority + path
	if query != "" {
		rebuilt += querySuffix + query
	}
	return rebuilt + fragment
}

// replaceStderrAuthHeader 复刻 Python 的负向前瞻：已脱敏的
// `Bearer [redacted]` / `[redacted]` 不再二次替换。
func replaceStderrAuthHeader(s string) string {
	matches := reStderrAuthHeader.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	prefixIdx := reStderrAuthHeader.SubexpIndex("prefix")
	if prefixIdx < 0 {
		return reStderrAuthHeader.ReplaceAllString(s, "${prefix}[redacted]")
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		fullStart, fullEnd := m[0], m[1]
		prefixEnd := m[2*prefixIdx+1]
		tail := strings.ToLower(s[prefixEnd:])
		b.WriteString(s[last:fullStart])
		if strings.HasPrefix(tail, "bearer [redacted]") || strings.HasPrefix(tail, "[redacted]") {
			b.WriteString(s[fullStart:fullEnd])
		} else {
			b.WriteString(s[fullStart:prefixEnd])
			b.WriteString("[redacted]")
		}
		last = fullEnd
	}
	b.WriteString(s[last:])
	return b.String()
}

// SanitizeACPStderr 对外展示或记录本地 ACP 子进程 stderr 前执行长度截断、
// 主目录折叠与基础凭据脱敏。
//
// homeDir 为空时回退 os.UserHomeDir()（对齐 Python Path.home()）。
func SanitizeACPStderr(text string, homeDir string) string {
	cleaned := strings.ReplaceAll(text, "\x00", "")

	homes := make([]string, 0, 3)
	seenHomes := map[string]struct{}{}
	addHome := func(value string) {
		if value == "" || utf8.RuneCountInString(value) <= 1 {
			return
		}
		if _, ok := seenHomes[value]; ok {
			return
		}
		seenHomes[value] = struct{}{}
		homes = append(homes, value)
	}
	addHome(os.Getenv("HOME"))
	addHome(os.Getenv("USERPROFILE"))
	if homeDir != "" {
		addHome(homeDir)
	} else if home, err := os.UserHomeDir(); err == nil {
		addHome(home)
	}
	for _, home := range homes {
		cleaned = strings.ReplaceAll(cleaned, home, "~")
	}

	runes := []rune(cleaned)
	if len(runes) > maxStderrLineChars {
		cleaned = string(runes[:maxStderrLineChars]) + oversizedStderrNotice
	}

	cleaned = reStderrURL.ReplaceAllStringFunc(cleaned, redactStderrURL)
	cleaned = reStderrEscapedD.ReplaceAllString(cleaned, "${prefix}[redacted]${delim}")
	cleaned = reStderrQuotedD.ReplaceAllString(cleaned, `${prefix}[redacted]"`)
	cleaned = reStderrQuotedS.ReplaceAllString(cleaned, "${prefix}[redacted]'")
	cleaned = reStderrBearer.ReplaceAllString(cleaned, "Bearer [redacted]")
	cleaned = replaceStderrAuthHeader(cleaned)
	cleaned = reStderrUnquoted.ReplaceAllString(cleaned, "${prefix}[redacted]")
	cleaned = reStderrSecretToken.ReplaceAllString(cleaned, "[redacted]")
	return cleaned
}

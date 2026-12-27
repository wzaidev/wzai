package contracts

// 本文件实现错误/日志文本的**凭据脱敏**。
//
// 背景：平台投递失败时，底层错误常常原样带着凭据 ——
// URL query 里的 `api_key=`、`Authorization: Bearer xxx`、DSN 里的密码……
// 而这些错误文本会被写进日志、并向上抛给模型/用户，凭据就跟着漏出去了。
//
// 对齐 Hermes 的 tools/send_message_senders.py:41-55（_sanitize_error_text）
// 与 agent/redact.py：**先打码，再进日志/错误文本**。
//
// 为什么住在 contracts（最底层的共享词汇层）：脱敏是**横切关注点** ——
// internal/platformio（IO 层）、internal/services/send（投递层）、
// internal/chat/replyer（回复层）都要用，而 IO 层依赖服务层属于**层级倒置**。
// 放这里三方都能正交依赖，也只有**一份**映射表（两份迟早漂移）。
//
// 设计原则：
//   - **只打码凭据的值**，保留键名与分隔符（`api_key=[REDACTED]`），
//     排查时仍能看出是哪个键出的问题；
//   - **不删整条错误文本**，上下文（URL、主机名、状态码）必须保留；
//   - 没有凭据的普通文本**逐字不变**。

import (
	"regexp"
	"strings"
	"unicode"
)

// RedactedPlaceholder 是脱敏后替换凭据值的占位符。
const RedactedPlaceholder = "[REDACTED]"

var (
	// redactUserinfoRE 匹配 URL userinfo 里的密码（DSN）：
	// postgres://user:secret@host/db → postgres://user:[REDACTED]@host/db
	redactUserinfoRE = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:/?#@]+:)([^\s@/?#]+)(@)`)

	// redactGitHubPatRE 匹配 GitHub 个人访问令牌：
	// ghp_/gho_/ghu_/ghs_/ghr_ 与 github_pat_。
	//
	// ⚠️ 这类令牌**没有键名上下文**（就是一段裸串）⇒ 光靠"键=值"规则抓不到
	// ⇒ 必须按**格式**识别 ⇒ 规则住在共享层（各调用方共用一份 ✓）。
	redactGitHubPatRE = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,})\b`)

	// redactVendorKeyRE 匹配 sk- 开头的厂商密钥（OpenAI 风格，可能带
	// sk-proj- 之类前缀）—— 同样属于"没有键名上下文"的裸凭据 ✓。
	redactVendorKeyRE = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`)

	// redactAuthHeaderRE 匹配 Authorization 头（含 Proxy-Authorization）：
	// Authorization: Bearer sk-abc → Authorization: [REDACTED]
	//
	// 认证方案（Bearer/Basic/…）与凭据一起打码：它们同属"值"，
	// 统一替换成 [REDACTED] 才不会漏出方案名后面的真实凭据。
	redactAuthHeaderRE = regexp.MustCompile(`(?i)((?:proxy-)?authorization\s*:\s*)(?:[A-Za-z][A-Za-z0-9._+\-]*\s+)?([^\s"',;]+)`)

	// redactBearerRE 匹配裸露的 Bearer 令牌（没有头名时）：
	// Bearer sk-abc → Bearer [REDACTED]
	redactBearerRE = regexp.MustCompile(`(?i)\b(bearer\s+)([^\s"',;]+)`)

	// redactQueryParamRE 匹配 URL 查询串里的参数：
	// ?api_key=SECRET&x=1 → ?api_key=[REDACTED]&x=1
	redactQueryParamRE = regexp.MustCompile(`([?&])([A-Za-z0-9_.\-]+)=([^&\s"'#]*)`)

	// redactAssignRE 匹配通用的键值赋值：
	// token=SECRET / password: SECRET / "api_key":"SECRET"
	//
	// 第一个捕获组是键名前的可选引号，第二个是键名本身，
	// 第三个是（闭引号 +）分隔符，第四个是值。
	redactAssignRE = regexp.MustCompile(`(["']?)([A-Za-z0-9_.\-]+)(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s&"',;]+)`)
)

// sensitiveQueryKeys 是 URL 查询串里需要打码的参数名（归一化后比较）。
//
// 对齐 Hermes 的 _SENSITIVE_QUERY_PARAMS：不含厂商前缀的令牌、
// OAuth code、预签名签名都算凭据。
var sensitiveQueryKeys = map[string]bool{
	"apikey": true, "token": true, "accesstoken": true, "refreshtoken": true,
	"idtoken": true, "authtoken": true, "sessiontoken": true,
	"secret": true, "clientsecret": true, "password": true, "passwd": true,
	"pwd": true, "credential": true, "credentials": true,
	"signature": true, "sig": true, "jwt": true,
	"auth": true, "key": true, "code": true, "session": true,
	"xamzsignature": true, "xgoogsignature": true,
	"xapitoken": true, "xauthtoken": true, "xaccesstoken": true,
}

// sensitiveAssignKeys 是通用键值里**精确命中**的敏感键名（归一化后比较）。
var sensitiveAssignKeys = map[string]bool{
	"apikey": true, "token": true, "accesstoken": true, "refreshtoken": true,
	"idtoken": true, "authtoken": true, "sessiontoken": true,
	"secret": true, "clientsecret": true, "password": true, "passwd": true,
	"pwd": true, "credential": true, "credentials": true,
	"signature": true, "sig": true, "jwt": true,
	"auth": true, "authorization": true,
}

// sensitiveAssignSuffixes 是通用键值里**按后缀命中**的敏感键（归一化后比较）。
//
// 用于覆盖复合键名：MY_API_KEY / spring.datasource.password /
// x-api-token 之类。刻意**不含**裸 "key" 与裸 "secret" 的宽松变体，
// 免得把 tokenizer / secretary 之类的普通词当成凭据打码
// （Hermes 踩过这个坑：#6129）。
var sensitiveAssignSuffixes = []string{
	"apikey", "token", "password", "passwd", "credential", "signature", "jwt",
}

// RedactSensitive 对文本里的凭据做脱敏，返回可安全写日志/上抛的文本。
//
// 没有凭据时原样返回（逐字不变）；有凭据时只把**值**换成
// [REDACTED]，键名与分隔符、其余上下文都保留。
//
// 覆盖的形态：
//   - 裸凭据格式：GitHub PAT（ghp_… / github_pat_…）、sk- 开头的厂商密钥；
//   - URL userinfo 里的密码（DSN）；
//   - Authorization / Proxy-Authorization 头、裸 Bearer 令牌；
//   - URL 查询串里的敏感参数（api_key / token / secret / password …）；
//   - 通用键值赋值（token=… / password: … / "api_key":"…"）。
func RedactSensitive(s string) string {
	if s == "" {
		return s
	}
	out := s
	// 顺序有讲究：先处理**裸凭据格式**（GitHub PAT / sk- 密钥 ——
	// 它们没有键名上下文，只能按格式识别 ✓），
	// 再处理结构最明确的（DSN / 认证头 / 令牌），
	// 再处理 query 参数，最后处理通用键值（它最宽松，可能误伤）。
	out = redactVendorKeyRE.ReplaceAllString(out, RedactedPlaceholder)
	out = redactGitHubPatRE.ReplaceAllString(out, RedactedPlaceholder)
	out = redactMatches(redactUserinfoRE, out, func(g []string) string {
		return g[1] + RedactedPlaceholder + g[3]
	})
	out = redactMatches(redactAuthHeaderRE, out, func(g []string) string {
		return g[1] + RedactedPlaceholder
	})
	out = redactMatches(redactBearerRE, out, func(g []string) string {
		if !looksLikeCredential(g[2]) {
			return g[0]
		}
		return g[1] + RedactedPlaceholder
	})
	out = redactMatches(redactQueryParamRE, out, func(g []string) string {
		if !isSensitiveQueryKey(g[2]) {
			return g[0]
		}
		return g[1] + g[2] + "=" + RedactedPlaceholder
	})
	out = redactMatches(redactAssignRE, out, func(g []string) string {
		if !isSensitiveAssignKey(g[2]) {
			return g[0]
		}
		return g[1] + g[2] + g[3] + maskRedactValue(g[4])
	})
	return out
}

// redactMatches 逐个匹配正则，用 decide 决定每个匹配替换成什么。
func redactMatches(re *regexp.Regexp, text string, decide func(groups []string) string) string {
	locs := re.FindAllStringSubmatchIndex(text, -1)
	if locs == nil {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, loc := range locs {
		groups := make([]string, len(loc)/2)
		for i := range groups {
			if loc[2*i] >= 0 {
				groups[i] = text[loc[2*i]:loc[2*i+1]]
			}
		}
		b.WriteString(text[last:loc[0]])
		b.WriteString(decide(groups))
		last = loc[1]
	}
	b.WriteString(text[last:])
	return b.String()
}

// maskRedactValue 把值替换成占位符，原样保留值的引号风格。
func maskRedactValue(value string) string {
	switch {
	case strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) && len(value) >= 2:
		return `"` + RedactedPlaceholder + `"`
	case strings.HasPrefix(value, `'`) && strings.HasSuffix(value, `'`) && len(value) >= 2:
		return `'` + RedactedPlaceholder + `'`
	default:
		return RedactedPlaceholder
	}
}

// normalizeRedactKey 把键名归一化：小写 + 去掉分隔符（_ - .）。
//
// 这样 api_key / API-KEY / apiKey 归一化后是同一个键。
func normalizeRedactKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range key {
		switch r {
		case '_', '-', '.':
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// isSensitiveQueryKey 判断 URL query 参数名是否敏感。
func isSensitiveQueryKey(key string) bool {
	return sensitiveQueryKeys[normalizeRedactKey(key)]
}

// isSensitiveAssignKey 判断通用键值里的键名是否敏感。
func isSensitiveAssignKey(key string) bool {
	norm := normalizeRedactKey(key)
	if norm == "" {
		return false
	}
	if sensitiveAssignKeys[norm] {
		return true
	}
	for _, suffix := range sensitiveAssignSuffixes {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

// looksLikeCredential 判断一个词看起来像凭据，而不是普通英文单词。
//
// 只用于**裸 Bearer**（没有头名）的场景：那里没有键名可依据，
// 用"含数字/含分隔符/足够长"来区分 sk-abc 这类令牌与 "bearer token"
// 这类普通说明文字，避免把排查线索也抹掉。
func looksLikeCredential(value string) bool {
	if len(value) >= 16 {
		return true
	}
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9':
			return true
		case r == '-' || r == '_' || r == '.' || r == '+' || r == '/' || r == '=':
			return true
		}
	}
	return false
}

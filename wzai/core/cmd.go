package core

import (
	"regexp"
	"strings"
)

// Cmd is the parsed result of a command line.
type Cmd struct {
	Cmd     string            // command name
	Params  []string          // positional args
	Options map[string]string // --key value / --key=value / -k value
	Matched bool              // whether the prefix matched (when prefix given)
}

var flagRe = regexp.MustCompile(`^--?([A-Za-z0-9_-]+)(?:=(.*))?$`)

// CreateCmd parses a command string. If prefix is non-empty, the input must
// start with that prefix; the first token after the prefix is the command.
// Both ". help" and ".help" forms are accepted when prefix is ".".
func CreateCmd(input, prefix string) Cmd {
	input = strings.TrimSpace(input)
	c := Cmd{Options: map[string]string{}}
	if prefix != "" {
		if !strings.HasPrefix(input, prefix) {
			return c
		}
		input = strings.TrimPrefix(input, prefix)
		input = strings.TrimLeft(input, " ")
	}
	tokens := splitTokens(input)
	if len(tokens) == 0 {
		return c
	}
	c.Matched = true
	c.Cmd = tokens[0]
	i := 1
	for ; i < len(tokens); i++ {
		t := tokens[i]
		if m := flagRe.FindStringSubmatch(t); m != nil {
			if strings.Contains(t, "=") {
				c.Options[m[1]] = m[2]
			} else if i+1 < len(tokens) && !flagRe.MatchString(tokens[i+1]) {
				c.Options[m[1]] = tokens[i+1]
				i++
			} else {
				c.Options[m[1]] = "true"
			}
			continue
		}
		c.Params = append(c.Params, t)
	}
	return c
}

// splitTokens splits on whitespace, honoring single and double quotes.
func splitTokens(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				flush()
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		switch ch {
		case '\'', '"':
			flush()
			quote = ch
		case ' ', '\t', '\n', '\r':
			flush()
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return out
}

// MatchRule is a pattern => outcome used by Match.
// Pattern may be an exact string, "glob*" or /regex/.
// Value is a string/[]any reply or a func(matches []string, e *Event) any.
type MatchRule struct {
	Pattern string
	Value   any
}

// Match checks the event text against rules; a non-empty result is auto-replied.
// Returns true and the result on the first matching rule.
func Match(e *Event, quote bool, rules ...MatchRule) (bool, any) {
	if e == nil {
		return false, nil
	}
	text := e.RawMessage
	if text == "" {
		// RawMessage 为空时退回消息正文，避免适配器只填 Message 时匹配不到。
		text = e.Message.Text()
	}
	for _, r := range rules {
		var matches []string
		matched := false
		p := r.Pattern
		switch {
		case strings.HasPrefix(p, "/") && strings.HasSuffix(p, "/") && len(p) > 2:
			re, err := regexp.Compile(p[1 : len(p)-1])
			if err != nil {
				continue
			}
			m := re.FindStringSubmatch(text)
			if m != nil {
				matched = true
				matches = m
			}
		case strings.Contains(p, "*"):
			re := globToRegexp(p)
			if m := re.FindStringSubmatch(text); m != nil {
				matched = true
				matches = m
			}
		default:
			if text == p {
				matched = true
				matches = []string{text}
			}
		}
		if !matched {
			continue
		}
		var result any
		if fn, ok := r.Value.(func([]string, *Event) any); ok {
			result = fn(matches, e)
		} else {
			result = r.Value
		}
		switch v := result.(type) {
		case nil:
		case string:
			if v != "" {
				e.Reply(v, quote)
			}
			return true, v
		default:
			if v != nil {
				e.Reply(v, quote)
				return true, v
			}
		}
		return true, result
	}
	return false, nil
}

func globToRegexp(glob string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for _, r := range glob {
		switch r {
		case '*':
			b.WriteString("(.*)")
		case '?':
			b.WriteString("(.)")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

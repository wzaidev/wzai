package wzai

import (
	"sync"
)

// logRing keeps the most recent log lines in memory so operators can pull them
// over chat (`.log`) or the webui without reading files.
type logRing struct {
	mu    sync.Mutex
	lines []string
	max   int
	start int
	count int
}

func newLogRing(max int) *logRing {
	if max <= 0 {
		max = 400
	}
	return &logRing{lines: make([]string, max), max: max}
}

func (l *logRing) append(line string) {
	l.mu.Lock()
	l.lines[l.start] = line
	l.start = (l.start + 1) % l.max
	if l.count < l.max {
		l.count++
	}
	l.mu.Unlock()
}

// Recent returns up to n lines, oldest first.
func (l *logRing) Recent(n int) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n <= 0 || n > l.count {
		n = l.count
	}
	out := make([]string, 0, n)
	begin := (l.start - n + l.max) % l.max
	for i := 0; i < n; i++ {
		out = append(out, l.lines[(begin+i)%l.max])
	}
	return out
}

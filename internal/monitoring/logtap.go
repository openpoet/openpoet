package monitoring

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// LogTap is an io.Writer placed next to the standard logger's output. It
// classifies every log line: lines that read as errors or warnings are kept
// as recent events, a panic line opens a critical incident, and one error
// line repeating BurstCount times inside BurstWindow opens an alert.
type LogTap struct {
	Monitor     func() *Monitor
	BurstCount  int
	BurstWindow time.Duration
	Now         func() time.Time

	mu      sync.Mutex
	partial []byte
	bursts  map[string][]time.Time

	once  sync.Once
	queue chan string
}

// The log package calls Write while holding its own lock, so classification
// (which may query the database, and anything it calls may log) runs on a
// goroutine. When the queue is full, lines are dropped from classification;
// they are still in the log.
const tapQueue = 4096

func (t *LogTap) start() {
	t.once.Do(func() {
		t.queue = make(chan string, tapQueue)
		go func() {
			for l := range t.queue {
				t.classify(l)
			}
		}()
	})
}

var (
	logPrefix = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)? `)
	logTag    = regexp.MustCompile(`^\[([^\]]{1,40})\]`)
	// Anchored on purpose: log lines that quote user text mentioning a panic
	// must not open a critical incident.
	logPanic    = regexp.MustCompile(`^panic: |^http: panic serving|^\[[^\]]{1,40}\] (?:recovered (?:from )?)?panic(?:ked)?[: ]`)
	logErrorish = regexp.MustCompile(`(?i)\b(?:error|errored|failed|failure|fatal|unrecoverable|cannot|could not|unable to)\b`)
	logWarnish  = regexp.MustCompile(`(?i)\bwarn(?:ing)?\b`)
	// Lines whose words read as errors but report success: migration
	// descriptions ("... add error_reason ... - OK").
	logBenign = regexp.MustCompile(`^\[DB\] Migration v\d+: .* - OK$`)
)

// Write never fails and never blocks.
func (t *LogTap) Write(p []byte) (int, error) {
	t.start()
	t.mu.Lock()
	t.partial = append(t.partial, p...)
	var lines []string
	for {
		i := strings.IndexByte(string(t.partial), '\n')
		if i < 0 {
			break
		}
		lines = append(lines, string(t.partial[:i]))
		t.partial = t.partial[i+1:]
	}
	if len(t.partial) > 64<<10 {
		t.partial = nil
	}
	t.mu.Unlock()
	for _, l := range lines {
		select {
		case t.queue <- l:
		default:
		}
	}
	return len(p), nil
}

func (t *LogTap) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// Classify handles one line synchronously (tests).
func (t *LogTap) Classify(line string) { t.classify(line) }

func (t *LogTap) classify(line string) {
	m := t.Monitor()
	if m == nil {
		return
	}
	text := strings.TrimSpace(logPrefix.ReplaceAllString(line, ""))
	if text == "" || strings.HasPrefix(text, "[monitoring]") || logBenign.MatchString(text) {
		return
	}
	for _, rule := range knownLogRules {
		if sm := rule.re.FindStringSubmatch(text); sm != nil {
			m.Report(rule.event(sm))
			return
		}
	}
	component := "log"
	if sm := logTag.FindStringSubmatch(text); sm != nil {
		component = "log/" + strings.ToLower(sm[1])
	}
	switch {
	case logPanic.MatchString(text):
		m.Report(Event{Component: "servidor", Key: "panic:" + NormalizeKey(text), Severity: SeverityCritical,
			Summary: "panic no log: " + text, Detail: text})
	case logErrorish.MatchString(text):
		m.Report(Event{Component: component, Severity: SeverityError, Summary: text})
		t.burst(m, component, text)
	case logWarnish.MatchString(text):
		m.Report(Event{Component: component, Severity: SeverityWarning, Summary: text})
	}
}

func (t *LogTap) burst(m *Monitor, component, text string) {
	count, window := t.BurstCount, t.BurstWindow
	if count <= 0 {
		count = 30
	}
	if window <= 0 {
		window = 10 * time.Minute
	}
	key := NormalizeKey(text)
	now := t.now()
	t.mu.Lock()
	if t.bursts == nil {
		t.bursts = map[string][]time.Time{}
	}
	ts := t.bursts[key]
	cut := now.Add(-window)
	i := 0
	for i < len(ts) && !ts[i].After(cut) {
		i++
	}
	ts = append(ts[i:], now)
	t.bursts[key] = ts
	n := len(ts)
	if len(t.bursts) > 2000 { // bound memory: forget the coldest keys
		for k, v := range t.bursts {
			if len(v) == 0 || !v[len(v)-1].After(cut) {
				delete(t.bursts, k)
			}
		}
	}
	t.mu.Unlock()
	if n >= count {
		m.Report(Event{Component: "log", Key: "rajada:" + key, Severity: SeverityAlert,
			Summary: fmt.Sprintf("erro repetido %d vezes em %s no log (%s)", n, window, component),
			Detail:  text})
	}
}

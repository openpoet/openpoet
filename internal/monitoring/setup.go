package monitoring

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// Options to start the process-wide monitor.
type Options struct {
	DBPath   string // state and marker files live next to it
	Instance string
	Notify   func(title, body string)
	Logf     func(format string, args ...any)
	// Publisher delivers alerts to the channel (the automation event feed).
	Publisher Publisher
}

// Running is the handle main uses at shutdown.
type Running struct {
	Monitor    *Monitor
	markerPath string
	stop       chan struct{}
}

// Start builds the monitor, installs it as the default,
// reports an unclean end of the previous run, and starts its loop.
func Start(o Options) *Running {
	logf := o.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfg := Config{
		Notify:   o.Notify,
		Logf:     logf,
		Instance: o.Instance,
	}
	if o.DBPath != "" {
		cfg.StatePath = o.DBPath + "-monitor.json"
	}
	if o.Publisher != nil {
		cfg.Publisher = o.Publisher
	}
	m := New(cfg)
	SetDefault(m)
	r := &Running{Monitor: m, stop: make(chan struct{})}
	if o.DBPath != "" {
		r.markerPath = o.DBPath + "-running"
		CheckPreviousRun(m, r.markerPath, time.Now())
	}
	go m.Run(r.stop, 5*time.Second)
	return r
}

// CheckPreviousRun reports a critical incident when the marker of a previous
// run is still there (the process died without a clean shutdown: a panic in
// a goroutine, an OOM kill, SIGKILL), then writes the marker of this run.
func CheckPreviousRun(m *Monitor, markerPath string, now time.Time) {
	if prev, err := os.ReadFile(markerPath); err == nil {
		m.Report(Event{
			Component: "servidor", Key: "queda", Severity: SeverityCritical,
			Summary: "o processo anterior terminou sem parada limpa (panic, OOM ou kill)",
			Detail: fmt.Sprintf("Execução anterior: %s\nVeja o journal da unidade antes deste start para o stack.",
				strings.TrimSpace(string(prev))),
		})
	}
	_ = os.WriteFile(markerPath, []byte(fmt.Sprintf("pid=%d started=%s", os.Getpid(), now.Format(time.RFC3339))), 0o600)
}

// Stop ends the loop, saves state and removes the running marker (a clean
// shutdown).
func (r *Running) Stop() {
	if r == nil {
		return
	}
	close(r.stop)
	r.Monitor.Evaluate()
	if r.markerPath != "" {
		_ = os.Remove(r.markerPath)
	}
}

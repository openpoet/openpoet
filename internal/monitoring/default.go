package monitoring

import "sync/atomic"

var std atomic.Pointer[Monitor]

// SetDefault installs the process-wide monitor that Report and Resolve use.
func SetDefault(m *Monitor) { std.Store(m) }

// Default returns the process-wide monitor, or nil.
func Default() *Monitor { return std.Load() }

// Report sends an event to the process-wide monitor; without one it does
// nothing (tests, subcommands).
func Report(ev Event) { std.Load().Report(ev) }

// Resolve signals healing to the process-wide monitor.
func Resolve(component, key string) { std.Load().Resolve(component, key) }

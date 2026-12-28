package sessionname

import (
	"strings"
	"time"
)

// This file is the one place that says which agents follow the naming rules
// and what the others are called instead. To bring another backend in, change
// FollowsRules; the creation of a session, linking a task, reading its first
// request and its own renaming all ask here.
//
// The SQL of migration 136 repeats the fallback for a row written without a
// name. It only acts when a writer forgets the name.

// FollowsRules says whether sessions of this backend are named by the rules of
// this package. Claude Code gives its conversations a title; the other
// programs, as OpenPoet starts them, give none and keep the names they had:
// "Project (15:04:05)", "Task: title" and "Session 1a2b3c4d".
func FollowsRules(backend string) bool {
	return backend == "" || backend == "claude_code"
}

// Beginning is what is known about a session when it is created.
type Beginning struct {
	Project   string
	TaskTitle string // the linked task, if any
	Request   string // the first request, if any
	Standard  bool   // Request is OpenPoet's standard one, which only points at the task
	At        time.Time
}

// First is the automatic name a session is created with. It is never empty.
func First(backend string, b Beginning) Name {
	if !FollowsRules(backend) {
		if b.TaskTitle != "" {
			return Name{"Task: " + b.TaskTitle, SourceEarlier}
		}
		return Name{b.Project + " (" + b.At.Format("15:04:05") + ")", SourceEarlier}
	}
	if name := RequestName(b.Request, b.TaskTitle, b.Standard); name != "" {
		return Name{name, SourceRequest}
	}
	return Name{FromClock(b.Project, b.At), SourceClock}
}

// RequestName names a session after its first request. The standard request
// only says to work on the task, so the task's title stands for it.
func RequestName(request, taskTitle string, standard bool) string {
	if standard {
		return Clean(taskTitle, MaxLength)
	}
	return FromRequest(request)
}

// AfterLink is the name a session takes when a task is linked to it; ok is
// false when the name does not change.
func AfterLink(backend, taskTitle string) (name Name, ok bool) {
	if FollowsRules(backend) {
		return Name{}, false
	}
	return Name{"Task: " + taskTitle, SourceEarlier}, true
}

// AfterUnlink is the name a session takes when its task is unlinked; ok is
// false when the name does not change.
func AfterUnlink(backend, sessionID, current string) (name Name, ok bool) {
	if FollowsRules(backend) || !strings.HasPrefix(current, "Task: ") {
		return Name{}, false
	}
	if len(sessionID) > 8 {
		sessionID = sessionID[:8]
	}
	return Name{"Session " + sessionID, SourceEarlier}, true
}

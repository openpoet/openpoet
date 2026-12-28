// Package sessionname holds the rules for what a session is called: who may
// name it, which name wins, and how an automatic name is made.
package sessionname

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Source says where a session's name came from.
type Source string

const (
	// SourceClock is the project and the time, for a session without a request.
	SourceClock Source = "clock"
	// SourceRequest is the start of the session's first request.
	SourceRequest Source = "request"
	// SourceEarlier is a name OpenPoet gave without recording where it came
	// from: every name from before this package, and every name of a backend
	// that does not follow these rules (see backend.go).
	SourceEarlier Source = "earlier"
	// SourceProgram is the title the agent's program gave the conversation.
	SourceProgram Source = "program"
	// SourceSession is a name the session gave itself.
	SourceSession Source = "session"
	// SourceExternal is a name an automation client gave.
	SourceExternal Source = "external"
	// SourceUser is a name the person typed. It is locked: only the person
	// changes it, until they release it.
	SourceUser Source = "user"
)

const (
	// MaxLength is the longest name, in characters.
	MaxLength = 120
	// maxRequestLength is how much of the first request becomes the name.
	maxRequestLength = 60
)

var (
	// ErrEmpty refuses a blank name: no session is left without one.
	ErrEmpty = errors.New("session name is empty")
	// ErrLocked refuses to replace a name the person chose.
	ErrLocked = errors.New("session name is locked by the user")
)

// Name is a name and where it came from.
type Name struct {
	Text   string `json:"text"`
	Source Source `json:"source"`
}

// Automatic says whether OpenPoet found the name by itself, as opposed to
// somebody choosing it.
func (s Source) Automatic() bool { return s.rank() < SourceSession.rank() }

func (s Source) rank() int {
	switch s {
	case SourceClock:
		return 1
	case SourceProgram:
		return 3
	case SourceSession, SourceExternal:
		return 4
	case SourceUser:
		return 5
	default: // SourceRequest, SourceEarlier and names nobody recorded
		return 2
	}
}

// replaces says whether next takes the place of a name of source current.
// Between equals the latest wins, except for the provisional names: only the
// first request names a session.
func (s Source) replaces(current Source) bool {
	if s.rank() != current.rank() {
		return s.rank() > current.rank()
	}
	return s != SourceClock && s != SourceRequest
}

// State is what is known about a session's name. Shown is the name in use;
// Automatic is the best name OpenPoet found by itself, kept while a chosen
// name is in use so that releasing it has something to return to.
type State struct {
	Shown     Name
	Automatic Name
}

// Locked says whether the person fixed the name.
func (s State) Locked() bool { return s.Shown.Source == SourceUser }

// Apply returns the state after somebody proposes a name. An automatic name
// that loses is not an error; an agent's name on a locked session is.
func (s State) Apply(next Name) (State, error) {
	next.Text = strings.TrimSpace(next.Text)
	if next.Text == "" {
		return s, ErrEmpty
	}
	if next.Source.Automatic() {
		if s.Automatic.Text == "" || next.Source.replaces(s.Automatic.Source) {
			s.Automatic = next
		}
		if s.Shown.Text == "" || s.Shown.Source.Automatic() {
			s.Shown = s.Automatic
		}
		return s, nil
	}
	if s.Locked() && next.Source != SourceUser {
		return s, ErrLocked
	}
	s.Shown = next
	return s, nil
}

// Release returns the session to its automatic name.
func (s State) Release() State {
	if s.Automatic.Text != "" {
		s.Shown = s.Automatic
	} else {
		s.Shown.Source = SourceEarlier
	}
	return s
}

// Clean makes one line of text fit to be a name, cut at a word when it is
// longer than limit.
func Clean(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return ' '
		}
		// Invisible formatting characters (direction overrides, zero width)
		// could make a name read as something else. The joiner stays: emoji use it.
		if unicode.Is(unicode.Cf, r) && r != '\u200d' {
			return -1
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if limit <= 0 || len(runes) <= limit {
		return text
	}
	cut := limit - 1 // room for the ellipsis
	for i := cut; i > limit/2; i-- {
		if runes[i] == ' ' {
			cut = i
			break
		}
	}
	return strings.TrimRight(string(runes[:cut]), " ,.;:-–—") + "…"
}

var markupTag = regexp.MustCompile(`</?[A-Za-z][^<>\n]{0,200}>`)

// FromRequest makes a name of the start of a request, or "" when the request
// says nothing about the work (a slash command, for example).
func FromRequest(text string) string {
	text = strings.TrimSpace(markupTag.ReplaceAllString(text, " "))
	if strings.HasPrefix(text, "/") && !strings.ContainsAny(strings.Fields(text)[0][1:], "/") {
		return ""
	}
	name := Clean(strings.TrimLeft(text, "#*->` \t\r\n"), maxRequestLength)
	if !strings.ContainsFunc(name, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	return name
}

// FromTitle makes a name of the title a program gave its conversation, or ""
// when the title is generic: a session that starts with OpenPoet's standard
// request gets one like "Assigned task kickoff".
func FromTitle(title string) string {
	name := Clean(title, MaxLength)
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, word := range words {
		if !genericTitleWords[word] && strings.ContainsFunc(word, unicode.IsLetter) {
			return name
		}
	}
	return ""
}

// genericTitleWords are the words of titles that describe no work. A title
// made only of them (and numbers) is ignored.
var genericTitleWords = func() map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.Fields(`
		a an the on of to for with my your this
		assigned assignment task tasks work working start starting started begin beginning kickoff kick off
		new untitled session conversation chat openpoet
		o os as um uma da do de na no em para com
		tarefa tarefas atribuída atribuida designada trabalho trabalhar iniciar início inicio iniciando começar comecar
		nova novo sessão sessao conversa`) {
		words[word] = true
	}
	return words
}()

// FromClock names a session without a request: "Project · 24/12 15:15".
func FromClock(project string, at time.Time) string {
	project = Clean(project, MaxLength-len(" · 24/12 15:15"))
	if project == "" {
		project = "Sessão"
	}
	return project + " · " + at.Format("02/01 15:04")
}

// Encode and Decode carry a state inside one environment value, from the
// service that starts a session to the manager that writes its row.
func (s State) Encode() string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

// Decode reads what Encode wrote; anything else is an empty state.
func Decode(value string) State {
	var state State
	if json.Unmarshal([]byte(value), &state) != nil {
		return State{}
	}
	return state
}

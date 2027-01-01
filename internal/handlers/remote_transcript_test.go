package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"openpoet/internal/database"
)

// remoteTranscriptHost serves one transcript over SFTP, whatever the path.
type remoteTranscriptHost struct {
	mu     sync.Mutex
	data   []byte
	opens  int
	served int64
	// gate, when set, holds every read at or after gateAt until it is closed.
	gate   chan struct{}
	gateAt int64
	// homeGate, when set, holds what precedes looking at the file, and openGate
	// the answer to its opening, until they are closed.
	homeGate, openGate chan struct{}
	held               chan struct{} // receives when a read is held
	round              int           // only files opened in this round count in served
}

func (r *remoteTranscriptHost) set(data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data = data
}

// release lets the held reads go and starts counting served again.
func (r *remoteTranscriptHost) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.gate)
	r.gate, r.served = nil, 0
	r.round++
}

// waitHeld waits for a request to be held.
func (r *remoteTranscriptHost) waitHeld(t *testing.T) {
	t.Helper()
	select {
	case <-r.held:
	case <-time.After(20 * time.Second):
		t.Fatal("no request reached the host")
	}
}

func (r *remoteTranscriptHost) stats() (opens int, served int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opens, r.served
}

func (r *remoteTranscriptHost) RealPath(string) (string, error) {
	if r.homeGate != nil {
		<-r.homeGate
	}
	return "/home/dev", nil
}

func (r *remoteTranscriptHost) Fileread(*sftp.Request) (io.ReaderAt, error) {
	r.mu.Lock()
	r.opens++
	round, missing := r.round, r.data == nil
	r.mu.Unlock()
	if r.openGate != nil {
		select {
		case r.held <- struct{}{}:
		default:
		}
		<-r.openGate
	}
	if missing {
		return nil, os.ErrNotExist
	}
	return remoteTranscriptFile{r, round}, nil
}

// transferOverhead allows for the overlap of each chunk and for the packet that
// ends a transfer, which the client always asks for whole.
const transferOverhead = 64 << 10

type remoteTranscriptFile struct {
	*remoteTranscriptHost
	round int
}

func (r remoteTranscriptFile) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	gate, held := r.gate, off >= r.gateAt
	data := r.data
	r.mu.Unlock()
	if gate != nil && held {
		select {
		case r.held <- struct{}{}:
		default:
		}
		<-gate
	}
	n, err := bytes.NewReader(data).ReadAt(p, off)
	r.mu.Lock()
	if r.round == r.remoteTranscriptHost.round {
		r.served += int64(n)
	}
	r.mu.Unlock()
	return n, err
}

func (r *remoteTranscriptHost) Filelist(*sftp.Request) (sftp.ListerAt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return remoteTranscriptInfo(len(r.data)), nil
}

type remoteTranscriptInfo int64

func (i remoteTranscriptInfo) ListAt(infos []os.FileInfo, off int64) (int, error) {
	if off > 0 || len(infos) == 0 {
		return 0, io.EOF
	}
	infos[0] = i
	return 1, io.EOF
}
func (i remoteTranscriptInfo) Name() string     { return "transcript.jsonl" }
func (i remoteTranscriptInfo) Size() int64      { return int64(i) }
func (remoteTranscriptInfo) Mode() os.FileMode  { return 0o600 }
func (remoteTranscriptInfo) ModTime() time.Time { return time.Time{} }
func (remoteTranscriptInfo) IsDir() bool        { return false }
func (remoteTranscriptInfo) Sys() any           { return nil }

func remoteTranscriptLines(from, to int) []byte {
	var data strings.Builder
	for i := from; i < to; i++ {
		data.WriteString(remoteTranscriptLine("u"+strconv.Itoa(i), strings.Repeat("x", 1000)))
	}
	return []byte(data.String())
}

func newRemoteHostTest(t *testing.T, host *remoteTranscriptHost) (*StructuredViewHandler, *jsonlSource) {
	t.Helper()
	handlers := sftp.InMemHandler()
	handlers.FileGet, handlers.FileList = host, host
	addr := startSFTP(t, handlers)
	return NewStructuredViewHandler(nil, nil, nil), &jsonlSource{
		isRemote: true, sessionID: "claude-1", liveKey: "s1|claude-1",
		project: &database.Project{
			Path: "/home/dev/project", Type: "remote",
			SSHHost: sql.NullString{String: addr.IP.String(), Valid: true},
			SSHPort: sql.NullInt64{Int64: int64(addr.Port), Valid: true},
			SSHUser: sql.NullString{String: "dev", Valid: true},
		},
	}
}

// remoteReadWaiters is how many requests wait for the read in progress, or -1
// when there is more than one read.
func (h *StructuredViewHandler) remoteReadWaiters() int {
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	if len(h.remoteReads) > 1 {
		return -1
	}
	for _, read := range h.remoteReads {
		return read.waiters
	}
	return 0
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting: " + what)
		}
	}
}

type remoteReadResult struct {
	events int
	err    error
}

func readInBackground(ctx context.Context, h *StructuredViewHandler, source *jsonlSource) <-chan remoteReadResult {
	result := make(chan remoteReadResult, 1)
	go func() {
		events, err := h.readRemoteEvents(ctx, source)
		result <- remoteReadResult{len(events), err}
	}()
	return result
}

// The deadline of a request used to throw away everything received, so a
// transcript too long for it was read from the start forever.
func TestRemoteReadThatTimesOutIsResumed(t *testing.T) {
	const lines = 9000 // more than two chunks
	host := &remoteTranscriptHost{data: remoteTranscriptLines(0, lines), gate: make(chan struct{}), gateAt: remoteTranscriptChunk, held: make(chan struct{}, 1)}
	h, source := newRemoteHostTest(t, host)

	ctx, cancel := context.WithCancel(context.Background())
	first := readInBackground(ctx, h, source)
	host.waitHeld(t)
	var kept int64
	waitUntil(t, "the first chunk", func() bool {
		h.transcriptMu.Lock()
		defer h.transcriptMu.Unlock()
		if len(h.remoteTranscripts) == 1 {
			kept = h.remoteTranscripts[0].transcript.Offset()
		}
		return kept > 0
	})
	cancel()
	if got := <-first; !errors.Is(got.err, context.Canceled) || got.events != 0 {
		t.Fatalf("cut read = %+v, want an error and no events", got)
	}
	if n := h.remoteReadWaiters(); n != 0 {
		t.Fatalf("%d waiters left", n)
	}

	host.release()
	events, err := h.readRemoteEvents(context.Background(), source)
	if err != nil || len(events) != lines {
		t.Fatalf("resumed read: %d events, err %v", len(events), err)
	}
	if _, served := host.stats(); served > int64(len(host.data))-kept+transferOverhead {
		t.Fatalf("resumed read fetched %d of %d bytes with %d already read", served, len(host.data), kept)
	}

	// From here on only what is appended travels.
	host.mu.Lock()
	host.data, host.served = append(host.data, remoteTranscriptLines(lines, lines+1)...), 0
	host.mu.Unlock()
	events, err = h.readRemoteEvents(context.Background(), source)
	if _, served := host.stats(); err != nil || len(events) != lines+1 || served > transferOverhead {
		t.Fatalf("increment: %d events, %d bytes, err %v", len(events), served, err)
	}
}

func TestSimultaneousRemoteReadsShareOneTransfer(t *testing.T) {
	host := &remoteTranscriptHost{data: remoteTranscriptLines(0, 3000), gate: make(chan struct{}), held: make(chan struct{}, 1), homeGate: make(chan struct{})}
	h, source := newRemoteHostTest(t, host)
	ctx, cancel := context.WithCancel(context.Background())
	impatient := readInBackground(ctx, h, source)
	patient := readInBackground(context.Background(), h, source)
	waitUntil(t, "both requests", func() bool { return h.remoteReadWaiters() == 2 })
	close(host.homeGate) // the file is looked at after this
	host.waitHeld(t)

	// One of them giving up must not take the read from the other.
	cancel()
	if got := <-impatient; !errors.Is(got.err, context.Canceled) {
		t.Fatalf("impatient read = %+v", got)
	}

	// Written after the file size was taken: only a later read can see it.
	host.set(append(bytes.Clone(host.data), remoteTranscriptLines(3000, 3001)...))
	late := readInBackground(context.Background(), h, source)
	waitUntil(t, "the late request", func() bool { return h.remoteReadWaiters() == 2 })
	close(host.gate)

	if got := <-patient; got.err != nil || got.events != 3000 {
		t.Fatalf("patient read = %+v", got)
	}
	if got := <-late; got.err != nil || got.events != 3001 {
		t.Fatalf("late read = %+v, want the line written before it was asked for", got)
	}
	if opens, served := host.stats(); opens != 2 || served > int64(len(host.data))+transferOverhead {
		t.Fatalf("%d opens and %d bytes for a transcript of %d", opens, served, len(host.data))
	}
}

// A request made once the transcript exists must not get the answer of a read
// that found none.
func TestRemoteTranscriptCreatedDuringAReadIsFound(t *testing.T) {
	host := &remoteTranscriptHost{held: make(chan struct{}, 1), openGate: make(chan struct{})}
	h, source := newRemoteHostTest(t, host)
	early := readInBackground(context.Background(), h, source)
	host.waitHeld(t)
	host.set(remoteTranscriptLines(0, 2))
	late := readInBackground(context.Background(), h, source)
	waitUntil(t, "the late request", func() bool { return h.remoteReadWaiters() == 2 })
	close(host.openGate)
	if got := <-early; got.err != nil || got.events != 0 {
		t.Fatalf("early read = %+v", got)
	}
	if got := <-late; got.err != nil || got.events != 2 {
		t.Fatalf("late read = %+v", got)
	}
}

func TestRemoteTranscriptReplacedByALongerOneIsReadWhole(t *testing.T) {
	host := &remoteTranscriptHost{data: remoteTranscriptLines(0, 50)}
	h, source := newRemoteHostTest(t, host)
	if events, err := h.readRemoteEvents(context.Background(), source); err != nil || len(events) != 50 {
		t.Fatalf("first read: %d events, err %v", len(events), err)
	}
	for _, r := range [][2]int{{100, 170}, {500, 510}} { // longer, then shorter
		host.set(remoteTranscriptLines(r[0], r[1]))
		for i := 0; i < 2; i++ {
			events, err := h.readRemoteEvents(context.Background(), source)
			if err != nil || len(events) != r[1]-r[0] || events[0].UUID != "u"+strconv.Itoa(r[0]) {
				t.Fatalf("replaced by lines %v: %d events, err %v", r, len(events), err)
			}
		}
		if got := h.remoteTranscripts[0].transcript.Offset(); got != int64(len(host.data)) {
			t.Fatalf("kept %d bytes of the new file's %d", got, len(host.data))
		}
	}
}

// A dead connection must not hold the requests that keep joining its read.
func TestStalledRemoteReadFailsAndIsReplaced(t *testing.T) {
	host := &remoteTranscriptHost{data: remoteTranscriptLines(0, 10), gate: make(chan struct{}), held: make(chan struct{}, 1)}
	h, source := newRemoteHostTest(t, host)
	h.remoteReadStall = 2 * time.Second
	stuck := readInBackground(context.Background(), h, source)
	host.waitHeld(t)
	if got := <-stuck; !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("stalled read = %+v", got)
	}
	host.release()
	h.transcriptMu.Lock()
	h.remoteReadStall = 20 * time.Second
	h.transcriptMu.Unlock()
	if events, err := h.readRemoteEvents(context.Background(), source); err != nil || len(events) != 10 {
		t.Fatalf("read after the stall: %d events, err %v", len(events), err)
	}
}

// The transcript of an ended session is complete: once read, requests are
// served without a connection, those that came in the middle of it included.
func TestEndedRemoteTranscriptIsTransferredOnce(t *testing.T) {
	const lines = 5000 // more than one chunk
	data := bytes.TrimSuffix(remoteTranscriptLines(0, lines), []byte("\n"))
	host := &remoteTranscriptHost{data: data, gate: make(chan struct{}), held: make(chan struct{}, 1)}
	h, source := newRemoteHostTest(t, host)
	source.endedKey = source.liveKey + "|1"
	first := readInBackground(context.Background(), h, source)
	host.waitHeld(t)
	second := readInBackground(context.Background(), h, source)
	waitUntil(t, "both requests", func() bool { return h.remoteReadWaiters() == 2 })
	close(host.gate)
	for _, result := range []<-chan remoteReadResult{first, second} {
		if got := <-result; got.err != nil || got.events != lines {
			t.Fatalf("read = %+v", got)
		}
	}
	if events, err := h.readRemoteEvents(context.Background(), source); err != nil || len(events) != lines {
		t.Fatalf("read once complete: %d events, err %v", len(events), err)
	}
	if opens, _ := host.stats(); opens != 1 {
		t.Fatalf("the file was opened %d times", opens)
	}

	// The session is resumed: its last line, taken without an ending, goes on.
	source.endedKey = ""
	host.set(append(bytes.Clone(data[:len(data)-1]), append([]byte(`,"extra":1}`+"\n"), remoteTranscriptLines(lines, lines+1)...)...))
	events, err := h.readRemoteEvents(context.Background(), source)
	if err != nil || len(events) != lines+1 || events[lines].UUID != "u"+strconv.Itoa(lines) {
		t.Fatalf("resumed session: %d events, err %v", len(events), err)
	}
}

package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	"openpoet/internal/session"
)

func newRemoteTranscriptTest(t *testing.T) (*database.DB, *database.Session) {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "openpoet-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	project := &database.Project{
		Name: "remote-transcript-test", Path: "/Users/someone/project", Type: "remote",
		Backend: string(session.BackendClaudeCode), BackendConfig: "{}",
	}
	if err := db.CreateProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	sess := &database.Session{
		ID: "remote-session", ProjectID: project.ID, Status: "running", StartTime: time.Now(),
		Backend: string(session.BackendClaudeCode), Model: "default", Effort: "default", Harness: "claude_code",
	}
	if err := db.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	return db, sess
}

func TestEndedRemoteTranscriptIsServedFromCache(t *testing.T) {
	db, sess := newRemoteTranscriptTest(t)
	h := NewStructuredViewHandler(db, nil, nil)
	ctx := context.Background()

	source, reason := h.resolveJSONLSourceContext(ctx, sess.ID)
	if reason != "" || !source.isRemote || source.endedKey != "" {
		t.Fatalf("running remote session: source=%+v reason=%q (a live transcript must never be cached)", source, reason)
	}

	if err := db.EndSession(ctx, sess.ID, "error"); err != nil {
		t.Fatal(err)
	}
	source, _ = h.resolveJSONLSourceContext(ctx, sess.ID)
	if source.endedKey == "" {
		t.Fatal("ended remote session has no cache key")
	}
	cached, _ := (*jsonlview.Transcript)(nil).Append([]byte(remoteTranscriptLine("u1", "hi")), true)
	h.cacheRemoteTranscript(source.endedKey, "", cached)

	// The project has no reachable host: only the cache can answer.
	events, reason, err := h.ReadSessionTranscript(ctx, sess.ID)
	if err != nil || reason != "" || len(events) != 1 || events[0].UUID != "u1" {
		t.Fatalf("cached read events=%v reason=%q err=%v", events, reason, err)
	}
}

// countingReaderAt records every ReadAt so a test can see what was fetched.
type countingReaderAt struct {
	data  []byte
	reads [][2]int64 // offset, length
}

func (r *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.reads = append(r.reads, [2]int64{off, int64(len(p))})
	return bytes.NewReader(r.data).ReadAt(p, off)
}

func remoteTranscriptLine(uuid, text string) string {
	return `{"type":"user","uuid":"` + uuid + `","timestamp":"2026-07-05T12:00:00Z","sessionId":"s1","message":{"role":"user","content":"` + text + `"}}` + "\n"
}

func ignoreProgress(*jsonlview.Transcript) {}

// A long remote transcript used to be re-read whole, through a 64 KiB buffer,
// on every call (one network round trip per buffer). Each read must now fetch
// only the bytes appended since the last one and the few it compares, in a single ReadAt that the SFTP
// client can split into concurrent requests.
func TestRemoteTranscriptReadFetchesOnlyAppendedBytes(t *testing.T) {
	var data strings.Builder
	for i := 0; i < 2000; i++ {
		data.WriteString(remoteTranscriptLine(fmt.Sprintf("u%d", i), strings.Repeat("x", 100)))
	}
	file := &countingReaderAt{data: []byte(data.String())}
	first, err := readTranscriptIncrement(file, int64(len(file.data)), nil, false, ignoreProgress)
	if err != nil || len(first.Events()) != 2000 {
		t.Fatalf("first read: %d events, err %v", len(first.Events()), err)
	}
	if len(file.reads) != 1 || file.reads[0] != [2]int64{0, int64(len(file.data))} {
		t.Fatalf("first read must fetch the file in one ReadAt: %v", file.reads)
	}

	appended := remoteTranscriptLine("new", "later")
	partial := `{"type":"user","uuid":"half"`
	previousSize := int64(len(file.data))
	file.data = append(file.data, appended+partial...)
	file.reads = nil
	second, err := readTranscriptIncrement(file, int64(len(file.data)), first, false, ignoreProgress)
	if err != nil || len(second.Events()) != 2001 || second.Events()[2000].UUID != "new" {
		t.Fatalf("second read: %d events, err %v", len(second.Events()), err)
	}
	var fetched int64
	for _, read := range file.reads {
		fetched += read[1]
	}
	if fetched > int64(len(appended)+len(partial)+transcriptOverlap) {
		t.Fatalf("second read fetched %d bytes for %d appended: %v", fetched, len(appended)+len(partial), file.reads)
	}
	if second.Offset() != previousSize+int64(len(appended)) {
		t.Fatalf("offset %d must stop before the partial line", second.Offset())
	}
	if len(first.Events()) != 2000 {
		t.Fatal("the earlier transcript changed")
	}
}

func TestRemoteTranscriptReadRereadsARewrittenFile(t *testing.T) {
	original := &countingReaderAt{data: []byte(remoteTranscriptLine("a", "one") + remoteTranscriptLine("b", "two"))}
	first, err := readTranscriptIncrement(original, int64(len(original.data)), nil, false, ignoreProgress)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"shorter":            remoteTranscriptLine("c", "three"),
		"moved line ending":  remoteTranscriptLine("d", "fourfourfour") + remoteTranscriptLine("e", "five"),
		"longer, same lines": remoteTranscriptLine("a", "one") + remoteTranscriptLine("x", "two") + remoteTranscriptLine("c", "3"),
	} {
		file := &countingReaderAt{data: []byte(content)}
		dropped := false
		got, err := readTranscriptIncrement(file, int64(len(content)), first, false, func(partial *jsonlview.Transcript) { dropped = partial == nil })
		want, _ := jsonlview.ParseReader(strings.NewReader(content))
		if err != nil || !dropped || !reflect.DeepEqual(got.Events(), want) {
			t.Fatalf("%s: a rewritten file was resumed (dropped %v, err %v)", name, dropped, err)
		}
	}
	// Not being able to look is not the same as a rewritten file.
	for _, lost := range []error{errors.New("connection lost"), io.EOF} { // SSH reports a closed channel as EOF
		_, err := readTranscriptIncrement(failingReaderAt{lost}, int64(len(original.data)), first, false, func(*jsonlview.Transcript) {
			t.Fatal("a connection failure was taken for a rewritten file")
		})
		if err == nil || err == io.EOF {
			t.Fatalf("connection failure (%v) read as %v", lost, err)
		}
	}
}

// A line cut out of the file during the transfer moves what follows it: what
// was already received must not be joined to it.
func TestRemoteTranscriptCutDuringTheReadIsReadAgain(t *testing.T) {
	var lines []string
	for i := 0; i < 2500; i++ {
		lines = append(lines, remoteTranscriptLine(fmt.Sprintf("u%d", i), strings.Repeat("x", 1000)))
	}
	file := &countingReaderAt{data: []byte(strings.Join(lines, ""))}
	after := strings.Join(lines[1:], "")
	var kept *jsonlview.Transcript
	_, err := readTranscriptIncrement(file, int64(len(file.data)), nil, false, func(partial *jsonlview.Transcript) {
		kept, file.data = partial, []byte(after)
	})
	if err == nil {
		t.Fatal("the file ended before the size it had, and the read did not fail")
	}
	got, err := readTranscriptIncrement(file, int64(len(after)), kept, false, ignoreProgress)
	want, _ := jsonlview.ParseReader(strings.NewReader(after))
	if err != nil || !reflect.DeepEqual(got.Events(), want) {
		t.Fatalf("read after the cut: %d events, want %d, err %v", len(got.Events()), len(want), err)
	}
}

type failingReaderAt struct{ err error }

func (r failingReaderAt) ReadAt([]byte, int64) (int, error) { return 0, r.err }

// A transfer cut in the middle of a chunk keeps the whole lines that arrived.
func TestRemoteTranscriptReadResumesAfterACut(t *testing.T) {
	var data strings.Builder
	for i := 0; data.Len() < 2*remoteTranscriptChunk+remoteTranscriptChunk/2; i++ {
		data.WriteString(remoteTranscriptLine(fmt.Sprintf("u%d", i), strings.Repeat("x", 5000)))
	}
	// One line longer than a chunk must not stop the read.
	data.WriteString(remoteTranscriptLine("long", strings.Repeat("y", remoteTranscriptChunk+100)))
	data.WriteString(remoteTranscriptLine("last", "bye"))
	raw := []byte(data.String())
	want, err := jsonlview.ParseReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}

	var kept *jsonlview.Transcript
	keep := func(partial *jsonlview.Transcript) { kept = partial }
	cut := remoteTranscriptChunk + remoteTranscriptChunk/3
	got, err := readTranscriptIncrement(cutReaderAt{raw, int64(cut)}, int64(len(raw)), nil, false, keep)
	if err == nil || got != nil {
		t.Fatal("a cut read must fail, not return a part of the transcript")
	}
	if missed := int64(cut) - kept.Offset(); missed < 0 || missed > 6000 {
		t.Fatalf("kept %d of the %d bytes received", kept.Offset(), cut)
	}
	file := &countingReaderAt{data: raw}
	got, err = readTranscriptIncrement(file, int64(len(raw)), kept, false, ignoreProgress)
	if err != nil || !reflect.DeepEqual(got.Events(), want) {
		t.Fatalf("resumed read: %d events, want %d, err %v", len(got.Events()), len(want), err)
	}
	if want := kept.Offset() - transcriptOverlap; file.reads[0][0] != want {
		t.Fatalf("resumed at %d, want %d", file.reads[0][0], want)
	}
}

// cutReaderAt loses the connection at byte limit.
type cutReaderAt struct {
	data  []byte
	limit int64
}

func (r cutReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := bytes.NewReader(r.data[:r.limit]).ReadAt(p, off)
	if err != nil {
		err = errors.New("connection lost")
	}
	return n, err
}

func TestRemoteTranscriptFinalReadParsesUnterminatedLastLine(t *testing.T) {
	line := strings.TrimSuffix(remoteTranscriptLine("last", "bye"), "\n")
	file := &countingReaderAt{data: []byte(line)}
	got, err := readTranscriptIncrement(file, int64(len(file.data)), nil, true, ignoreProgress)
	if err != nil || len(got.Events()) != 1 {
		t.Fatalf("final read: %+v err %v", got.Events(), err)
	}
	empty, err := readTranscriptIncrement(&countingReaderAt{}, 0, nil, true, ignoreProgress)
	if err != nil || empty == nil || len(empty.Events()) != 0 {
		t.Fatalf("empty final read: %+v err %v", empty, err)
	}
}

func TestRemoteTranscriptCacheKeepsLongestAndIsBounded(t *testing.T) {
	h := NewStructuredViewHandler(nil, nil, nil)
	parse := func(data string) *jsonlview.Transcript {
		transcript, err := (*jsonlview.Transcript)(nil).Append([]byte(data), false)
		if err != nil {
			t.Fatal(err)
		}
		return transcript
	}
	store := func(key string, transcript *jsonlview.Transcript) {
		h.cacheRemoteTranscript(key, "/x.jsonl", transcript)
	}
	lookup := func(key, remotePath string) *jsonlview.Transcript {
		h.transcriptMu.Lock()
		defer h.transcriptMu.Unlock()
		return h.cachedRemoteTranscriptLocked(key, remotePath)
	}
	held := func(key string) *jsonlview.Transcript { return lookup(key, "/x.jsonl") }

	long := parse(remoteTranscriptLine("a", "1") + remoteTranscriptLine("b", "2"))
	short := parse(remoteTranscriptLine("a", "1"))
	h.cacheRemoteTranscript("s|p", "/before.jsonl", short)
	store("s|p", long)
	if lookup("s|p", "/before.jsonl") != short {
		t.Fatal("a transcript replaced the one at another path")
	}
	store("s|p", short) // a slower concurrent read
	if held("s|p") != long {
		t.Fatal("a shorter concurrent read replaced the cached transcript")
	}
	if lookup("s|p", "/other.jsonl") != nil {
		t.Fatal("a transcript at another path must not be reused")
	}
	// Many small transcripts fit; the limit is the memory they hold.
	for i := 0; i < 100; i++ {
		store(fmt.Sprintf("k%d", i), short)
	}
	if held("s|p") != long || held("k0") == nil {
		t.Fatal("small transcripts were evicted")
	}
	// Even one without a single event takes memory.
	if empty := parse(`{"type":"file-history-snapshot"}` + "\n"); len(empty.Events()) != 0 || empty.MemorySize() == 0 {
		t.Fatalf("size of a transcript without events: %d", empty.MemorySize())
	}

	h.remoteTranscriptBytes = 300_000
	big := parse(remoteTranscriptLine("b", strings.Repeat("x", 120_000)))
	store("big1", big)
	store("big2", big)
	if held("big1") != big { // now big2 is the least recently used
		t.Fatal("transcripts within the limit were evicted")
	}
	store("k0", short)
	store("big3", big)
	if held("big2") != nil || held("big1") == nil || held("k0") == nil || held("big3") == nil {
		t.Fatal("the least recently used transcripts must be evicted, and only them")
	}
	// Above the limit alone, it is still kept: otherwise it could never be resumed.
	huge := parse(remoteTranscriptLine("b", strings.Repeat("x", 300_000)))
	store("huge", huge)
	if held("huge") != huge || len(h.remoteTranscripts) != 1 {
		t.Fatalf("cache holds %d transcripts beside a huge one", len(h.remoteTranscripts))
	}
	h.dropRemoteTranscript("huge", big) // replaced meanwhile
	if held("huge") != huge {
		t.Fatal("dropping a stale transcript removed its replacement")
	}
	store("huge ended", huge) // the same content under its other key
	h.remoteTranscriptBytes = maxRemoteTranscriptBytes
	store("huge", huge)
	h.dropRemoteTranscript("huge", huge)
	if held("huge") != nil || held("huge ended") != huge {
		t.Fatal("dropping must remove the transcript from that key only")
	}
}

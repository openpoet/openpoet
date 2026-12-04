package handlers

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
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
	cached := []*jsonlview.SessionEvent{{Type: "user", UUID: "u1"}}
	h.cacheEndedTranscript(source.endedKey, cached)

	// The project has no reachable host: only the cache can answer.
	events, reason, err := h.ReadSessionTranscript(ctx, sess.ID)
	if err != nil || reason != "" || len(events) != 1 || events[0].UUID != "u1" {
		t.Fatalf("cached read events=%v reason=%q err=%v", events, reason, err)
	}
}

func TestEndedTranscriptCacheIsBounded(t *testing.T) {
	h := NewStructuredViewHandler(nil, nil, nil)
	for i := 0; i <= maxEndedTranscripts; i++ {
		h.cacheEndedTranscript(string(rune('a'+i)), []*jsonlview.SessionEvent{})
	}
	if len(h.endedTranscripts) != maxEndedTranscripts {
		t.Fatalf("cache holds %d transcripts", len(h.endedTranscripts))
	}
	if _, ok := h.cachedEndedTranscript("a"); ok {
		t.Fatal("oldest transcript was not evicted")
	}
	if _, ok := h.cachedEndedTranscript(string(rune('a' + maxEndedTranscripts))); !ok {
		t.Fatal("newest transcript missing")
	}
	h.cacheEndedTranscript("", []*jsonlview.SessionEvent{})
	if _, ok := h.cachedEndedTranscript(""); ok {
		t.Fatal("a session without an ended key was cached")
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

// A long remote transcript used to be re-read whole, through a 64 KiB buffer,
// on every call (one network round trip per buffer). Each read must now fetch
// only the bytes appended since the last one, in a single ReadAt that the SFTP
// client can split into concurrent requests.
func TestRemoteTranscriptReadFetchesOnlyAppendedBytes(t *testing.T) {
	var data strings.Builder
	for i := 0; i < 2000; i++ {
		data.WriteString(remoteTranscriptLine(fmt.Sprintf("u%d", i), strings.Repeat("x", 100)))
	}
	file := &countingReaderAt{data: []byte(data.String())}
	first, err := readTranscriptIncrement(file, int64(len(file.data)), nil, false)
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
	second, err := readTranscriptIncrement(file, int64(len(file.data)), first, false)
	if err != nil || len(second.Events()) != 2001 || second.Events()[2000].UUID != "new" {
		t.Fatalf("second read: %d events, err %v", len(second.Events()), err)
	}
	var fetched int64
	for _, read := range file.reads {
		fetched += read[1]
	}
	if fetched > int64(len(appended)+len(partial))+1 {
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
	first, err := readTranscriptIncrement(original, int64(len(original.data)), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	shorter := &countingReaderAt{data: []byte(remoteTranscriptLine("c", "three"))}
	got, err := readTranscriptIncrement(shorter, int64(len(shorter.data)), first, false)
	if err != nil || len(got.Events()) != 1 || got.Events()[0].UUID != "c" {
		t.Fatalf("shrunk file: %+v err %v", got.Events(), err)
	}
	// Same length or longer, but the line boundary moved: also a new file.
	moved := &countingReaderAt{data: []byte(remoteTranscriptLine("d", "fourfourfour") + remoteTranscriptLine("e", "five"))}
	got, err = readTranscriptIncrement(moved, int64(len(moved.data)), first, false)
	if err != nil || len(got.Events()) != 2 || got.Events()[0].UUID != "d" {
		t.Fatalf("rewritten file: %+v err %v", got.Events(), err)
	}
}

func TestRemoteTranscriptFinalReadParsesUnterminatedLastLine(t *testing.T) {
	line := strings.TrimSuffix(remoteTranscriptLine("last", "bye"), "\n")
	file := &countingReaderAt{data: []byte(line)}
	got, err := readTranscriptIncrement(file, int64(len(file.data)), nil, true)
	if err != nil || len(got.Events()) != 1 {
		t.Fatalf("final read: %+v err %v", got.Events(), err)
	}
	empty, err := readTranscriptIncrement(&countingReaderAt{}, 0, nil, true)
	if err != nil || empty == nil || len(empty.Events()) != 0 {
		t.Fatalf("empty final read: %+v err %v", empty, err)
	}
}

func TestLiveTranscriptCacheKeepsLongestAndIsBounded(t *testing.T) {
	h := NewStructuredViewHandler(nil, nil, nil)
	long, _ := (*jsonlview.Transcript)(nil).Append([]byte(remoteTranscriptLine("a", "1")+remoteTranscriptLine("b", "2")), false)
	short, _ := (*jsonlview.Transcript)(nil).Append([]byte(remoteTranscriptLine("a", "1")), false)
	h.cacheLiveTranscript("s|p", "/x.jsonl", long)
	h.cacheLiveTranscript("s|p", "/x.jsonl", short) // a slower concurrent read
	if got := h.cachedLiveTranscript("s|p", "/x.jsonl"); got != long {
		t.Fatal("a shorter concurrent read replaced the cached transcript")
	}
	if h.cachedLiveTranscript("s|p", "/other.jsonl") != nil {
		t.Fatal("a transcript at another path must not be reused")
	}
	for i := 0; i < maxLiveTranscripts; i++ {
		h.cacheLiveTranscript(fmt.Sprintf("k%d", i), "/x.jsonl", short)
	}
	if len(h.liveTranscripts) != maxLiveTranscripts || h.cachedLiveTranscript("s|p", "/x.jsonl") != nil {
		t.Fatalf("cache holds %d transcripts; oldest must be evicted", len(h.liveTranscripts))
	}
	h.dropLiveTranscript("k0")
	if h.cachedLiveTranscript("k0", "/x.jsonl") != nil {
		t.Fatal("dropped transcript still cached")
	}
}

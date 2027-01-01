package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"openpoet/internal/files"
	"openpoet/internal/jsonlview"
)

const (
	// remoteTranscriptChunk is how much of a remote transcript is fetched and
	// kept at a time. It spans many SFTP packets, which the client requests
	// concurrently, so the extra round trip per chunk costs little. One chunk
	// has to arrive within remoteReadStall, which 50 KB/s is enough for.
	remoteTranscriptChunk = 1 << 20
	// transcriptOverlap is how much of what was read is compared again.
	transcriptOverlap = 1024
	// maxRemoteTranscriptBytes bounds the memory held by remoteTranscripts. A
	// parsed transcript takes about a third of its file.
	maxRemoteTranscriptBytes = 256 << 20
)

// remoteTranscript is what was read of a session's transcript. A session has two
// that never replace each other:
//   - under its liveKey and remotePath, the complete lines read so far, which
//     the next read resumes;
//   - under its endedKey, without a path, the whole transcript once the session
//     ended. It no longer changes, and needs no connection to be served.
type remoteTranscript struct {
	key        string
	remotePath string
	transcript *jsonlview.Transcript
}

// remoteTranscriptRead is one read of a remote transcript, shared by every
// request that waits for it.
type remoteTranscriptRead struct {
	cancel context.CancelFunc
	once   sync.Once
	done   chan struct{} // closed once events and err are set
	events []*jsonlview.SessionEvent
	err    error

	// Guarded by StructuredViewHandler.transcriptMu.
	waiters int
	sized   bool // the file is being looked at: later bytes are not covered
}

// readRemoteEvents reads the session's JSONL from a remote host via SFTP,
// fetching only the bytes appended since the previous read of the session.
// Simultaneous requests for a transcript share one read, which goes on while
// somebody waits for it. A read cut short returns an error, never a part of
// the transcript, and the next one resumes where it stopped.
func (h *StructuredViewHandler) readRemoteEvents(ctx context.Context, source *jsonlSource) ([]*jsonlview.SessionEvent, error) {
	key := source.liveKey + "|" + source.endedKey
	waited := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h.transcriptMu.Lock()
		if source.endedKey != "" {
			if transcript := h.cachedRemoteTranscriptLocked(source.endedKey, ""); transcript != nil {
				h.transcriptMu.Unlock()
				return transcript.Events(), nil
			}
		}
		read := h.remoteReads[key]
		// What was written just before this request may be missing from a read
		// that already looked at the file: wait for it, then read what is new.
		// Any read found after that began after this request. The transcript
		// of an ended session no longer grows.
		late := read != nil && read.sized && !waited && source.endedKey == ""
		if read == nil {
			read = h.startRemoteReadLocked(key, source)
		}
		read.waiters++
		h.transcriptMu.Unlock()

		select {
		case <-read.done:
			if late && read.err == nil {
				waited = true
				continue
			}
			return read.events, read.err
		case <-ctx.Done():
			h.transcriptMu.Lock()
			read.waiters--
			abandoned := read.waiters == 0
			if abandoned && h.remoteReads[key] == read {
				delete(h.remoteReads, key) // nobody may join it from here on
			}
			h.transcriptMu.Unlock()
			if abandoned {
				h.finishRemoteRead(key, read, nil, ctx.Err())
			}
			return nil, ctx.Err()
		}
	}
}

func (h *StructuredViewHandler) startRemoteReadLocked(key string, source *jsonlSource) *remoteTranscriptRead {
	ctx, cancel := context.WithCancel(context.Background())
	read := &remoteTranscriptRead{cancel: cancel, done: make(chan struct{})}
	h.remoteReads[key] = read
	stall := h.remoteReadStall
	// A read that stops advancing fails, so that a dead connection does not
	// hold the requests that keep joining it.
	stalled := time.AfterFunc(stall, func() {
		h.finishRemoteRead(key, read, nil, fmt.Errorf("the remote host stopped answering: %w", context.DeadlineExceeded))
	})
	go func() {
		defer stalled.Stop()
		events, err := h.fetchRemoteEvents(ctx, source, func() {
			h.transcriptMu.Lock()
			read.sized = true
			h.transcriptMu.Unlock()
		}, func() { stalled.Reset(stall) })
		h.finishRemoteRead(key, read, events, err)
	}()
	return read
}

// finishRemoteRead settles read with the first outcome it is given and closes
// its connection.
func (h *StructuredViewHandler) finishRemoteRead(key string, read *remoteTranscriptRead, events []*jsonlview.SessionEvent, err error) {
	read.once.Do(func() {
		h.transcriptMu.Lock()
		if h.remoteReads[key] == read {
			delete(h.remoteReads, key)
		}
		h.transcriptMu.Unlock()
		read.events, read.err = events, err
		read.cancel()
		close(read.done)
	})
}

// fetchRemoteEvents connects to the host and brings the session's transcript
// up to date. Canceling ctx closes the connection, aborting the transfer. It
// calls sizing right before looking at the file and advanced after each part
// received.
func (h *StructuredViewHandler) fetchRemoteEvents(ctx context.Context, source *jsonlSource, sizing, advanced func()) ([]*jsonlview.SessionEvent, error) {
	fm := files.NewRemoteFileManager(source.project, h.decryptFunc)
	connector := fm.NewSFTPConnector()

	sshClient, sftpClient, err := connector.Connect()
	if err != nil {
		return nil, err
	}
	defer sftpClient.Close()
	defer sshClient.Close()
	stop := context.AfterFunc(ctx, func() { _ = sshClient.Close() })
	defer stop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	remotePath, err := remoteJSONLPath(sshClient, sftpClient, source)
	if err != nil {
		return nil, err
	}

	sizing()
	file, err := sftpClient.Open(remotePath)
	if errors.Is(err, os.ErrNotExist) {
		log.Printf("[StructuredView] No transcript yet for session %s at %s", source.sessionID, remotePath)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open remote transcript: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	h.transcriptMu.Lock()
	cached := h.cachedRemoteTranscriptLocked(source.liveKey, remotePath)
	h.transcriptMu.Unlock()
	stored := cached
	received := advancingReaderAt{file, advanced}
	transcript, err := readTranscriptIncrement(received, info.Size(), cached, source.endedKey != "", func(partial *jsonlview.Transcript) {
		if partial == nil {
			h.dropRemoteTranscript(source.liveKey, stored)
			return
		}
		h.cacheRemoteTranscript(source.liveKey, remotePath, partial)
		stored = partial
	})
	if err != nil {
		return nil, err
	}
	if source.endedKey != "" {
		h.cacheRemoteTranscript(source.endedKey, "", transcript)
	} else {
		h.cacheRemoteTranscript(source.liveKey, remotePath, transcript)
	}
	return transcript.Events(), nil
}

// advancingReaderAt reports each read that receives something.
type advancingReaderAt struct {
	io.ReaderAt
	advanced func()
}

func (r advancingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	if n > 0 {
		r.advanced()
	}
	return n, err
}

// readTranscriptIncrement brings prev up to the first size bytes of file,
// reading only what follows prev's offset. Each chunk is fetched with a single
// ReadAt, which the SFTP client splits into concurrent requests: reading the
// file through a small buffer costs one network round trip per buffer and is
// an order of magnitude slower on long transcripts.
//
// Claude Code appends lines and at times cuts some out, which moves what comes
// after them. So each chunk starts with the last bytes already read, and when
// they are not there anymore the file is read again from the start. A line
// replaced by another of the same length further back would not be noticed.
//
// progress receives the transcript as it grows, including what arrived of a
// chunk that failed, but not the complete one: it is a part, good only as the
// prev of another call. It receives nil when what it got before, or prev, is no
// longer what the file holds.
func readTranscriptIncrement(file io.ReaderAt, size int64, prev *jsonlview.Transcript, final bool, progress func(*jsonlview.Transcript)) (*jsonlview.Transcript, error) {
	if size < prev.Offset() {
		progress(nil)
		prev = nil
	}
	if final && size == 0 {
		return (*jsonlview.Transcript)(nil).Append(nil, true)
	}
	current, position := prev, prev.Offset()
	known := prev.Tail()   // the bytes before position
	var unparsed []byte    // a line whose end has not arrived yet
	checked := prev == nil // even with nothing to add, prev is compared once
	for !checked || position < size {
		checked = true
		// The overlap is part of the chunk, which stays a multiple of the SFTP
		// packet: for a shorter last one a whole packet is still sent.
		block := make([]byte, min(int64(len(known))+size-position, remoteTranscriptChunk))
		n, readErr := file.ReadAt(block, position-int64(len(known)))
		if n == len(block) {
			readErr = nil
		} else if readErr == nil || readErr == io.EOF {
			// The file was long enough a moment ago, and a closed connection
			// also reads as io.EOF.
			readErr = io.ErrUnexpectedEOF
		}
		if n < len(known) {
			return nil, readErr
		}
		if !bytes.Equal(block[:len(known)], known) {
			progress(nil)
			current, position, known, unparsed = nil, 0, nil, nil
			continue
		}
		received := block[len(known):n]
		position += int64(len(received))
		known = bytes.Clone(block[max(0, n-transcriptOverlap):n])

		data := slices.Concat(unparsed, received)
		before := current.Offset()
		next, err := current.Append(data, final && readErr == nil && position == size)
		if err != nil {
			return nil, err
		}
		current, unparsed = next, data[next.Offset()-before:]
		if current != nil && len(received) > 0 && (readErr != nil || position < size) {
			progress(current)
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	return current, nil
}

// cachedRemoteTranscriptLocked returns the transcript held under key, or nil,
// and counts that as a use of it.
func (h *StructuredViewHandler) cachedRemoteTranscriptLocked(key, remotePath string) *jsonlview.Transcript {
	for i, entry := range h.remoteTranscripts {
		if entry.key == key && entry.remotePath == remotePath {
			h.remoteTranscripts = append(slices.Delete(h.remoteTranscripts, i, i+1), entry)
			return entry.transcript
		}
	}
	return nil
}

// cacheRemoteTranscript stores a transcript, or a part of it to resume from,
// unless a concurrent read already stored more of it. The most recently used
// entries that fit in remoteTranscriptBytes are kept, and always the last one:
// without it, a transcript above the limit would be read from the start every
// time.
func (h *StructuredViewHandler) cacheRemoteTranscript(key, remotePath string, transcript *jsonlview.Transcript) {
	if transcript == nil {
		return
	}
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	for i, entry := range h.remoteTranscripts {
		if entry.key != key || entry.remotePath != remotePath {
			continue
		}
		if entry.transcript.Offset() > transcript.Offset() {
			return
		}
		h.remoteTranscripts = slices.Delete(h.remoteTranscripts, i, i+1)
		break
	}
	h.remoteTranscripts = append(h.remoteTranscripts, remoteTranscript{key: key, remotePath: remotePath, transcript: transcript})
	var held int64
	for i := len(h.remoteTranscripts) - 1; i >= 0; i-- {
		held += h.remoteTranscripts[i].transcript.MemorySize()
		if held > h.remoteTranscriptBytes && i < len(h.remoteTranscripts)-1 {
			h.remoteTranscripts = slices.Delete(h.remoteTranscripts, 0, i+1)
			break
		}
	}
}

// dropRemoteTranscript removes stale from key, but not what a concurrent read
// stored in its place.
func (h *StructuredViewHandler) dropRemoteTranscript(key string, stale *jsonlview.Transcript) {
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	h.remoteTranscripts = slices.DeleteFunc(h.remoteTranscripts, func(entry remoteTranscript) bool {
		return entry.key == key && entry.transcript == stale
	})
}

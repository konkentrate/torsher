//go:build rasterbar

package rasterbar

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"sync"
	"time"
)

// streamReadahead is the byte window kept ahead of the read position.
var streamReadahead int64 = 16 << 20

// streamReadTimeout is how long a single Read waits for its pieces. A stalled
// read must not keep the HTTP response open forever: the player restarts the
// stream from a fresh session instead.
var streamReadTimeout = 30 * time.Second

// streamReader streams one file: pieces around the position get a short
// deadline, a wider window gets deadlines spaced further out, and reads block
// until the piece under the cursor is on disk.
type streamReader struct {
	api        *api
	t          *torrent
	file       torrentFile
	window     int64
	pos        int64
	mu         sync.Mutex
	closed     bool
	lastEnsure time.Time
}

func (a *api) newStreamReader(ctx context.Context, t *torrent, file torrentFile, window int64) (*streamReader, error) {
	r := &streamReader{api: a, t: t, file: file, window: max(window, 0)}
	a.mu.Lock()
	t.readers++
	resume := t.pausedBySeed
	if resume {
		t.pausedBySeed = false
	}
	// Watching is an explicit request and preempts the active-download queue.
	queued := t.queued
	t.queued = false
	a.mu.Unlock()
	if queued {
		a.applyPolicy(t)
	}
	if resume {
		a.resumeHandle(t)
	}
	// libtorrent stores pieces of files at priority 0 in a hidden part file;
	// giving the streamed file priority 1 writes them straight to its path, so
	// playback can read partial data at the same path the anacrolix engine uses.
	a.sess.SetFilePriority(t.id, file.Index, 1)
	go func() {
		<-ctx.Done()
		_ = r.Close()
	}()
	return r, nil
}

func (r *streamReader) ensure(deadlineMs int) {
	r.api.sess.EnsurePieces(r.t.id, r.wantedPieces(), deadlineMs)
}

// pieces covers want bytes of the file from pos. Positions are relative to the
// file, while libtorrent piece indices count from the first piece of the
// torrent: the file's own offset must be added, or every file but the first
// one waits on and prioritizes the pieces of the files before it.
func (r *streamReader) pieces(pos, want int64) (int, int) {
	pieceLength := r.t.info.PieceLength
	if pieceLength <= 0 || want <= 0 || pos < 0 || pos >= r.file.Length {
		return 0, -1
	}
	want = min(want, r.file.Length-pos)
	first := r.file.Offset + pos
	last := first + want - 1
	return int(first / pieceLength), int(last / pieceLength)
}

func (r *streamReader) wantedPieces() []int {
	r.mu.Lock()
	pos := r.pos
	r.mu.Unlock()
	// Readahead plus the explicit window; the first pieces are the most urgent.
	first, last := r.pieces(pos, max(streamReadahead, r.window))
	if last < first {
		return nil
	}
	pieces := make([]int, 0, last-first+1)
	for piece := first; piece <= last; piece++ {
		pieces = append(pieces, piece)
	}
	return pieces
}

func (r *streamReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	pos := r.pos
	r.mu.Unlock()
	if pos >= r.file.Length {
		return 0, io.EOF
	}
	want := int64(len(p))
	if remain := r.file.Length - pos; want > remain {
		want = remain
	}
	if want <= 0 {
		return 0, io.EOF
	}
	deadline := time.Now().Add(streamReadTimeout)
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		current := r.pos
		pos = current
		r.mu.Unlock()

		if time.Since(r.lastEnsure) > time.Second {
			r.ensure(0)
			r.lastEnsure = time.Now()
		}
		ready := true
		first, last := r.pieces(pos, want)
		for piece := first; piece <= last; piece++ {
			if !r.api.sess.HavePiece(r.t.id, piece) {
				ready = false
				break
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			return 0, errors.New("piece deadline missed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	file, err := os.OpenFile(r.file.Abs, os.O_RDONLY, 0o644)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	n, err := file.ReadAt(p[:want], pos)
	if errors.Is(err, io.EOF) && int64(n) == want {
		err = nil
	}
	if err != nil {
		return n, err
	}
	r.mu.Lock()
	r.pos += int64(n)
	r.mu.Unlock()
	return n, nil
}

func (r *streamReader) Seek(offset int64, whence int) (int64, error) {
	r.mu.Lock()
	base := int64(0)
	switch whence {
	case io.SeekCurrent:
		base = r.pos
	case io.SeekEnd:
		base = r.file.Length
	case io.SeekStart:
		base = 0
	default:
		r.mu.Unlock()
		return 0, errors.New("invalid whence")
	}
	pos := base + offset
	if pos < 0 {
		r.mu.Unlock()
		return 0, errors.New("negative position")
	}
	r.pos = min(pos, r.file.Length)
	current := r.pos
	r.mu.Unlock()
	r.ensure(0)
	r.lastEnsure = time.Now()
	return current, nil
}

func (r *streamReader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()
	r.api.mu.Lock()
	r.t.readers--
	readers := r.t.readers
	r.api.mu.Unlock()
	if readers <= 0 {
		// Deadlines live on the torrent, not on the reader: another episode of
		// the same season pack may already be streaming here.
		r.api.sess.ClearDeadlines(r.t.id)
		// Stop downloading the file once playback ends, unless it was
		// explicitly selected for a full download.
		saved := r.api.savedOf(r.t)
		priority := 0
		if slices.Contains(saved.Selected, r.file.Index) || saved.Private {
			priority = 1
		}
		r.api.sess.SetFilePriority(r.t.id, r.file.Index, priority)
		r.api.enforceSeeding()
	}
	return nil
}

var errAdmission = errors.New("private torrent requires storage admission")

func (a *api) stream(w http.ResponseWriter, r *http.Request) {
	t, ok := a.torrentOf(w, r)
	if !ok {
		return
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 || index >= len(t.files) {
		writeError(w, http.StatusNotFound, "file_not_found", errors.New("file is not in the torrent"))
		return
	}
	saved := a.savedOf(t)
	if saved.AwaitingAdmission {
		writeError(w, http.StatusConflict, "torrent_admission_required", errAdmission)
		return
	}
	window, _ := strconv.ParseInt(r.URL.Query().Get("window"), 10, 64)
	reader, err := a.newStreamReader(r.Context(), t, t.files[index], window)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "storage", err)
		return
	}
	defer reader.Close()
	contentType := mime.TypeByExtension(path.Ext(t.files[index].Path))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, path.Base(t.files[index].Path), time.Time{}, reader)
}

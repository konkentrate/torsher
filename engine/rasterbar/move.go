//go:build rasterbar

package rasterbar

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/sys/unix"
)

const moveSuffix = ".torsher-move"

type moveState struct {
	Dir        string `json:"dir"`
	State      string `json:"state"`
	BytesTotal int64  `json:"bytesTotal"`
	BytesDone  int64  `json:"bytesDone"`
	Error      string `json:"error,omitempty"`
	Kind       string `json:"kind,omitempty"`
}

type moveJob struct {
	mu    sync.Mutex
	state moveState
}

func (j *moveJob) snapshot() moveState {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state
}

func (j *moveJob) update(change func(*moveState)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	change(&j.state)
}

func writeMoving(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "torrent_moving", errors.New("torrent storage is being moved"))
}

func (a *api) moving(hash metainfo.Hash) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	job, ok := a.moves[hash]
	if !ok {
		return false
	}
	return job.snapshot().State == "running"
}

func (a *api) startMove(w http.ResponseWriter, r *http.Request) {
	t, ok := a.torrentOf(w, r)
	if !ok {
		return
	}
	var body struct {
		Dir string `json:"dir"`
	}
	if err := decodeJSON(r, &body, 1<<10); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_dir", err)
		return
	}
	if body.Dir == "" || !filepath.IsAbs(body.Dir) {
		writeError(w, http.StatusBadRequest, "invalid_dir", errors.New("dir must be an absolute path"))
		return
	}
	to := filepath.Clean(body.Dir)
	saved := a.savedOf(t)
	if len(saved.GuardedPaths) > 0 {
		writeError(w, http.StatusConflict, "source_identity_guarded",
			errors.New("Files are protected after maintenance cancellation. Remove the download while keeping files, or use library maintenance after checking the source."))
		return
	}
	if a.maintenanceHolds(t.hash) {
		writeError(w, http.StatusConflict, "maintenance_held", errors.New("library maintenance is running"))
		return
	}

	a.mu.Lock()
	if job, exists := a.moves[t.hash]; exists && job.snapshot().State == "running" {
		a.mu.Unlock()
		writeMoving(w)
		return
	}
	from := t.dir
	if sameDir(from, to) {
		// The same directory under another path (symlink, bind mount): switch
		// the session path without copying or deleting anything.
		_ = a.store.save(t.meta, func(state *savedTorrent) { state.Dir = sessionDir(to, a.downloads) })
		a.mu.Lock()
		t.dir = to
		a.mu.Unlock()
		job := &moveJob{state: moveState{Dir: to, State: "done"}}
		a.moves[t.hash] = job
		a.mu.Unlock()
		writeJSON(w, http.StatusOK, job.snapshot())
		return
	}
	job := &moveJob{state: moveState{Dir: to, State: "running"}}
	a.moves[t.hash] = job
	t.moving = true
	a.mu.Unlock()

	go a.runMove(t, from, to, job)
	writeJSON(w, http.StatusAccepted, job.snapshot())
}

func (a *api) moveStatus(w http.ResponseWriter, r *http.Request) {
	hash, ok := hashOf(w, r)
	if !ok {
		return
	}
	a.mu.Lock()
	job, exists := a.moves[hash]
	a.mu.Unlock()
	if !exists {
		writeError(w, http.StatusNotFound, "move_not_found", errors.New("no move for this torrent"))
		return
	}
	writeJSON(w, http.StatusOK, job.snapshot())
}

func (a *api) runMove(t *torrent, from, to string, job *moveJob) {
	fail := func(kind string, err error) {
		job.update(func(state *moveState) {
			state.State = "failed"
			state.Error = err.Error()
			state.Kind = kind
		})
		a.mu.Lock()
		t.moving = false
		a.mu.Unlock()
	}
	if err := a.store.save(t.meta, func(state *savedTorrent) {
		state.MovingTo = to
		state.Placed = nil
	}); err != nil {
		fail("", err)
		return
	}
	if err := a.detach(t); err != nil {
		_ = a.store.save(t.meta, func(state *savedTorrent) { state.MovingTo = "" })
		a.reattach(t, from)
		fail("", err)
		return
	}

	pairs, total, err := movePairs(from, to, t.info)
	if err != nil {
		a.rollbackMove(t, from, to)
		fail("", err)
		return
	}
	job.update(func(state *moveState) { state.BytesTotal = total })

	for _, pair := range pairs {
		skip, err := placeable(pair.src, pair.dst)
		if err != nil {
			a.rollbackMove(t, from, to)
			kind := ""
			if errors.Is(err, errFileExists) {
				kind = "exists"
			}
			fail(kind, err)
			return
		}
		if skip {
			job.update(func(state *moveState) { state.BytesDone += fileSize(pair.src) })
			continue
		}
		// The journal records only paths this move owns, before they exist:
		// rollback may delete exactly these and nothing else.
		if err := a.store.save(t.meta, func(state *savedTorrent) {
			state.Placed = append(state.Placed, pair.rel)
		}); err != nil {
			a.rollbackMove(t, from, to)
			fail("", err)
			return
		}
		written, err := placeFile(pair.src, pair.dst)
		if err != nil {
			a.rollbackMove(t, from, to)
			kind := ""
			if errors.Is(err, errFileExists) {
				kind = "exists"
			}
			fail(kind, err)
			return
		}
		job.update(func(state *moveState) { state.BytesDone += written })
	}

	if err := a.store.save(t.meta, func(state *savedTorrent) {
		state.Dir = sessionDir(to, a.downloads)
		state.MovingTo = ""
		state.MovedFrom = from
		state.Placed = nil
	}); err != nil {
		a.rollbackMove(t, from, to)
		fail("", err)
		return
	}

	a.reattach(t, to)
	removeMovedSources(from, to, t.info)
	_ = a.store.save(t.meta, func(state *savedTorrent) { state.MovedFrom = "" })
	job.update(func(state *moveState) {
		state.State = "done"
		state.BytesDone = state.BytesTotal
	})
	a.mu.Lock()
	t.moving = false
	a.mu.Unlock()
}

func (a *api) rollbackMove(t *torrent, from, to string) {
	saved := a.savedOf(t)
	for _, rel := range saved.Placed {
		path := filepath.Join(to, rel)
		if insideDir(to, path) {
			_ = os.Remove(path)
			_ = os.Remove(path + moveSuffix)
		}
	}
	_ = a.store.save(t.meta, func(state *savedTorrent) {
		state.MovingTo = ""
		state.Placed = nil
	})
	a.reattach(t, from)
}

// placeable rejects a foreign destination before the move journals ownership,
// and reports an existing hardlink of the source so it is not copied or
// recorded (rollback must never delete it).
func placeable(src, dst string) (bool, error) {
	source, err := os.Lstat(src)
	if err != nil {
		return false, err
	}
	existing, err := os.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if os.SameFile(existing, source) {
		return true, nil
	}
	return false, errFileExists
}

func fileSize(path string) int64 {
	stat, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	return stat.Size()
}

// reattach opens the torrent again at dir, keeping the saved policy. The
// previous entry was removed by detach, so this is a fresh handle.
func (a *api) reattach(t *torrent, dir string) {
	policy := a.savedOf(t)
	entry, err := a.newTorrent(t.meta, t.info, dir, policy)
	if err != nil {
		a.logger.Error("reopen torrent", "infoHash", t.hash.HexString(), "dir", dir, "err", err)
		return
	}
	a.applyPolicy(entry)
}

func (a *api) detach(t *torrent) error {
	a.sess.Pause(t.id, true)
	if !a.sess.RemoveSync(t.id, 30*time.Second) {
		return errors.New("torrent storage has not closed")
	}
	a.mu.Lock()
	a.torrents = removeTorrent(a.torrents, t.hash)
	delete(a.byHash, t.hash)
	a.mu.Unlock()
	return nil
}

func removeTorrent(list []*torrent, hash metainfo.Hash) []*torrent {
	out := list[:0]
	for _, item := range list {
		if item.hash != hash {
			out = append(out, item)
		}
	}
	return out
}

type movePair struct {
	src string
	dst string
	rel string
}

func movePairs(from, to string, info *metainfo.Info) ([]movePair, int64, error) {
	var pairs []movePair
	var total int64
	for _, file := range filesOf(from, info) {
		if !insideDir(from, file.Abs) {
			return nil, 0, fmt.Errorf("file %q is outside the torrent directory", file.Abs)
		}
		dst := filepath.Join(to, file.Path)
		if !insideDir(to, dst) {
			return nil, 0, fmt.Errorf("file %q is outside the target directory", dst)
		}
		stat, err := os.Lstat(file.Abs)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		if !stat.Mode().IsRegular() {
			continue
		}
		pairs = append(pairs, movePair{src: file.Abs, dst: dst, rel: file.Path})
		total += stat.Size()
	}
	return pairs, total, nil
}

// placeFile puts src at dst without ever overwriting a foreign file: a
// hardlink first (same filesystem, instant), sparse copy otherwise.
func placeFile(src, dst string) (int64, error) {
	stat, err := os.Lstat(src)
	if err != nil {
		return 0, err
	}
	if existing, err := os.Lstat(dst); err == nil {
		if os.SameFile(existing, stat) {
			return stat.Size(), nil
		}
		return 0, errFileExists
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	temp := dst + moveSuffix
	_ = os.Remove(temp)
	if err := os.Link(src, temp); err == nil {
		if err := os.Rename(temp, dst); err != nil {
			_ = os.Remove(temp)
			return 0, err
		}
		return stat.Size(), nil
	}
	written, err := copySparseFile(src, temp)
	if err != nil {
		_ = os.Remove(temp)
		return 0, err
	}
	if written != stat.Size() {
		_ = os.Remove(temp)
		return 0, errors.New("copied file has the wrong size")
	}
	if err := os.Rename(temp, dst); err != nil {
		_ = os.Remove(temp)
		return 0, err
	}
	return written, nil
}

var errFileExists = errors.New("file already exists in the new directory")

func copySparseFile(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	stat, err := in.Stat()
	if err != nil {
		return 0, err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	var written int64
	if err := sparseCopy(in, out, stat.Size(), &written); err != nil {
		return 0, err
	}
	if err := out.Sync(); err != nil {
		return 0, err
	}
	return stat.Size(), nil
}

// sparseCopy copies data extents and leaves holes as holes, so a multi-gigabyte
// torrent with a few downloaded pieces does not turn into a dense file.
func sparseCopy(in, out *os.File, size int64, written *int64) error {
	buf := make([]byte, 1<<20)
	offset := int64(0)
	for offset < size {
		data, err := unix.Seek(int(in.Fd()), offset, unix.SEEK_DATA)
		if err != nil {
			if errors.Is(err, unix.ENXIO) {
				break
			}
			if errors.Is(err, unix.EINVAL) {
				// Filesystem without SEEK_DATA: fall back to a dense copy.
				if _, err := in.Seek(0, io.SeekStart); err != nil {
					return err
				}
				if _, err := io.CopyBuffer(out, in, buf); err != nil {
					return err
				}
				*written = size
				return nil
			}
			return err
		}
		hole, err := unix.Seek(int(in.Fd()), data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		if hole > size {
			hole = size
		}
		if _, err := in.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := out.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyBuffer(out, io.LimitReader(in, hole-data), buf); err != nil {
			return err
		}
		offset = hole
	}
	if err := out.Truncate(size); err != nil {
		return err
	}
	*written = size
	return nil
}

func removeMovedSources(from, to string, info *metainfo.Info) {
	dirs := map[string]bool{}
	for _, file := range filesOf(from, info) {
		if !insideDir(from, file.Abs) {
			continue
		}
		dst := filepath.Join(to, file.Path)
		if _, err := os.Lstat(dst); err != nil {
			continue
		}
		if stat, err := os.Lstat(file.Abs); err == nil && stat.Mode().IsRegular() {
			_ = os.Remove(file.Abs)
		}
		for dir := filepath.Dir(file.Abs); insideDir(from, dir); dir = filepath.Dir(dir) {
			dirs[dir] = true
		}
	}
	removeEmptyDirs(dirs)
}

func removeEmptyDirs(dirs map[string]bool) {
	for len(dirs) > 0 {
		deepest := ""
		for dir := range dirs {
			if len(dir) > len(deepest) {
				deepest = dir
			}
		}
		delete(dirs, deepest)
		_ = os.Remove(deepest)
	}
}

// finishMove resumes the journal on startup: a move that had not switched
// directories is rolled back; one that had switched removes the old sources.
func (a *api) finishMove(meta *metainfo.MetaInfo, saved savedTorrent) savedTorrent {
	changed := saved.MovingTo != "" || saved.MovedFrom != "" || len(saved.Placed) > 0
	if saved.MovingTo != "" {
		for _, rel := range saved.Placed {
			path := filepath.Join(saved.MovingTo, rel)
			if insideDir(saved.MovingTo, path) {
				_ = os.Remove(path)
				_ = os.Remove(path + moveSuffix)
			}
		}
		saved.MovingTo = ""
		saved.Placed = nil
	}
	if saved.MovedFrom != "" {
		info, err := meta.UnmarshalInfo()
		if err == nil {
			removeMovedSources(saved.MovedFrom, torrentDir(a.downloads, saved.Dir), &info)
		}
		saved.MovedFrom = ""
	}
	if changed {
		_ = a.store.save(meta, func(state *savedTorrent) {
			state.MovingTo = ""
			state.MovedFrom = ""
			state.Placed = nil
		})
	}
	return saved
}

func samePath(a, b string) bool { return filepath.Clean(a) == filepath.Clean(b) }

// sameDir detects the same directory under different paths (symlink, bind
// mount, one export mounted twice): moving into it would delete the sources.
func sameDir(from, to string) bool {
	if samePath(from, to) {
		return true
	}
	fromStat, err := os.Stat(from)
	if err != nil {
		return false
	}
	toStat, err := os.Stat(to)
	if err != nil {
		return false
	}
	if os.SameFile(fromStat, toStat) {
		return true
	}
	probe := filepath.Join(to, ".torsher-same-"+fmt.Sprint(time.Now().UnixNano()))
	file, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false
	}
	_ = file.Close()
	defer os.Remove(probe)
	_, err = os.Lstat(filepath.Join(from, filepath.Base(probe)))
	return err == nil
}

func insideDir(base, path string) bool { return isInside(base, path) }

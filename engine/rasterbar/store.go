//go:build rasterbar

package rasterbar

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/anacrolix/torrent/metainfo"
)

const partFileSuffix = ".part"

// savedTorrent is the on-disk session record shared with the anacrolix engine:
// switching engines must keep selection, pause, seeding and move markers.
type savedTorrent struct {
	GuardedPaths       []string `json:"guardedPaths,omitempty"`
	GuardedOperationID string   `json:"guardedOperationId,omitempty"`
	Selected           []int    `json:"selected"`
	First              []int    `json:"first,omitempty"`
	Low                []int    `json:"low,omitempty"`
	Paused             bool     `json:"paused"`
	Private            bool     `json:"private,omitempty"`
	AwaitingAdmission  bool     `json:"awaitingAdmission,omitempty"`
	StartAnnounceState string   `json:"startAnnounceState,omitempty"`
	LeftZeroAccepted   bool     `json:"leftZeroAccepted,omitempty"`
	SeededSeconds      int64    `json:"seededSeconds,omitempty"`
	Dir                string   `json:"dir,omitempty"`
	MovingTo           string   `json:"movingTo,omitempty"`
	MovedFrom          string   `json:"movedFrom,omitempty"`
	Placed             []string `json:"placed,omitempty"`
	QueuedAt           int64    `json:"queuedAt,omitempty"`
	Seed               *bool    `json:"seed,omitempty"`
	Uploaded           int64    `json:"uploaded,omitempty"`
	Background         *bool    `json:"background,omitempty"`
}

func (s savedTorrent) paused() bool { return s.Paused || s.AwaitingAdmission }

func (s savedTorrent) seed() bool { return s.Seed == nil || *s.Seed }

type restoredTorrent struct {
	meta    *metainfo.MetaInfo
	saved   savedTorrent
	blocked bool
}

type sessionStore struct {
	dir string
	mu  sync.Mutex
}

func newSessionStore(dir string) (*sessionStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &sessionStore{dir: dir}, nil
}

func (s *sessionStore) torrentPath(hash metainfo.Hash) string {
	return filepath.Join(s.dir, hash.HexString()+".torrent")
}

func (s *sessionStore) statePath(hash metainfo.Hash) string {
	return filepath.Join(s.dir, hash.HexString()+".json")
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *sessionStore) load() ([]restoredTorrent, []error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, []error{err}
	}
	var restored []restoredTorrent
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".torrent") {
			continue
		}
		hashText := strings.TrimSuffix(name, ".torrent")
		var hash metainfo.Hash
		if err := hash.FromHexString(hashText); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		meta, err := metainfo.Load(bytes.NewReader(data))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", hashText, err))
			continue
		}
		if meta.HashInfoBytes() != hash {
			errs = append(errs, fmt.Errorf("%s: infohash does not match the file name", hashText))
			continue
		}
		item := restoredTorrent{meta: meta}
		state, readErr := os.ReadFile(s.statePath(hash))
		switch {
		case readErr == nil:
			if err := json.Unmarshal(state, &item.saved); err != nil {
				item.blocked = true
			}
		case !errors.Is(readErr, fs.ErrNotExist):
			item.blocked = true
		}
		if item.saved.Private || privateInfo(meta) {
			if !privateInfo(meta) {
				// The privacy marker was recorded for a metainfo that looks
				// public: keep it private rather than announcing it openly.
				item.blocked = true
			}
			item.saved.Private = true
		}
		restored = append(restored, item)
	}
	sort.Slice(restored, func(i, j int) bool {
		return restored[i].meta.HashInfoBytes().HexString() < restored[j].meta.HashInfoBytes().HexString()
	})
	return restored, errs
}

func (s *sessionStore) get(hash metainfo.Hash) (savedTorrent, bool) {
	data, err := os.ReadFile(s.statePath(hash))
	if err != nil {
		return savedTorrent{}, false
	}
	var saved savedTorrent
	if err := json.Unmarshal(data, &saved); err != nil {
		return savedTorrent{}, false
	}
	return saved, true
}

func (s *sessionStore) save(meta *metainfo.MetaInfo, change func(*savedTorrent)) error {
	var buf bytes.Buffer
	if err := meta.Write(&buf); err != nil {
		return err
	}
	hash := meta.HashInfoBytes()
	s.mu.Lock()
	defer s.mu.Unlock()
	current, _ := s.get(hash)
	saved := current
	change(&saved)
	saved.Private = saved.Private || current.Private
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.statePath(hash), data); err != nil {
		return err
	}
	return writeFileAtomic(s.torrentPath(hash), buf.Bytes())
}

func (s *sessionStore) forget(hash metainfo.Hash) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.statePath(hash))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err = os.Remove(s.torrentPath(hash))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// saveUploaded keeps the cumulative counter monotonic, like the anacrolix engine.
func (s *sessionStore) saveUploaded(meta *metainfo.MetaInfo, uploaded int64) {
	_ = s.save(meta, func(saved *savedTorrent) {
		if uploaded > saved.Uploaded {
			saved.Uploaded = uploaded
		}
	})
}

func privateInfo(meta *metainfo.MetaInfo) bool {
	info, err := meta.UnmarshalInfo()
	return err == nil && info.Private != nil && *info.Private
}

func primaryTrackerOf(meta *metainfo.MetaInfo) string {
	for _, tier := range meta.UpvertedAnnounceList() {
		for _, endpoint := range tier {
			if endpoint != "" {
				return endpoint
			}
		}
	}
	return ""
}

// filePathOf mirrors the anacrolix engine's layout: `<name>/<path>` for
// multi-file torrents and `<name>` for a single file. Payloads are shared.
func filePathOf(info *metainfo.Info, file *metainfo.FileInfo) string {
	var parts []string
	if name := info.BestName(); name != metainfo.NoName {
		parts = append(parts, name)
	}
	return filepath.Join(append(parts, file.BestPath()...)...)
}

type torrentFile struct {
	Index   int
	Path    string
	Length  int64
	Padding bool
	Offset  int64
	Abs     string
}

func filesOf(dir string, info *metainfo.Info) []torrentFile {
	files := make([]torrentFile, 0, len(info.UpvertedFiles()))
	var offset int64
	for index, file := range info.UpvertedFiles() {
		path := filePathOf(info, &file)
		files = append(files, torrentFile{
			Index:   index,
			Path:    path,
			Length:  file.Length,
			Padding: strings.Contains(file.Attr, "p"),
			Offset:  offset,
			Abs:     filepath.Join(dir, path),
		})
		offset += file.Length
	}
	return files
}

func isInside(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func torrentDir(downloads, dir string) string {
	if dir != "" {
		return dir
	}
	return downloads
}

func deleteTorrentFiles(downloads string, dir string, info *metainfo.Info) (int64, error) {
	base, err := filepath.Abs(torrentDir(downloads, dir))
	if err != nil {
		return 0, err
	}
	var freed int64
	var errs []error
	dirs := map[string]bool{}
	for _, file := range filesOf(base, info) {
		if !isInside(base, file.Abs) {
			errs = append(errs, fmt.Errorf("file %q is outside the downloads directory", file.Abs))
			continue
		}
		for _, candidate := range []string{file.Abs, file.Abs + partFileSuffix} {
			stat, err := os.Lstat(candidate)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !stat.Mode().IsRegular() {
				continue
			}
			if err := os.Remove(candidate); err != nil {
				errs = append(errs, err)
				continue
			}
			freed += stat.Size()
		}
		for parent := filepath.Dir(file.Abs); isInside(base, parent); parent = filepath.Dir(parent) {
			dirs[parent] = true
		}
	}
	// Deepest directories first; a directory with foreign files stays.
	for len(dirs) > 0 {
		deepest := ""
		for d := range dirs {
			if len(d) > len(deepest) {
				deepest = d
			}
		}
		delete(dirs, deepest)
		if err := os.Remove(deepest); err != nil && !errors.Is(err, fs.ErrNotExist) &&
			!errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
			errs = append(errs, err)
		}
	}
	return freed, errors.Join(errs...)
}

func reclaimableBytes(dir string, info *metainfo.Info) int64 {
	base, err := filepath.Abs(dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, file := range filesOf(base, info) {
		if !isInside(base, file.Abs) {
			continue
		}
		for _, candidate := range []string{file.Abs, file.Abs + partFileSuffix} {
			if stat, err := os.Lstat(candidate); err == nil && stat.Mode().IsRegular() {
				total += stat.Size()
			}
		}
	}
	return total
}

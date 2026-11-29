//go:build rasterbar

package rasterbar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

const (
	maxTorrentFileBytes = 16 << 20
	announceNotSent     = "not_sent"
	announceAttempted   = "attempted"
	announceAccepted    = "accepted"
)

var (
	errTorrentV2Unsupported = errors.New("v2-only torrents are unsupported")
	errPrivateMagnet        = errors.New("private torrents require a metainfo file")
)

type fileDetails struct {
	Path    string `json:"path"`
	Length  int64  `json:"length"`
	Padding bool   `json:"padding"`
}

type torrentDetails struct {
	Paused             bool          `json:"paused,omitempty"`
	IsPrivate          bool          `json:"isPrivate,omitempty"`
	FullDownload       bool          `json:"fullDownload,omitempty"`
	AwaitingAdmission  bool          `json:"awaitingAdmission,omitempty"`
	PrimaryTrackerHost string        `json:"primaryTrackerHost,omitempty"`
	TrackerFingerprint string        `json:"trackerFingerprint,omitempty"`
	Dir                string        `json:"dir,omitempty"`
	InfoHash           string        `json:"infoHash"`
	Name               string        `json:"name"`
	PieceLength        int64         `json:"pieceLength"`
	PieceCount         int           `json:"pieceCount"`
	Files              []fileDetails `json:"files"`
}

type peersResponse struct {
	Connected int `json:"connected"`
	Found     int `json:"found"`
	Seeders   int `json:"seeders"`
}

type torrentState struct {
	Dir                   string        `json:"dir"`
	IsPrivate             bool          `json:"isPrivate,omitempty"`
	FullDownload          bool          `json:"fullDownload,omitempty"`
	AwaitingAdmission     bool          `json:"awaitingAdmission,omitempty"`
	VerifiedComplete      bool          `json:"verifiedComplete"`
	StartAnnounceState    string        `json:"startAnnounceState,omitempty"`
	LeftZeroAccepted      bool          `json:"leftZeroAccepted"`
	SeededSeconds         int64         `json:"seededSeconds"`
	TrackerErrorCode      string        `json:"trackerErrorCode,omitempty"`
	InfoHash              string        `json:"infoHash"`
	Paused                bool          `json:"paused"`
	Selected              []int         `json:"selected"`
	High                  []int         `json:"high"`
	BytesCompleted        int64         `json:"bytesCompleted"`
	BytesWanted           int64         `json:"bytesWanted"`
	WantedCompleted       int64         `json:"wantedCompleted"`
	Queued                bool          `json:"queued"`
	Seeding               bool          `json:"seeding"`
	Uploaded              int64         `json:"uploaded"`
	Peers                 peersResponse `json:"peers"`
	DownloadSpeed         int64         `json:"downloadSpeed"`
	DownloadSpeedMeasured bool          `json:"downloadSpeedMeasured"`
	UploadSpeed           int64         `json:"uploadSpeed"`
	FileProgress          []int64       `json:"fileProgress"`
	BadPieces             int64         `json:"badPieces"`
}

type statsResponse struct {
	torrentState
	Pieces string `json:"pieces"`
}

type storageInventoryEntry struct {
	InfoHash           string   `json:"infoHash"`
	Dir                string   `json:"dir"`
	State              string   `json:"state"`
	ConflictingHashes  []string `json:"conflictingHashes"`
	UserPaused         bool     `json:"userPaused"`
	StartAnnounceState string   `json:"startAnnounceState,omitempty"`
	Paused             bool     `json:"paused"`
	IsPrivate          bool     `json:"isPrivate,omitempty"`
	AwaitingAdmission  bool     `json:"awaitingAdmission,omitempty"`
}

type liveSettings struct {
	DownloadLimit   int64 `json:"downloadLimit"`
	UploadLimit     int64 `json:"uploadLimit"`
	ConnsPerTorrent int   `json:"connsPerTorrent"`
	ConnsTotal      int   `json:"connsTotal"`
	ActiveDownloads int   `json:"activeDownloads"`
}

func (s liveSettings) validate() error {
	if s.DownloadLimit < 0 || s.UploadLimit < 0 {
		return errors.New("limits cannot be negative")
	}
	if s.ConnsPerTorrent < 0 || s.ConnsTotal < 0 || s.ActiveDownloads < 0 {
		return errors.New("connection counts cannot be negative")
	}
	return nil
}

type speedSample struct {
	at        time.Time
	downBytes int64
	upBytes   int64
	down      int64
	up        int64
	measured  bool
}

type torrent struct {
	meta         *metainfo.MetaInfo
	info         *metainfo.Info
	hash         metainfo.Hash
	id           int
	dir          string
	files        []torrentFile
	saved        savedTorrent
	private      bool
	trackerError string
	readers      int
	moving       bool
	// Set when the seeding policy paused the torrent, so a reader can resume it.
	pausedBySeed bool
	// Whether this handle is currently paused by us (resume() on an active
	// torrent aborts in-flight tracker announces).
	pausedApplied bool
	// Paused by the active-download queue, not by the user. Kept separate so
	// queue accounting does not count waiting torrents as running.
	queued           bool
	trackersStripped bool
	speed            speedSample
	seededTick       time.Time
}

type api struct {
	downloads   string
	token       string
	sess        *Session
	store       *sessionStore
	logger      *slog.Logger
	mu          sync.Mutex
	torrents    []*torrent
	byHash      map[metainfo.Hash]*torrent
	moves       map[metainfo.Hash]*moveJob
	maintenance *maintenanceStore
	limits      liveSettings
	restored    atomic.Bool
	exit        func(int)
	now         func() time.Time
}

func newAPI(sess *Session, store *sessionStore, downloads string, limits liveSettings, logger *slog.Logger) *api {
	return &api{
		downloads:   downloads,
		token:       os.Getenv("TORSHER_ENGINE_MAINTENANCE_TOKEN"),
		sess:        sess,
		store:       store,
		logger:      logger,
		byHash:      map[metainfo.Hash]*torrent{},
		moves:       map[metainfo.Hash]*moveJob{},
		maintenance: loadMaintenance(filepath.Join(filepath.Dir(store.dir), "maintenance")),
		limits:      limits,
		exit:        os.Exit,
		now:         time.Now,
	}
}

func (a *api) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /torrents/inspect", a.inspect)
	mux.HandleFunc("GET /torrents", a.list)
	mux.HandleFunc("GET /torrents/storage", a.storageInventory)
	mux.HandleFunc("POST /torrents", a.add)
	mux.HandleFunc("PUT /torrents/{hash}/files", a.selectFiles)
	mux.HandleFunc("POST /torrents/{hash}/pause", a.pause)
	mux.HandleFunc("POST /torrents/{hash}/resume", a.resume)
	mux.HandleFunc("DELETE /torrents/{hash}", a.forget)
	mux.HandleFunc("GET /torrents/{hash}/delete-preview", a.deletePreview)
	mux.HandleFunc("GET /torrents/{hash}/stats", a.stats)
	mux.HandleFunc("GET /torrents/{hash}/files/{index}/stream", a.stream)
	mux.HandleFunc("PUT /torrents/{hash}/seed", a.setSeed)
	mux.HandleFunc("GET /settings", a.getSettings)
	mux.HandleFunc("PUT /settings", a.putSettings)
	mux.HandleFunc("POST /torrents/{hash}/move", a.startMove)
	mux.HandleFunc("GET /torrents/{hash}/move", a.moveStatus)
	mux.HandleFunc("POST /torrents/resolve", a.resolve)
	a.maintenanceRoutes(mux)
	return mux
}

// Backend-only gaps answer with a distinct kind so the server reports them
// instead of pretending the operation succeeded.
func notSupported(operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotImplemented, "backend_not_supported",
			fmt.Errorf("%s is not available with the libtorrent-rasterbar engine yet", operation))
	}
}

func (a *api) inspect(w http.ResponseWriter, r *http.Request) {
	meta, err := readMetainfo(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_torrent", err)
		return
	}
	details, err := detailsOf(meta)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_torrent", err)
		return
	}
	writeJSON(w, http.StatusOK, details)
}

func (a *api) resolve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_magnet", err)
		return
	}
	magnet := strings.TrimSpace(string(body))
	if magnet == "" {
		writeError(w, http.StatusBadRequest, "invalid_magnet", errors.New("empty magnet"))
		return
	}
	timeout := 5 * time.Minute
	if ms, err := strconv.Atoi(r.URL.Query().Get("timeout_ms")); err == nil && ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	id, err := a.sess.AddMagnet(magnet, a.downloads, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_magnet", err)
		return
	}
	defer a.sess.Remove(id)
	deadline := time.Now().Add(timeout)
	for {
		if st, ok := a.sess.Status(id); ok && st.HasMetadata {
			break
		}
		if time.Now().After(deadline) {
			writeError(w, http.StatusGatewayTimeout, "timeout", errors.New("no peers sent the torrent metadata"))
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	data := a.sess.Metainfo(id)
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_magnet", errors.New("metadata could not be exported"))
		return
	}
	meta, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_magnet", err)
		return
	}
	if privateInfo(meta) {
		writeError(w, http.StatusBadRequest, "invalid_magnet", errPrivateMagnet)
		return
	}
	w.Header().Set("Content-Type", "application/x-bittorrent")
	_, _ = w.Write(data)
}

func (a *api) add(w http.ResponseWriter, r *http.Request) {
	selected, err := parseFiles(r.URL.Query().Get("files"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_files", err)
		return
	}
	first, err := parseFiles(r.URL.Query().Get("first"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_files", err)
		return
	}
	low, err := parseFiles(r.URL.Query().Get("low"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_files", err)
		return
	}
	dir := a.downloads
	if raw := r.URL.Query().Get("dir"); raw != "" {
		if !filepath.IsAbs(raw) {
			writeError(w, http.StatusBadRequest, "invalid_dir", errors.New("dir must be an absolute path"))
			return
		}
		dir = filepath.Clean(raw)
	}
	meta, err := readMetainfo(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_torrent", err)
		return
	}
	details, err := detailsOf(meta)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_torrent", err)
		return
	}
	hash := meta.HashInfoBytes()
	if a.moving(hash) {
		writeMoving(w)
		return
	}
	if a.maintenanceHolds(hash) {
		writeError(w, http.StatusConflict, "maintenance_held", errors.New("library maintenance is running"))
		return
	}
	info, err := meta.UnmarshalInfo()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_torrent", err)
		return
	}
	if err := checkFileIndexes(len(info.UpvertedFiles()), slices.Concat(selected, first, low)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_files", err)
		return
	}

	a.mu.Lock()
	current := a.byHash[hash]
	policy, _ := a.store.get(hash)
	if current != nil {
		policy = current.saved
	}
	policy.Private = policy.Private || details.IsPrivate || r.URL.Query().Get("private") == "true"
	if policy.Private {
		policy.AwaitingAdmission = r.URL.Query().Get("admitted") != "true"
	}
	policy.Paused = policy.Paused || r.URL.Query().Get("paused") == "true"
	if current != nil {
		dir = current.dir
	}
	a.mu.Unlock()

	if policy.Private && len(selected) == 0 && len(first) == 0 && len(low) == 0 {
		for index, file := range info.UpvertedFiles() {
			if !strings.Contains(file.Attr, "p") {
				selected = append(selected, index)
			}
		}
	}

	entry, err := a.openTorrent(meta, &info, dir, policy)
	if err != nil {
		writeAddError(w, err)
		return
	}

	a.mu.Lock()
	entry.saved.Selected = selected
	entry.saved.First = first
	entry.saved.Low = low
	entry.saved.Dir = sessionDir(dir, a.downloads)
	entry.saved.Paused = policy.Paused
	entry.saved.Private = policy.Private
	entry.saved.AwaitingAdmission = policy.AwaitingAdmission
	if entry.saved.Private && entry.saved.StartAnnounceState == "" {
		entry.saved.StartAnnounceState = announceNotSent
	}
	entry.pausedBySeed = false
	a.mu.Unlock()

	if err := a.store.save(meta, func(saved *savedTorrent) {
		saved.Selected = selected
		saved.First = first
		saved.Low = low
		queue(saved, selected, first, low)
		saved.Dir = sessionDir(dir, a.downloads)
		saved.Paused = policy.Paused
		saved.Private = policy.Private
		saved.AwaitingAdmission = policy.AwaitingAdmission
		if saved.Private && saved.StartAnnounceState == "" {
			saved.StartAnnounceState = announceNotSent
		}
		saved.Background = nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "storage", err)
		return
	}

	a.applyPolicy(entry)
	details.Dir = dir
	details.Paused = entry.saved.paused()
	details.IsPrivate = entry.saved.Private
	details.FullDownload = entry.saved.Private
	details.AwaitingAdmission = entry.saved.AwaitingAdmission
	writeJSON(w, http.StatusOK, details)
}

func (a *api) openTorrent(meta *metainfo.MetaInfo, info *metainfo.Info, dir string, policy savedTorrent) (*torrent, error) {
	hash := meta.HashInfoBytes()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	a.mu.Lock()
	existing := a.byHash[hash]
	a.mu.Unlock()
	if existing != nil {
		return existing, nil
	}
	return a.newTorrent(meta, info, dir, policy)
}

func (a *api) newTorrent(meta *metainfo.MetaInfo, info *metainfo.Info, dir string, policy savedTorrent) (*torrent, error) {
	hash := meta.HashInfoBytes()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	id, err := a.sess.Add(metaBytes(meta), dir, nil, nil, nil, policy.paused(), policy.Private || privateInfo(meta))
	if err != nil {
		return nil, err
	}
	entry := &torrent{
		meta:          meta,
		info:          info,
		hash:          hash,
		id:            id,
		dir:           dir,
		files:         filesOf(dir, info),
		saved:         policy,
		private:       privateInfo(meta),
		pausedApplied: policy.paused(),
	}
	if entry.private {
		a.sess.KeepPrimaryTracker(entry.id)
	}
	a.mu.Lock()
	a.torrents = append(a.torrents, entry)
	a.byHash[hash] = entry
	a.mu.Unlock()
	return entry, nil
}

func (a *api) applyPolicy(t *torrent) {
	if t.saved.paused() {
		a.setQueued(t, false)
		a.pauseHandle(t)
		return
	}
	if a.queued(t) {
		a.setQueued(t, true)
		a.pauseHandle(t)
		return
	}
	a.setQueued(t, false)
	selected, first, low := effectiveSelection(t.saved)
	if t.saved.Private && len(selected) == 0 {
		for index, file := range t.files {
			if !file.Padding {
				selected = append(selected, index)
			}
		}
	}
	a.sess.SetFiles(t.id, selected, first, low)
	a.resumeHandle(t)
}

func (a *api) setQueued(t *torrent, queued bool) {
	a.mu.Lock()
	t.queued = queued
	a.mu.Unlock()
}

// reschedule promotes waiting torrents when an active download finishes or is
// paused, and pauses running downloads that exceed a lowered limit. Queue
// order is QueuedAt (first selected), with insertion order as the tie-break.
func (a *api) reschedule() {
	a.mu.Lock()
	torrents := append([]*torrent(nil), a.torrents...)
	a.mu.Unlock()
	for _, t := range torrents {
		if a.savedOf(t).paused() {
			continue
		}
		waiting := a.queued(t)
		a.mu.Lock()
		wasQueued := t.queued
		a.mu.Unlock()
		if waiting != wasQueued {
			a.applyPolicy(t)
		}
	}
}

// resume/pause only when the state changes: calling resume() on an active
// torrent makes libtorrent abort in-flight tracker announces (announce_skipped).
func (a *api) pauseHandle(t *torrent) {
	a.sess.Pause(t.id, true)
	a.mu.Lock()
	t.pausedApplied = true
	a.mu.Unlock()
}

func (a *api) resumeHandle(t *torrent) {
	a.mu.Lock()
	paused := t.pausedApplied
	t.pausedApplied = false
	a.mu.Unlock()
	if paused {
		a.sess.Pause(t.id, false)
	}
}

func effectiveSelection(saved savedTorrent) (selected, first, low []int) {
	selected = append(selected, saved.Selected...)
	first = append(first, saved.First...)
	low = append(low, saved.Low...)
	if saved.Private && len(selected) == 0 {
		// full download is applied by the caller from metainfo
		return nil, nil, nil
	}
	return selected, first, low
}

func (a *api) queued(t *torrent) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	limit := a.limits.ActiveDownloads
	if limit <= 0 || t.saved.paused() || t.readers > 0 {
		return false
	}
	if len(t.saved.Selected) == 0 && !t.saved.Private {
		return false
	}
	active := 0
	beforeTarget := false
	for _, other := range a.torrents {
		if other == t {
			beforeTarget = true
			continue
		}
		if other.saved.paused() || other.queued ||
			(len(other.saved.Selected) == 0 && !other.saved.Private) {
			continue
		}
		// Only torrents ahead of this one occupy active slots. A queued torrent
		// stays unfinished in libtorrent, so counting it here would deadlock the
		// queue once all slots were full.
		if other.saved.QueuedAt < t.saved.QueuedAt ||
			(other.saved.QueuedAt == t.saved.QueuedAt && !beforeTarget) {
			if !a.status(other).IsFinished {
				active++
			}
		}
	}
	return active >= limit
}

func (a *api) selectFiles(w http.ResponseWriter, r *http.Request) {
	t, ok := a.torrentOf(w, r)
	if !ok {
		return
	}
	var body struct {
		Files []int `json:"files"`
		First []int `json:"first"`
		Low   []int `json:"low"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_files", err)
		return
	}
	if err := checkFileIndexes(len(t.files), slices.Concat(body.Files, body.First, body.Low)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_files", err)
		return
	}
	err := a.store.save(t.meta, func(saved *savedTorrent) {
		queue(saved, body.Files, body.First, body.Low)
		saved.Background = nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "storage", err)
		return
	}
	a.mu.Lock()
	t.saved.Selected, t.saved.First, t.saved.Low = body.Files, body.First, body.Low
	a.mu.Unlock()
	a.applyPolicy(t)
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) pause(w http.ResponseWriter, r *http.Request) {
	a.setPaused(w, r, true)
}

func (a *api) resume(w http.ResponseWriter, r *http.Request) {
	a.setPaused(w, r, false)
}

func (a *api) setPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	t, ok := a.torrentOf(w, r)
	if !ok {
		return
	}
	if !paused && t.saved.AwaitingAdmission {
		if r.URL.Query().Get("admitted") != "true" {
			writeError(w, http.StatusConflict, "torrent_admission_required", errors.New("private torrent requires storage admission"))
			return
		}
	}
	if err := a.store.save(t.meta, func(saved *savedTorrent) {
		saved.Paused = paused
		if !paused && r.URL.Query().Get("admitted") == "true" {
			saved.AwaitingAdmission = false
		}
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "storage", err)
		return
	}
	a.mu.Lock()
	t.saved.Paused = paused
	if !paused && r.URL.Query().Get("admitted") == "true" {
		t.saved.AwaitingAdmission = false
	}
	t.pausedBySeed = false
	a.mu.Unlock()
	if paused {
		a.pauseHandle(t)
	} else {
		a.applyPolicy(t)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) setSeed(w http.ResponseWriter, r *http.Request) {
	t, ok := a.torrentOf(w, r)
	if !ok {
		return
	}
	var body struct {
		Seed *bool `json:"seed"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body); err != nil || body.Seed == nil {
		writeError(w, http.StatusBadRequest, "invalid_seed", errors.New("seed must be true or false"))
		return
	}
	if err := a.store.save(t.meta, func(saved *savedTorrent) {
		saved.Seed = nil
		if !*body.Seed {
			saved.Seed = body.Seed
		}
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "storage", err)
		return
	}
	a.mu.Lock()
	if *body.Seed {
		t.saved.Seed = nil
	} else {
		t.saved.Seed = body.Seed
	}
	a.mu.Unlock()
	a.enforceSeeding()
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) forget(w http.ResponseWriter, r *http.Request) {
	hash, ok := hashOf(w, r)
	if !ok {
		return
	}
	t := a.lookup(hash)
	if t == nil {
		writeError(w, http.StatusNotFound, "not_found", errors.New("torrent is not in the engine"))
		return
	}
	state := a.stateOf(t)
	if a.moving(hash) {
		writeMoving(w)
		return
	}
	if a.maintenanceHolds(hash) {
		writeError(w, http.StatusConflict, "maintenance_held", errors.New("library maintenance is running"))
		return
	}
	if r.URL.Query().Get("private_unstarted_only") == "true" {
		if !t.saved.Private || t.saved.StartAnnounceState != announceNotSent || state.BytesCompleted != 0 {
			writeError(w, http.StatusConflict, "torrent_obligation_unmet", errors.New("private torrent cannot be stopped automatically"))
			return
		}
	}
	if r.URL.Query().Get("require_verified") == "true" && !state.LeftZeroAccepted {
		writeError(w, http.StatusConflict, "torrent_obligation_unmet", errors.New("private torrent no longer has a verified tracker acknowledgement"))
		return
	}
	deleteFiles := r.URL.Query().Get("delete_files") == "true"
	if deleteFiles && len(t.saved.GuardedPaths) > 0 {
		writeError(w, http.StatusConflict, "source_identity_guarded", errors.New("Files are protected after maintenance cancellation. Remove the download while keeping files."))
		return
	}
	a.sess.Remove(t.id)
	a.mu.Lock()
	a.torrents = slices.DeleteFunc(a.torrents, func(other *torrent) bool { return other.hash == hash })
	delete(a.byHash, hash)
	a.mu.Unlock()
	if err := a.store.forget(hash); err != nil {
		a.logger.Warn("remove session", "err", err)
	}
	var response struct {
		DeletedBytes int64 `json:"deletedBytes"`
	}
	if deleteFiles {
		deleted, err := deleteTorrentFiles(a.downloads, t.dir, t.info)
		response.DeletedBytes = deleted
		if err != nil {
			writeError(w, http.StatusInternalServerError, "storage", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *api) deletePreview(w http.ResponseWriter, r *http.Request) {
	t, ok := a.torrentOf(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"reclaimableBytes": reclaimableBytes(t.dir, t.info)})
}

func (a *api) list(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	torrents := append([]*torrent(nil), a.torrents...)
	a.mu.Unlock()
	states := make([]torrentState, 0, len(torrents))
	for _, t := range torrents {
		states = append(states, a.stateOf(t))
	}
	writeJSON(w, http.StatusOK, states)
}

func (a *api) stats(w http.ResponseWriter, r *http.Request) {
	t, ok := a.torrentOf(w, r)
	if !ok {
		return
	}
	response := statsResponse{torrentState: a.stateOf(t)}
	var pieces strings.Builder
	for _, have := range a.sess.Pieces(t.id) {
		if have != 0 {
			pieces.WriteByte('1')
		} else {
			pieces.WriteByte('0')
		}
	}
	response.Pieces = pieces.String()
	writeJSON(w, http.StatusOK, response)
}

func (a *api) storageInventory(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	torrents := append([]*torrent(nil), a.torrents...)
	a.mu.Unlock()
	entries := make([]storageInventoryEntry, 0, len(torrents))
	for _, t := range torrents {
		saved := a.savedOf(t)
		entries = append(entries, storageInventoryEntry{
			InfoHash: t.hash.HexString(), Dir: t.dir, State: "active",
			ConflictingHashes: []string{}, UserPaused: saved.Paused, Paused: saved.paused(),
			StartAnnounceState: saved.StartAnnounceState, IsPrivate: saved.Private,
			AwaitingAdmission: saved.AwaitingAdmission,
		})
	}
	writeJSON(w, http.StatusOK, entries)
}

func (a *api) getSettings(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.limits)
}

func (a *api) putSettings(w http.ResponseWriter, r *http.Request) {
	var settings liveSettings
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&settings); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_settings", err)
		return
	}
	if err := settings.validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_settings", err)
		return
	}
	a.mu.Lock()
	a.limits = settings
	torrents := append([]*torrent(nil), a.torrents...)
	a.mu.Unlock()
	a.sess.ApplyLimits(settings.DownloadLimit, settings.UploadLimit, settings.ConnsTotal)
	for _, t := range torrents {
		a.applyPolicy(t)
	}
	writeJSON(w, http.StatusOK, settings)
}

func (a *api) torrentOf(w http.ResponseWriter, r *http.Request) (*torrent, bool) {
	hash, ok := hashOf(w, r)
	if !ok {
		return nil, false
	}
	t := a.lookup(hash)
	if t == nil {
		writeError(w, http.StatusNotFound, "not_found", errors.New("torrent is not in the engine"))
		return nil, false
	}
	return t, true
}

func (a *api) lookup(hash metainfo.Hash) *torrent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.byHash[hash]
}

func (a *api) savedOf(t *torrent) savedTorrent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return t.saved
}

func (a *api) status(t *torrent) Status {
	st, _ := a.sess.Status(t.id)
	return st
}

func (a *api) stateOf(t *torrent) torrentState {
	saved := a.savedOf(t)
	st := a.status(t)
	hash := t.hash.HexString()
	complete := st.IsFinished || st.IsSeeding || (st.NumPieces > 0 && st.HavePieces == st.NumPieces)
	state := torrentState{
		Dir: t.dir, IsPrivate: saved.Private, FullDownload: saved.Private,
		AwaitingAdmission: saved.AwaitingAdmission, VerifiedComplete: complete,
		StartAnnounceState: saved.StartAnnounceState, LeftZeroAccepted: saved.LeftZeroAccepted,
		SeededSeconds: saved.SeededSeconds, InfoHash: hash, Paused: saved.paused(),
		Selected: append([]int{}, saved.Selected...), High: append([]int{}, saved.First...),
		BytesCompleted: st.TotalDone, Queued: a.queued(t),
		Seeding: st.IsSeeding && !saved.paused(), Uploaded: max(st.TotalUploaded, saved.Uploaded),
		Peers:     peersResponse{Connected: st.NumPeers, Found: st.NumPeers, Seeders: st.NumSeeds},
		BadPieces: st.TotalFailed, FileProgress: []int64{},
	}
	if saved.Private && saved.StartAnnounceState != announceAccepted {
		state.LeftZeroAccepted = false
	}
	if state.Selected == nil {
		state.Selected = []int{}
	}
	if state.High == nil {
		state.High = []int{}
	}
	if t.trackerError != "" {
		state.TrackerErrorCode = t.trackerError
	}
	state.FileProgress = a.fileProgress(t, a.sess.Pieces(t.id))
	for _, index := range effectiveIndexes(t) {
		if index >= 0 && index < len(t.files) {
			state.BytesWanted += t.files[index].Length
			state.WantedCompleted += state.FileProgress[index]
		}
	}
	state.DownloadSpeed, state.UploadSpeed, state.DownloadSpeedMeasured = a.sampleSpeed(t, st)
	return state
}

func effectiveIndexes(t *torrent) []int {
	saved := t.saved
	if saved.Private && len(saved.Selected) == 0 {
		indexes := make([]int, len(t.files))
		for i := range t.files {
			indexes[i] = i
		}
		return indexes
	}
	return saved.Selected
}

func (a *api) fileProgress(t *torrent, pieces []byte) []int64 {
	progress := make([]int64, len(t.files))
	if t.info == nil || t.info.PieceLength <= 0 {
		return progress
	}
	pieceLength := t.info.PieceLength
	for index, have := range pieces {
		if have == 0 {
			continue
		}
		start := int64(index) * pieceLength
		end := start + pieceLength
		for fileIndex, file := range t.files {
			if file.Length == 0 {
				continue
			}
			overlap := min(end, file.Offset+file.Length) - max(start, file.Offset)
			if overlap > 0 {
				progress[fileIndex] += overlap
			}
		}
	}
	for index, file := range t.files {
		progress[index] = min(progress[index], file.Length)
	}
	return progress
}

func (a *api) sampleSpeed(t *torrent, st Status) (int64, int64, bool) {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	sample := t.speed
	if sample.at.IsZero() {
		t.speed = speedSample{at: now, downBytes: st.TotalDownloaded, upBytes: st.TotalUploaded}
		return 0, 0, false
	}
	elapsed := now.Sub(sample.at).Seconds()
	if elapsed < 0.25 {
		return sample.down, sample.up, sample.measured
	}
	down := int64(float64(st.TotalDownloaded-sample.downBytes) / elapsed)
	up := int64(float64(st.TotalUploaded-sample.upBytes) / elapsed)
	if down < 0 {
		down = 0
	}
	if up < 0 {
		up = 0
	}
	t.speed = speedSample{at: now, downBytes: st.TotalDownloaded, upBytes: st.TotalUploaded, down: down, up: up, measured: true}
	return down, up, true
}

// enforceSeeding applies the per-torrent seed preference: after completion,
// with no reader, a seed=false torrent is paused so it stops uploading.
func (a *api) enforceSeeding() {
	a.mu.Lock()
	torrents := append([]*torrent(nil), a.torrents...)
	a.mu.Unlock()
	for _, t := range torrents {
		saved := a.savedOf(t)
		st := a.status(t)
		complete := st.IsFinished || st.IsSeeding
		if !saved.seed() && complete && t.readers == 0 && !saved.paused() && !t.pausedBySeed {
			a.mu.Lock()
			t.pausedBySeed = true
			a.mu.Unlock()
			a.pauseHandle(t)
			continue
		}
		if t.pausedBySeed && (t.readers > 0 || saved.seed()) {
			a.mu.Lock()
			t.pausedBySeed = false
			a.mu.Unlock()
			a.resumeHandle(t)
		}
	}
}

// tick flushes counters, advances seeded time and drains libtorrent alerts.
func (a *api) tick() {
	a.mu.Lock()
	torrents := append([]*torrent(nil), a.torrents...)
	now := a.now()
	a.mu.Unlock()
	for _, t := range torrents {
		st := a.status(t)
		saved := a.savedOf(t)
		changed := false
		a.mu.Lock()
		if st.TotalUploaded > t.saved.Uploaded {
			t.saved.Uploaded = st.TotalUploaded
			changed = true
		}
		if saved.Private && st.IsSeeding && saved.StartAnnounceState == announceAccepted && !saved.paused() {
			if !t.seededTick.IsZero() {
				t.saved.SeededSeconds += int64(now.Sub(t.seededTick).Seconds())
				changed = true
			}
			t.seededTick = now
		} else {
			t.seededTick = time.Time{}
		}
		uploaded, seeded := t.saved.Uploaded, t.saved.SeededSeconds
		a.mu.Unlock()
		if changed {
			_ = a.store.save(t.meta, func(saved *savedTorrent) {
				if uploaded > saved.Uploaded {
					saved.Uploaded = uploaded
				}
				if seeded > saved.SeededSeconds {
					saved.SeededSeconds = seeded
				}
			})
		}
	}
	a.stripPrivateTrackers()
	a.drainAlerts()
	a.enforceSeeding()
	a.reschedule()
}

// persistAnnounceState keeps tracker acceptance durable so a restart does
// not lose the evidence that this torrent completed and is seeding.
func (a *api) persistAnnounceState(t *torrent) {
	state := t.saved.StartAnnounceState
	leftZero := t.saved.LeftZeroAccepted
	_ = a.store.save(t.meta, func(saved *savedTorrent) {
		saved.StartAnnounceState = state
		saved.LeftZeroAccepted = leftZero
		saved.Private = saved.Private || t.saved.Private
	})
}

func (a *api) stripPrivateTrackers() {
	a.mu.Lock()
	torrents := append([]*torrent(nil), a.torrents...)
	a.mu.Unlock()
	for _, t := range torrents {
		a.mu.Lock()
		done := t.trackersStripped || !t.private
		t.trackersStripped = true
		a.mu.Unlock()
		if !done {
			a.sess.KeepPrimaryTracker(t.id)
		}
	}
}

func (a *api) drainAlerts() {
	raw := a.sess.Alerts()
	if raw == "[]" {
		return
	}
	var alerts []struct {
		Type     string `json:"type"`
		ID       int    `json:"id"`
		Host     string `json:"host"`
		Error    string `json:"error"`
		Event    string `json:"event"`
		NumPeers int    `json:"numPeers"`
	}
	if err := json.Unmarshal([]byte(raw), &alerts); err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, alert := range alerts {
		var target *torrent
		for _, t := range a.torrents {
			if t.id == alert.ID {
				target = t
				break
			}
		}
		if target == nil {
			continue
		}
		switch alert.Type {
		case "tracker_announce":
			if alert.Event == "started" && target.saved.StartAnnounceState == announceNotSent {
				target.saved.StartAnnounceState = announceAttempted
				a.persistAnnounceState(target)
			}
		case "tracker_reply":
			if target.saved.Private {
				target.saved.StartAnnounceState = announceAccepted
				target.trackerError = ""
				if st, ok := a.sess.Status(target.id); ok && (st.IsSeeding || st.IsFinished) {
					target.saved.LeftZeroAccepted = true
				}
				a.persistAnnounceState(target)
			}
		case "tracker_error":
			// libtorrent skips announcing on listen sockets that cannot route
			// to a tracker (e.g. the IPv4 socket for an IPv6 endpoint). That
			// is not a failed announce while another socket succeeds.
			if strings.Contains(alert.Error, "skipping tracker announce") {
				// Per-listen-socket routing, not a failed announce.
				a.logger.Debug("tracker announce skipped", "infoHash", target.hash.HexString(), "host", alert.Host)
				continue
			}
			target.trackerError = "rejected"
			if alert.Host != "" {
				a.logger.Warn("tracker error", "infoHash", target.hash.HexString(), "host", alert.Host, "error", alert.Error)
			}
		case "file_error":
			a.logger.Warn("storage error", "infoHash", target.hash.HexString(), "error", alert.Error)
		}
	}
}

func (a *api) restore() {
	restored, errs := a.store.load()
	for _, err := range errs {
		a.logger.Warn("restore session", "err", err)
	}
	for _, item := range restored {
		info, err := item.meta.UnmarshalInfo()
		if err != nil || !info.HasV1() {
			continue
		}
		if a.maintenanceHolds(item.meta.HashInfoBytes()) {
			continue
		}
		item.saved = a.finishMove(item.meta, item.saved)
		dir := torrentDir(a.downloads, item.saved.Dir)
		entry, err := a.openTorrent(item.meta, &info, dir, item.saved)
		if err != nil {
			a.logger.Warn("restore torrent", "infoHash", item.meta.HashInfoBytes().HexString(), "err", err)
			continue
		}
		selected := item.saved.Selected
		if item.saved.Private && len(selected) == 0 && !item.blocked {
			for index, file := range info.UpvertedFiles() {
				if !strings.Contains(file.Attr, "p") {
					selected = append(selected, index)
				}
			}
		}
		entry.saved.Selected = selected
		a.applyPolicy(entry)
	}
	a.recoverMaintenance()
	a.restored.Store(true)
}

func (a *api) start(ctx context.Context, every time.Duration) {
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				a.shutdown()
				return
			case <-ticker.C:
				a.tick()
			}
		}
	}()
}

func (a *api) shutdown() {
	a.mu.Lock()
	torrents := append([]*torrent(nil), a.torrents...)
	a.mu.Unlock()
	for _, t := range torrents {
		st, ok := a.sess.Status(t.id)
		if !ok {
			continue
		}
		a.mu.Lock()
		if st.TotalUploaded > t.saved.Uploaded {
			t.saved.Uploaded = st.TotalUploaded
		}
		uploaded, seeded := t.saved.Uploaded, t.saved.SeededSeconds
		a.mu.Unlock()
		_ = a.store.save(t.meta, func(saved *savedTorrent) {
			if uploaded > saved.Uploaded {
				saved.Uploaded = uploaded
			}
			if seeded > saved.SeededSeconds {
				saved.SeededSeconds = seeded
			}
		})
	}
}

func metaBytes(meta *metainfo.MetaInfo) []byte {
	var buf bytes.Buffer
	_ = meta.Write(&buf)
	return buf.Bytes()
}

func detailsOf(meta *metainfo.MetaInfo) (torrentDetails, error) {
	info, err := meta.UnmarshalInfo()
	if err != nil {
		return torrentDetails{}, err
	}
	if !info.HasV1() {
		return torrentDetails{}, errTorrentV2Unsupported
	}
	files := []fileDetails{}
	for file := range info.UpvertedFilesIter() {
		filePath := strings.Join(file.BestPath(), "/")
		if filePath == "" {
			filePath = info.BestName()
		}
		files = append(files, fileDetails{Path: filePath, Length: file.Length, Padding: strings.Contains(file.Attr, "p")})
	}
	details := torrentDetails{
		IsPrivate: privateInfo(meta), InfoHash: meta.HashInfoBytes().HexString(), Name: info.BestName(),
		PieceLength: info.PieceLength, PieceCount: info.NumPieces(), Files: files,
	}
	// The server keys a private torrent to its tracker session by this hash;
	// it must match the built-in engine's computation over the full announce
	// URL (passkey included) or re-adding its own torrent is a conflict.
	if endpoint := primaryTrackerOf(meta); endpoint != "" {
		details.TrackerFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte(endpoint)))
		if parsed, err := url.Parse(endpoint); err == nil {
			details.PrimaryTrackerHost = parsed.Hostname()
		}
	}
	return details, nil
}

func decodeJSON(r *http.Request, out any, limit int64) error {
	return json.NewDecoder(io.LimitReader(r.Body, limit)).Decode(out)
}

func readMetainfo(r *http.Request) (*metainfo.MetaInfo, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxTorrentFileBytes))
	if err != nil {
		return nil, err
	}
	return metainfo.Load(bytes.NewReader(body))
}

func parseFiles(raw string) ([]int, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var indexes []int
	for _, part := range strings.Split(raw, ",") {
		index, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || index < 0 {
			return nil, fmt.Errorf("invalid file index %q", part)
		}
		indexes = append(indexes, index)
	}
	return indexes, nil
}

func checkFileIndexes(count int, indexes []int) error {
	for _, index := range indexes {
		if index < 0 || index >= count {
			return fmt.Errorf("file index %d out of range", index)
		}
	}
	return nil
}

func queue(saved *savedTorrent, selected, first, low []int) {
	if (len(selected) > 0 || saved.Private) && (saved.QueuedAt == 0 || !saved.Private && len(saved.Selected) == 0) {
		saved.QueuedAt = time.Now().UnixMilli()
	}
	saved.Selected = selected
	saved.First = nil
	saved.Low = nil
	for _, index := range selected {
		if slices.Contains(first, index) {
			saved.First = append(saved.First, index)
		} else if slices.Contains(low, index) {
			saved.Low = append(saved.Low, index)
		}
	}
}

func sessionDir(dir, downloads string) string {
	if dir == downloads {
		return ""
	}
	return dir
}

func hashOf(w http.ResponseWriter, r *http.Request) (metainfo.Hash, bool) {
	var hash metainfo.Hash
	if err := hash.FromHexString(r.PathValue("hash")); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_hash", err)
		return hash, false
	}
	return hash, true
}

func writeAddError(w http.ResponseWriter, err error) {
	writeError(w, http.StatusBadRequest, "invalid_torrent", err)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, kind string, err error) {
	writeJSON(w, status, map[string]string{"kind": kind, "message": err.Error()})
}

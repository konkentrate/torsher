//go:build rasterbar

package rasterbar

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/anacrolix/torrent/metainfo"
)

const (
	maintenancePending     = "pending"
	maintenanceDetached    = "detached"
	maintenanceDeleting    = "deleting"
	maintenanceReattaching = "reattaching"
	maintenanceCancelled   = "cancelled"
	maintenanceFinalized   = "finalized"
)

var maintenanceIDPattern = regexp.MustCompile(`^[a-zA-Z0-9-]{1,80}$`)

type maintenancePath struct {
	Root           string  `json:"root"`
	Path           string  `json:"path"`
	RootDevice     uint64  `json:"rootDevice,string"`
	RootInode      uint64  `json:"rootInode"`
	Device         uint64  `json:"device,string"`
	Inode          uint64  `json:"inode"`
	Size           int64   `json:"size"`
	Mtime          float64 `json:"mtime"`
	BaselineAbsent bool    `json:"baselineAbsent,omitempty"`
}

type detachManifest struct {
	InfoHash    string            `json:"infoHash"`
	PieceCount  int               `json:"pieceCount"`
	Paths       []maintenancePath `json:"paths"`
	SourceRoot  string            `json:"sourceRoot,omitempty"`
	LibraryOnly bool              `json:"libraryOnly,omitempty"`
}

type maintenanceFence struct {
	ID                string            `json:"id"`
	Manifest          detachManifest    `json:"manifest"`
	State             string            `json:"state"`
	Results           map[string]string `json:"results"`
	Error             string            `json:"error,omitempty"`
	VerifiedForDetach bool              `json:"verifiedForDetach,omitempty"`
	RestoreMeta       []byte            `json:"restoreMeta,omitempty"`
	RestoreSession    *savedTorrent     `json:"restoreSession,omitempty"`
	RequireVerified   bool              `json:"requireVerified,omitempty"`
}

type maintenanceResponse struct {
	ID                string            `json:"id"`
	Manifest          detachManifest    `json:"manifest"`
	State             string            `json:"state"`
	Results           map[string]string `json:"results"`
	Error             string            `json:"error,omitempty"`
	VerifiedForDetach bool              `json:"verifiedForDetach,omitempty"`
}

func (f *maintenanceFence) response() maintenanceResponse {
	results := f.Results
	if results == nil {
		results = map[string]string{}
	}
	return maintenanceResponse{
		ID: f.ID, Manifest: f.Manifest, State: f.State, Results: results,
		Error: f.Error, VerifiedForDetach: f.VerifiedForDetach,
	}
}

type maintenanceStore struct {
	dir     string
	mu      sync.Mutex
	ops     map[string]*maintenanceFence
	loadErr error
}

func loadMaintenance(dir string) *maintenanceStore {
	m := &maintenanceStore{dir: dir, ops: map[string]*maintenanceFence{}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.loadErr = err
		return m
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		m.loadErr = err
		return m
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			m.loadErr = err
			continue
		}
		var fence maintenanceFence
		if err := json.Unmarshal(data, &fence); err != nil || !maintenanceIDPattern.MatchString(fence.ID) {
			m.loadErr = errors.New("invalid maintenance journal")
			continue
		}
		if fence.Results == nil {
			fence.Results = map[string]string{}
		}
		m.ops[fence.ID] = &fence
	}
	return m
}

func (m *maintenanceStore) save(fence *maintenanceFence) error {
	if fence.Results == nil {
		fence.Results = map[string]string{}
	}
	data, err := json.Marshal(fence)
	if err != nil {
		return err
	}
	path := filepath.Join(m.dir, fence.ID+".json")
	tmp, err := os.CreateTemp(m.dir, ".fence-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	if dir, err := os.Open(m.dir); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func (m *maintenanceStore) active(hash metainfo.Hash) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, fence := range m.ops {
		if fence.Manifest.LibraryOnly {
			continue
		}
		if fence.Manifest.InfoHash != hash.HexString() {
			continue
		}
		switch fence.State {
		case maintenanceFinalized, maintenanceCancelled:
			continue
		}
		return true
	}
	return false
}

func (m *maintenanceStore) response(id string) (maintenanceResponse, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fence, ok := m.ops[id]
	if !ok {
		return maintenanceResponse{}, false
	}
	return fence.response(), true
}

func (a *api) maintenanceHolds(hash metainfo.Hash) bool {
	return a.maintenance != nil && a.maintenance.active(hash)
}

func (a *api) maintenanceRoutes(mux *http.ServeMux) {
	guard := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !a.maintenanceAuthorized(w, r) {
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /maintenance", guard(a.maintenanceInventory))
	mux.HandleFunc("GET /maintenance/{id}", guard(a.maintenanceStatus))
	mux.HandleFunc("POST /maintenance/{id}/prepare", guard(a.maintenancePrepare))
	mux.HandleFunc("POST /maintenance/{id}/unlink", guard(a.maintenanceUnlink))
	mux.HandleFunc("POST /maintenance/{id}/finalize", guard(a.maintenanceFinish))
	mux.HandleFunc("POST /maintenance/{id}/cancel", guard(a.maintenanceFinish))
	mux.HandleFunc("GET /maintenance/torrents/{hash}/files", guard(a.maintenanceTorrentFiles))
	mux.HandleFunc("POST /maintenance/torrent-files", guard(a.maintenanceStoredTorrentFiles))
}

func (a *api) maintenanceAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if a.token == "" {
		writeError(w, http.StatusServiceUnavailable, "maintenance_unavailable", errors.New("maintenance is not configured"))
		return false
	}
	if r.Header.Get("Origin") != "" {
		writeError(w, http.StatusForbidden, "maintenance_forbidden", errors.New("browser requests are not allowed"))
		return false
	}
	provided := r.Header.Get("X-Torsher-Maintenance-Token")
	if len(provided) != len(a.token) || subtle.ConstantTimeCompare([]byte(provided), []byte(a.token)) != 1 {
		writeError(w, http.StatusForbidden, "maintenance_forbidden", errors.New("invalid maintenance token"))
		return false
	}
	if r.Method != http.MethodGet {
		if contentType := r.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
			writeError(w, http.StatusUnsupportedMediaType, "maintenance_content_type", errors.New("application/json required"))
			return false
		}
	}
	return true
}

func (a *api) maintenanceInventory(w http.ResponseWriter, _ *http.Request) {
	if a.maintenance == nil || a.maintenance.loadErr != nil {
		writeError(w, http.StatusServiceUnavailable, "maintenance_unavailable", errors.New("maintenance journal is unavailable"))
		return
	}
	a.maintenance.mu.Lock()
	fences := make([]maintenanceResponse, 0, len(a.maintenance.ops))
	for _, fence := range a.maintenance.ops {
		fences = append(fences, fence.response())
	}
	a.maintenance.mu.Unlock()
	writeJSON(w, http.StatusOK, fences)
}

func (a *api) maintenanceStatus(w http.ResponseWriter, r *http.Request) {
	response, ok := a.maintenance.response(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "operation_not_found", errors.New("unknown maintenance operation"))
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *api) maintenancePrepare(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !maintenanceIDPattern.MatchString(id) {
		writeError(w, http.StatusBadRequest, "invalid_id", errors.New("invalid operation id"))
		return
	}
	if a.maintenance.loadErr != nil {
		writeError(w, http.StatusServiceUnavailable, "maintenance_unavailable", errors.New("maintenance journal is unavailable"))
		return
	}
	var manifest detachManifest
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&manifest); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_manifest", err)
		return
	}
	if err := validateManifest(manifest); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_manifest", err)
		return
	}
	if manifest.LibraryOnly && r.URL.Query().Get("require_verified") == "true" {
		writeError(w, http.StatusBadRequest, "invalid_manifest", errors.New("library-only operations cannot require verification"))
		return
	}
	if err := verifyManifestIdentities(manifest); err != nil {
		writeError(w, http.StatusConflict, "source_manifest_changed", err)
		return
	}
	requireVerified := r.URL.Query().Get("require_verified") == "true"

	a.maintenance.mu.Lock()
	defer a.maintenance.mu.Unlock()
	if existing, ok := a.maintenance.ops[id]; ok {
		if !sameManifest(existing.Manifest, manifest) {
			writeError(w, http.StatusConflict, "manifest_conflict", errors.New("operation id is bound to another manifest"))
			return
		}
		if existing.State == maintenancePending {
			// A previous prepare was interrupted before the detach completed.
			if err := a.resumeDetach(existing); err != nil {
				existing.Error = err.Error()
				_ = a.maintenance.save(existing)
				writeError(w, http.StatusConflict, "storage_not_closed", err)
				return
			}
		}
		writeJSON(w, http.StatusOK, existing.response())
		return
	}
	for _, fence := range a.maintenance.ops {
		if fence.State == maintenanceFinalized || fence.State == maintenanceCancelled {
			continue
		}
		if fence.Manifest.InfoHash == manifest.InfoHash && !manifest.LibraryOnly {
			writeError(w, http.StatusConflict, "maintenance_held", errors.New("another operation holds this torrent"))
			return
		}
		for _, held := range fence.Manifest.Paths {
			for _, wanted := range manifest.Paths {
				if held.Path == wanted.Path {
					writeError(w, http.StatusConflict, "path_conflict", errors.New("path is held by another operation"))
					return
				}
			}
		}
	}
	fence := &maintenanceFence{
		ID: id, Manifest: manifest, State: maintenancePending,
		Results: map[string]string{}, RequireVerified: requireVerified,
	}
	if manifest.LibraryOnly {
		fence.State = maintenanceDetached
		a.maintenance.ops[id] = fence
		if err := a.maintenance.save(fence); err != nil {
			delete(a.maintenance.ops, id)
			writeError(w, http.StatusInternalServerError, "journal_failed", err)
			return
		}
		writeJSON(w, http.StatusOK, fence.response())
		return
	}

	hash, err := hashFromHex(manifest.InfoHash)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_manifest", err)
		return
	}
	t := a.lookup(hash)
	if t == nil {
		writeError(w, http.StatusNotFound, "torrent_not_found", errors.New("torrent is not in the engine"))
		return
	}
	saved := a.savedOf(t)
	if t.info.NumPieces() != manifest.PieceCount {
		writeError(w, http.StatusConflict, "source_manifest_changed", errors.New("piece count does not match the torrent"))
		return
	}
	if manifest.SourceRoot != "" && manifest.SourceRoot != t.dir {
		writeError(w, http.StatusConflict, "source_manifest_changed", errors.New("source root does not match the torrent"))
		return
	}
	if requireVerified && saved.Private && !saved.LeftZeroAccepted {
		writeError(w, http.StatusConflict, "torrent_obligation_unmet",
			errors.New("private torrent has no verified tracker acknowledgement"))
		return
	}
	if a.moving(hash) {
		writeMoving(w)
		return
	}
	if t.readers > 0 {
		writeError(w, http.StatusConflict, "resource_busy", errors.New("torrent is being streamed"))
		return
	}
	fence.VerifiedForDetach = requireVerified && saved.Private && saved.LeftZeroAccepted
	fence.RestoreMeta = metaBytes(t.meta)
	restore := saved
	fence.RestoreSession = &restore
	a.maintenance.ops[id] = fence
	if err := a.maintenance.save(fence); err != nil {
		delete(a.maintenance.ops, id)
		writeError(w, http.StatusInternalServerError, "journal_failed", err)
		return
	}
	if err := a.detach(t); err != nil {
		delete(a.maintenance.ops, id)
		_ = os.Remove(filepath.Join(a.maintenance.dir, id+".json"))
		writeError(w, http.StatusConflict, "storage_not_closed", err)
		return
	}
	_ = a.store.forget(hash)
	fence.State = maintenanceDetached
	if err := a.maintenance.save(fence); err != nil {
		fence.Error = err.Error()
		writeError(w, http.StatusInternalServerError, "journal_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, fence.response())
}

// resumeDetach completes an interrupted prepare. The session record is the
// source of truth: a live torrent is detached again, an already removed record
// means detaching finished before the journal update.
func (a *api) resumeDetach(fence *maintenanceFence) error {
	hash, err := hashFromHex(fence.Manifest.InfoHash)
	if err != nil {
		return err
	}
	if t := a.lookup(hash); t != nil {
		if err := a.detach(t); err != nil {
			return err
		}
	}
	_ = a.store.forget(hash)
	fence.State = maintenanceDetached
	return a.maintenance.save(fence)
}

// reattachFromFence restores the saved session and reopens the torrent after a
// cancelled maintenance; libtorrent rechecks the recovered files.
func (a *api) reattachFromFence(fence *maintenanceFence) error {
	policy := *fence.RestoreSession
	if policy.Private {
		policy.AwaitingAdmission = true
		policy.LeftZeroAccepted = false
		policy.StartAnnounceState = announceNotSent
	}
	meta, err := metainfo.Load(strings.NewReader(string(fence.RestoreMeta)))
	if err != nil {
		return err
	}
	info, err := meta.UnmarshalInfo()
	if err != nil {
		return err
	}
	if err := a.store.save(meta, func(saved *savedTorrent) { *saved = policy }); err != nil {
		return err
	}
	entry, err := a.newTorrent(meta, &info, torrentDir(a.downloads, policy.Dir), policy)
	if err != nil {
		return err
	}
	a.applyPolicy(entry)
	return nil
}

func (a *api) recoverMaintenance() {
	if a.maintenance == nil {
		return
	}
	a.maintenance.mu.Lock()
	defer a.maintenance.mu.Unlock()
	for _, fence := range a.maintenance.ops {
		if fence.State != maintenanceReattaching || fence.RestoreSession == nil {
			continue
		}
		if err := a.reattachFromFence(fence); err != nil {
			fence.Error = err.Error()
			_ = a.maintenance.save(fence)
			continue
		}
		fence.State = maintenanceCancelled
		fence.Results = map[string]string{}
		fence.RestoreMeta = nil
		fence.RestoreSession = nil
		_ = a.maintenance.save(fence)
	}
}

func (a *api) maintenanceUnlink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Index *int `json:"index"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body); err != nil || body.Index == nil {
		writeError(w, http.StatusBadRequest, "invalid_index", errors.New("index is required"))
		return
	}
	a.maintenance.mu.Lock()
	defer a.maintenance.mu.Unlock()
	fence, ok := a.maintenance.ops[r.PathValue("id")]
	if !ok {
		writeError(w, http.StatusNotFound, "operation_not_found", errors.New("unknown maintenance operation"))
		return
	}
	if fence.State != maintenanceDetached && fence.State != maintenanceDeleting {
		writeError(w, http.StatusConflict, "operation_not_detached", errors.New("operation is not detached"))
		return
	}
	index := *body.Index
	if index < 0 || index >= len(fence.Manifest.Paths) {
		writeError(w, http.StatusBadRequest, "invalid_index", errors.New("index is out of range"))
		return
	}
	key := fmt.Sprint(index)
	if fence.Results[key] == "removed" {
		writeJSON(w, http.StatusOK, fence.response())
		return
	}
	item := fence.Manifest.Paths[index]
	stage := fmt.Sprintf(".torsher-maintenance-%s.%d", fence.ID, index)
	if item.BaselineAbsent {
		if err := confirmMaintenanceUnchanged(item, stage); err != nil {
			writeError(w, http.StatusConflict, "source_manifest_changed", err)
			return
		}
		writeJSON(w, http.StatusOK, fence.response())
		return
	}
	fence.State = maintenanceDeleting
	fence.Results[key] = "staged"
	if err := a.maintenance.save(fence); err != nil {
		writeError(w, http.StatusInternalServerError, "journal_failed", err)
		return
	}
	if err := safeMaintenanceUnlink(item, stage); err != nil {
		fence.Results[key] = ""
		delete(fence.Results, key)
		fence.Error = err.Error()
		_ = a.maintenance.save(fence)
		writeError(w, http.StatusConflict, "unlink_blocked", err)
		return
	}
	fence.Results[key] = "removed"
	fence.Error = ""
	if err := a.maintenance.save(fence); err != nil {
		writeError(w, http.StatusInternalServerError, "journal_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, fence.response())
}

func (a *api) maintenanceFinish(w http.ResponseWriter, r *http.Request) {
	a.maintenance.mu.Lock()
	defer a.maintenance.mu.Unlock()
	fence, ok := a.maintenance.ops[r.PathValue("id")]
	if !ok {
		writeError(w, http.StatusNotFound, "operation_not_found", errors.New("unknown maintenance operation"))
		return
	}
	cancel := strings.HasSuffix(r.URL.Path, "/cancel")
	if cancel {
		a.cancelMaintenance(w, fence)
		return
	}
	if fence.State == maintenanceFinalized {
		writeJSON(w, http.StatusOK, fence.response())
		return
	}
	for index, item := range fence.Manifest.Paths {
		key := fmt.Sprint(index)
		if item.BaselineAbsent {
			if err := confirmMaintenanceUnchanged(item, ""); err != nil {
				writeError(w, http.StatusConflict, "operation_incomplete", err)
				return
			}
			continue
		}
		if fence.Results[key] != "removed" {
			writeError(w, http.StatusConflict, "operation_incomplete",
				fmt.Errorf("path %d is not removed", index))
			return
		}
	}
	fence.State = maintenanceFinalized
	fence.Results = map[string]string{}
	fence.RestoreMeta = nil
	fence.RestoreSession = nil
	if err := a.maintenance.save(fence); err != nil {
		writeError(w, http.StatusInternalServerError, "journal_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, fence.response())
}

func (a *api) cancelMaintenance(w http.ResponseWriter, fence *maintenanceFence) {
	if fence.State == maintenanceCancelled {
		writeJSON(w, http.StatusOK, fence.response())
		return
	}
	for _, result := range fence.Results {
		if result == "removed" {
			writeError(w, http.StatusConflict, "operation_partial", errors.New("files were already removed"))
			return
		}
	}
	stage := func(index int) string {
		return fmt.Sprintf(".torsher-maintenance-%s.%d", fence.ID, index)
	}
	// Restore anything that was staged but not removed, then confirm every
	// original is intact before reattaching.
	for index, item := range fence.Manifest.Paths {
		if fence.Results[fmt.Sprint(index)] == "staged" && !item.BaselineAbsent {
			if err := restoreMaintenanceStage(item, stage(index)); err != nil {
				writeError(w, http.StatusConflict, "operation_partial", err)
				return
			}
		}
		if err := confirmMaintenanceUnchanged(item, ""); err != nil {
			writeError(w, http.StatusConflict, "operation_partial", err)
			return
		}
	}
	if !fence.Manifest.LibraryOnly && fence.RestoreSession != nil {
		fence.State = maintenanceReattaching
		_ = a.maintenance.save(fence)
		meta, err := metainfo.Load(strings.NewReader(string(fence.RestoreMeta)))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "metadata_unavailable", err)
			return
		}
		info, err := meta.UnmarshalInfo()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "metadata_unavailable", err)
			return
		}
		policy := *fence.RestoreSession
		if policy.Private {
			// A cancelled private torrent must be admitted again before it
			// announces; the previous tracker evidence no longer applies.
			policy.AwaitingAdmission = true
			policy.LeftZeroAccepted = false
			policy.StartAnnounceState = announceNotSent
		}
		dir := torrentDir(a.downloads, policy.Dir)
		if err := a.store.save(meta, func(saved *savedTorrent) { *saved = policy }); err != nil {
			writeError(w, http.StatusInternalServerError, "journal_failed", err)
			return
		}
		entry, err := a.newTorrent(meta, &info, dir, policy)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "reattach_failed", err)
			return
		}
		a.applyPolicy(entry)
	}
	fence.State = maintenanceCancelled
	fence.Results = map[string]string{}
	fence.RestoreMeta = nil
	fence.RestoreSession = nil
	if err := a.maintenance.save(fence); err != nil {
		writeError(w, http.StatusInternalServerError, "journal_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, fence.response())
}

func (a *api) maintenanceTorrentFiles(w http.ResponseWriter, r *http.Request) {
	hash, ok := hashOf(w, r)
	if !ok {
		return
	}
	t := a.lookup(hash)
	if t == nil {
		writeError(w, http.StatusNotFound, "torrent_not_found", errors.New("torrent is not in the engine"))
		return
	}
	if a.moving(hash) {
		writeMoving(w)
		return
	}
	paths := make([]string, 0, len(t.files))
	for _, file := range t.files {
		paths = append(paths, file.Abs)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"root": t.dir, "paths": paths, "pieceCount": t.info.NumPieces(), "private": a.savedOf(t).Private,
	})
}

func (a *api) maintenanceStoredTorrentFiles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Root string `json:"root"`
		Hash string `json:"hash"`
		Meta []byte `json:"meta"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_manifest", err)
		return
	}
	if !filepath.IsAbs(body.Root) {
		writeError(w, http.StatusBadRequest, "invalid_manifest", errors.New("root must be absolute"))
		return
	}
	meta, err := metainfo.Load(strings.NewReader(string(body.Meta)))
	if err != nil {
		writeError(w, http.StatusBadRequest, "metadata_mismatch", err)
		return
	}
	if meta.HashInfoBytes().HexString() != body.Hash {
		writeError(w, http.StatusBadRequest, "metadata_mismatch", errors.New("metadata hash does not match"))
		return
	}
	info, err := meta.UnmarshalInfo()
	if err != nil {
		writeError(w, http.StatusBadRequest, "metadata_mismatch", err)
		return
	}
	root := filepath.Clean(body.Root)
	paths := make([]string, 0, len(info.UpvertedFiles()))
	for _, file := range filesOf(root, &info) {
		if !insideDir(root, file.Abs) {
			writeError(w, http.StatusConflict, "storage_path_conflict", errors.New("file is outside the root"))
			return
		}
		paths = append(paths, file.Abs)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"root": root, "paths": paths, "pieceCount": info.NumPieces(), "private": privateInfo(meta),
	})
}

func validateManifest(manifest detachManifest) error {
	if manifest.LibraryOnly {
		if manifest.InfoHash != "" || manifest.PieceCount != 0 || manifest.SourceRoot != "" || len(manifest.Paths) == 0 {
			return errors.New("invalid library-only manifest")
		}
	} else {
		if _, err := hashFromHex(manifest.InfoHash); err != nil {
			return err
		}
		if manifest.PieceCount < 1 || manifest.PieceCount > 10_000_000 {
			return errors.New("invalid piece count")
		}
		if len(manifest.Paths) == 0 && manifest.SourceRoot == "" {
			return errors.New("manifest has no paths")
		}
	}
	if manifest.SourceRoot != "" && !filepath.IsAbs(manifest.SourceRoot) {
		return errors.New("sourceRoot must be absolute")
	}
	seen := map[string]bool{}
	for _, item := range manifest.Paths {
		if !filepath.IsAbs(item.Root) || !filepath.IsAbs(item.Path) {
			return errors.New("manifest paths must be absolute")
		}
		if filepath.Clean(item.Root) != item.Root || filepath.Clean(item.Path) != item.Path {
			return errors.New("manifest paths must be clean")
		}
		if !isInside(item.Root, item.Path) {
			return errors.New("path is outside its root")
		}
		if item.Device == 0 || item.Inode == 0 {
			return errors.New("path has no identity")
		}
		if item.Size < 0 {
			return errors.New("negative size")
		}
		if seen[item.Path] {
			return errors.New("duplicate path")
		}
		seen[item.Path] = true
		if manifest.LibraryOnly && item.BaselineAbsent {
			return errors.New("library path cannot be absent")
		}
	}
	return nil
}

func sameManifest(a, b detachManifest) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

func hashFromHex(text string) (metainfo.Hash, error) {
	var hash metainfo.Hash
	if len(text) != 40 {
		return hash, errors.New("invalid infohash")
	}
	return hash, hash.FromHexString(text)
}

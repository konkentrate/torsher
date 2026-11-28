//go:build rasterbar

package rasterbar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

type testEngine struct {
	api      *api
	server   *httptest.Server
	dir      string
	stateDir string
}

func newTestEngine(t *testing.T, downloads string) *testEngine {
	t.Helper()
	return newTestEngineAt(t, downloads, t.TempDir())
}

func newTestEngineAt(t *testing.T, downloads, stateDir string) *testEngine {
	t.Helper()
	store, err := newSessionStore(filepath.Join(stateDir, "torrents"))
	if err != nil {
		t.Fatal(err)
	}
	sess, err := Open(Options{Listen: "127.0.0.1:0", DHT: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	engine := newAPI(sess, store, downloads, liveSettings{ConnsPerTorrent: 50}, logger)
	server := httptest.NewServer(engine.routes())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	engine.start(ctx, 100*time.Millisecond)
	t.Cleanup(cancel)
	return &testEngine{api: engine, server: server, dir: downloads, stateDir: stateDir}
}

func (e *testEngine) post(t *testing.T, path string, body []byte) *http.Response {
	t.Helper()
	resp, err := http.Post(e.server.URL+path, "application/x-bittorrent", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (e *testEngine) list(t *testing.T) []torrentState {
	t.Helper()
	resp, err := http.Get(e.server.URL + "/torrents")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var states []torrentState
	if err := json.NewDecoder(resp.Body).Decode(&states); err != nil {
		t.Fatal(err)
	}
	return states
}

func (e *testEngine) state(t *testing.T, hash string) torrentState {
	t.Helper()
	for _, state := range e.list(t) {
		if state.InfoHash == hash {
			return state
		}
	}
	t.Fatalf("torrent %s is not listed", hash)
	return torrentState{}
}

func connectEnginePeer(t *testing.T, seeder *Session, seedID int, engine *testEngine) {
	t.Helper()
	engine.api.mu.Lock()
	if len(engine.api.torrents) == 0 {
		engine.api.mu.Unlock()
		t.Fatal("engine has no torrent")
	}
	leechID := engine.api.torrents[0].id
	engine.api.mu.Unlock()
	connectLeecher(t, seeder, seedID, engine.api.sess, leechID)
}

func (e *testEngine) wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitFor(t, 120*time.Second, what, cond)
}

func infohashOf(t *testing.T, meta []byte) string {
	return mustMeta(t, meta).HashInfoBytes().HexString()
}

func mustMeta(t *testing.T, data []byte) *metainfo.MetaInfo {
	t.Helper()
	meta, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func TestWorkerLifecycleStreamAndRestart(t *testing.T) {
	content := testContent(6 << 20)
	tracker, srv := newMockTracker(t)
	meta := buildTorrent(t, "film.bin", 256<<10, content, srv.URL+"/announce", false)
	hash := infohashOf(t, meta)

	seedDir := t.TempDir()
	writeContent(t, seedDir, "film.bin", content)
	seeder := newSession(t, Options{DHT: false})
	seedID, err := seeder.Add(meta, seedDir, []int{0}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "seeder", func() bool {
		st, ok := seeder.Status(seedID)
		return ok && st.HavePieces == st.NumPieces
	})

	downloads := t.TempDir()
	engine := newTestEngine(t, downloads)
	resp := engine.post(t, "/torrents?files=0", meta)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("add: %s %s", resp.Status, body)
	}

	engine.wait(t, "download complete", func() bool {
		states := engine.list(t)
		return len(states) == 1 && states[0].VerifiedComplete && states[0].BytesCompleted == int64(len(content))
	})
	state := engine.state(t, hash)
	if state.BytesWanted != int64(len(content)) || state.WantedCompleted != int64(len(content)) {
		t.Fatalf("selection accounting: %+v", state)
	}
	if state.FileProgress[0] != int64(len(content)) {
		t.Fatalf("file progress %v", state.FileProgress)
	}

	statsResp, err := http.Get(engine.server.URL + "/torrents/" + hash + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	var stats statsResponse
	_ = json.NewDecoder(statsResp.Body).Decode(&stats)
	statsResp.Body.Close()
	if strings.Contains(stats.Pieces, "0") {
		t.Fatalf("pieces are not complete: %s", stats.Pieces)
	}

	// Range read from the engine: the bytes must match the source.
	rangeResp, err := http.Get(engine.server.URL + "/torrents/" + hash + "/files/0/stream?window=4194304")
	if err != nil {
		t.Fatal(err)
	}
	rangeResp.Body.Close()
	req, _ := http.NewRequest(http.MethodGet, engine.server.URL+"/torrents/"+hash+"/files/0/stream", nil)
	req.Header.Set("Range", "bytes=1048576-1572863")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status %s", resp2.Status)
	}
	if readErr != nil {
		t.Logf("read error: %v; file stat: %v", readErr, func() any {
			st, err := os.Stat(filepath.Join(engine.dir, "seek.bin"))
			if err != nil {
				return err
			}
			return st.Size()
		}())
	}
	if !bytes.Equal(got, content[1048576:1572864]) {
		t.Fatal("streamed bytes differ from the source")
	}

	// Pause survives a restart and the payload is reused, not downloaded again.
	if err := engine.api.store.save(mustMeta(t, meta), func(saved *savedTorrent) { saved.Paused = true }); err != nil {
		t.Fatal(err)
	}
	engine.server.Close()
	engine.api.shutdown()

	restarted := newTestEngineAt(t, downloads, engine.stateDir)
	restarted.api.restore()
	states := restarted.list(t)
	if len(states) != 1 {
		t.Fatalf("restored %d torrents", len(states))
	}
	if !states[0].Paused {
		t.Fatal("pause was not restored")
	}
	resume, err := http.Post(restarted.server.URL+"/torrents/"+hash+"/resume", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resume.Body.Close()
	restarted.wait(t, "recheck after restart", func() bool {
		states := restarted.list(t)
		return len(states) == 1 && states[0].BytesCompleted == int64(len(content))
	})

	// Delete removes the payload and the session record.
	del, err := http.NewRequest(http.MethodDelete, restarted.server.URL+"/torrents/"+hash+"?delete_files=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	delResp, err := http.DefaultClient.Do(del)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete: %s", delResp.Status)
	}
	if _, err := os.Stat(filepath.Join(downloads, "film.bin")); !os.IsNotExist(err) {
		t.Fatalf("payload was not deleted: %v", err)
	}
	if len(restarted.list(t)) != 0 {
		t.Fatal("torrent still listed after delete")
	}
	_ = tracker
}

func TestWorkerPrivateAnnounceAndAdmission(t *testing.T) {
	content := testContent(2 << 20)
	tracker, srv := newMockTracker(t)
	meta := buildTorrent(t, "private.bin", 256<<10, content, srv.URL+"/announce", true)
	hash := infohashOf(t, meta)

	seedDir := t.TempDir()
	writeContent(t, seedDir, "private.bin", content)
	seeder := newSession(t, Options{DHT: false})
	seedID, err := seeder.Add(meta, seedDir, []int{0}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "seeder", func() bool {
		st, ok := seeder.Status(seedID)
		return ok && st.HavePieces == st.NumPieces
	})

	engine := newTestEngine(t, t.TempDir())
	resp := engine.post(t, "/torrents", meta)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add private: %s %s", resp.Status, body)
	}
	state := engine.state(t, hash)
	if !state.IsPrivate || !state.FullDownload || !state.AwaitingAdmission || !state.Paused {
		t.Fatalf("private admission state: %+v", state)
	}
	before := len(tracker.snapshot())
	time.Sleep(500 * time.Millisecond)
	if after := len(tracker.snapshot()); after != before {
		t.Fatalf("private torrent announced before admission: %d new announces", after-before)
	}

	resumeResp, err := http.Post(engine.server.URL+"/torrents/"+hash+"/resume?admitted=true", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resumeResp.Body.Close()
	if resumeResp.StatusCode != http.StatusNoContent {
		t.Fatalf("resume: %s", resumeResp.Status)
	}
	engine.wait(t, "private download", func() bool {
		states := engine.list(t)
		return len(states) == 1 && states[0].BytesCompleted == int64(len(content))
	})
	ok := waitForSoft(t, 20*time.Second, func() bool {
		started := 0
		for _, a := range tracker.snapshot() {
			if a.Event == "started" {
				started++
			}
		}
		return started == 2 // seeder + worker, once each
	})
	if !ok {
		var events []string
		for _, a := range tracker.snapshot() {
			events = append(events, a.Event+"/"+a.PeerID[:8])
		}
		t.Fatalf("no private started announce; tracker events %v; state %+v", events, engine.state(t, hash))
	}
	var workerStarts int
	for _, a := range tracker.snapshot() {
		if a.Event == "started" {
			workerStarts++
		}
	}
	if workerStarts != 2 {
		t.Fatalf("started announces: %d, want one per session", workerStarts)
	}
	engine.wait(t, "tracker acknowledgement", func() bool {
		return engine.state(t, hash).StartAnnounceState == announceAccepted
	})
	state = engine.state(t, hash)
	if state.Selected == nil {
		t.Fatal("private torrent selection must be an array")
	}
}

func TestWorkerSeekPrioritizesWindow(t *testing.T) {
	const pieceLength = 256 << 10
	const size = 48 << 20
	content := testContent(size)
	tracker, srv := newMockTracker(t)
	meta := buildTorrent(t, "seek.bin", pieceLength, content, srv.URL+"/announce", false)
	hash := infohashOf(t, meta)

	seedDir := t.TempDir()
	writeContent(t, seedDir, "seek.bin", content)
	seeder := newSession(t, Options{DHT: false, UploadLimit: 1 << 20})
	seedID, err := seeder.Add(meta, seedDir, []int{0}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 60*time.Second, "seeder", func() bool {
		st, ok := seeder.Status(seedID)
		return ok && st.HavePieces == st.NumPieces
	})
	waitTrackerPeer(t, tracker)

	engine := newTestEngine(t, t.TempDir())
	// Streaming only: no full-file selection, so the window drives the picker.
	resp := engine.post(t, "/torrents", meta)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add: %s", resp.Status)
	}
	connectEnginePeer(t, seeder, seedID, engine)

	target := int64(36 << 20)
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/torrents/%s/files/0/stream?window=%d", engine.server.URL, hash, 1<<20), nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", target, target+(64<<10)-1))
	started := time.Now()
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status %s", resp2.Status)
	}
	if !bytes.Equal(got, content[target:target+(64<<10)]) {
		first := -1
		for i := range got {
			if got[i] != content[target+int64(i)] {
				first = i
				break
			}
		}
		t.Fatalf("seeked range bytes differ: len=%d first=%d range=%v", len(got), first, resp2.Header.Get("Content-Range"))
	}
	t.Logf("seek range read completed in %v", time.Since(started))
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("seek took %v", elapsed)
	}
}

func TestWorkerResolveMagnet(t *testing.T) {
	content := testContent(1 << 20)
	_, srv := newMockTracker(t)
	meta := buildTorrent(t, "magnet.bin", 256<<10, content, srv.URL+"/announce", false)
	hash := infohashOf(t, meta)

	seedDir := t.TempDir()
	writeContent(t, seedDir, "magnet.bin", content)
	seeder := newSession(t, Options{DHT: false})
	seedID, err := seeder.Add(meta, seedDir, []int{0}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "seeder", func() bool {
		st, ok := seeder.Status(seedID)
		return ok && st.HavePieces == st.NumPieces
	})

	engine := newTestEngine(t, t.TempDir())
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&tr=%s", hash, url.QueryEscape(srv.URL+"/announce"))
	resp, err := http.Post(engine.server.URL+"/torrents/resolve?timeout_ms=20000", "text/plain", strings.NewReader(magnet))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resolve: %s %s", resp.Status, data)
	}
	resolved, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if resolved.HashInfoBytes().HexString() != hash {
		t.Fatal("resolved metainfo has another infohash")
	}
}

func TestWorkerInspectReportsTrackerIdentity(t *testing.T) {
	const announce = "http://tracker.example:8080/announce?passkey=secret"
	meta := buildTorrent(t, "identity.bin", 256<<10, testContent(256<<10), announce, true)
	engine := newTestEngine(t, t.TempDir())
	resp := engine.post(t, "/torrents/inspect", meta)
	defer resp.Body.Close()
	var details torrentDetails
	if err := json.NewDecoder(resp.Body).Decode(&details); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(announce))
	if details.TrackerFingerprint != fmt.Sprintf("%x", sum) {
		t.Fatalf("fingerprint %q", details.TrackerFingerprint)
	}
	if details.PrimaryTrackerHost != "tracker.example" {
		t.Fatalf("host %q", details.PrimaryTrackerHost)
	}
}

func TestWorkerPrivateAnnouncesOneTracker(t *testing.T) {
	content := testContent(1 << 20)
	primary, primarySrv := newMockTracker(t)
	mirror, mirrorSrv := newMockTracker(t)
	meta := buildTorrentWithTrackers(t, "one-tracker.bin", 256<<10, content,
		[]string{primarySrv.URL + "/announce", mirrorSrv.URL + "/announce"}, true)
	hash := infohashOf(t, meta)

	engine := newTestEngine(t, t.TempDir())
	resp := engine.post(t, "/torrents?admitted=true&files=0", meta)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add: %s %s", resp.Status, body)
	}
	waitFor(t, 30*time.Second, "primary announce", func() bool {
		for _, a := range primary.snapshot() {
			if a.Event == "started" {
				return true
			}
		}
		return false
	})
	time.Sleep(2 * time.Second)
	if announces := mirror.snapshot(); len(announces) != 0 {
		t.Fatalf("private torrent announced to a second tracker: %v", announces)
	}
	state := engine.state(t, hash)
	if !state.IsPrivate {
		t.Fatalf("private state: %+v", state)
	}
}

func TestSessionRecordCompatibility(t *testing.T) {
	dir := t.TempDir()
	store, err := newSessionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta := buildTorrent(t, "x.bin", 256<<10, testContent(512<<10), "http://127.0.0.1:1/announce", true)
	// Fields written by the anacrolix engine must survive a read/write cycle.
	legacy := `{"selected":[0],"first":[0],"paused":true,"private":true,"awaitingAdmission":true,"seededSeconds":42,"dir":"/data/x","seed":false,"uploaded":1234,"guardedPaths":["/data/x/x.bin"],"guardedOperationId":"op"}`
	if err := os.WriteFile(store.statePath(mustMeta(t, meta).HashInfoBytes()), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.save(mustMeta(t, meta), func(saved *savedTorrent) { saved.SeededSeconds = 43 }); err != nil {
		t.Fatal(err)
	}
	saved, ok := store.get(mustMeta(t, meta).HashInfoBytes())
	if !ok {
		t.Fatal("record missing")
	}
	if len(saved.Selected) != 1 || !saved.Private || !saved.AwaitingAdmission || saved.Dir != "/data/x" ||
		saved.Seed == nil || *saved.Seed || saved.Uploaded != 1234 || len(saved.GuardedPaths) != 1 ||
		saved.GuardedOperationID != "op" || saved.SeededSeconds != 43 {
		t.Fatalf("record lost fields: %+v", saved)
	}
}

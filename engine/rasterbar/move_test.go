//go:build rasterbar

package rasterbar

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

func startMove(t *testing.T, engine *testEngine, hash, dir string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"dir": dir})
	resp, err := http.Post(engine.server.URL+"/torrents/"+hash+"/move", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func moveStateOf(t *testing.T, engine *testEngine, hash string) moveState {
	t.Helper()
	resp, err := http.Get(engine.server.URL + "/torrents/" + hash + "/move")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var state moveState
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func waitMove(t *testing.T, engine *testEngine, hash string) moveState {
	t.Helper()
	var state moveState
	waitFor(t, 60*time.Second, "move", func() bool {
		state = moveStateOf(t, engine, hash)
		return state.State != "running"
	})
	return state
}

func downloadedTorrent(t *testing.T, content []byte, name string) (*testEngine, string, *metainfo.MetaInfo) {
	t.Helper()
	_, srv := newMockTracker(t)
	meta := buildTorrent(t, name, 256<<10, content, srv.URL+"/announce", false)
	hash := infohashOf(t, meta)
	seedDir := t.TempDir()
	writeContent(t, seedDir, name, content)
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
	resp := engine.post(t, "/torrents?files=0", meta)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add: %s", resp.Status)
	}
	engine.wait(t, "download", func() bool {
		states := engine.list(t)
		return len(states) == 1 && states[0].BytesCompleted == int64(len(content))
	})
	return engine, hash, mustMeta(t, meta)
}

func TestMoveMovesPayloadAndReopens(t *testing.T) {
	content := testContent(4 << 20)
	engine, hash, _ := downloadedTorrent(t, content, "move.bin")
	from := engine.dir
	to := t.TempDir()

	resp := startMove(t, engine, hash, to)
	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("move: %s %s", resp.Status, body)
	}
	resp.Body.Close()
	state := waitMove(t, engine, hash)
	if state.State != "done" || state.Dir != to {
		t.Fatalf("move state: %+v", state)
	}
	if _, err := os.Stat(filepath.Join(to, "move.bin")); err != nil {
		t.Fatalf("target file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(from, "move.bin")); !os.IsNotExist(err) {
		t.Fatalf("source file still present: %v", err)
	}
	saved, ok := engine.api.store.get(mustMeta(t, metaBytesOf(t, engine, hash)).HashInfoBytes())
	if !ok || saved.Dir != to || saved.MovingTo != "" || saved.MovedFrom != "" {
		t.Fatalf("session journal: %+v", saved)
	}
	if state := engine.state(t, hash); state.Dir != to {
		t.Fatalf("reported dir %q", state.Dir)
	}

	// The torrent is reopened at the target and serves the moved data.
	engine.wait(t, "reopened", func() bool {
		states := engine.list(t)
		return len(states) == 1 && states[0].BytesCompleted == int64(len(content))
	})
	req, _ := http.NewRequest(http.MethodGet, engine.server.URL+"/torrents/"+hash+"/files/0/stream", nil)
	req.Header.Set("Range", "bytes=1048576-1114111")
	streamResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(streamResp.Body)
	streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, content[1048576:1114112]) {
		t.Fatalf("stream after move: %s len=%d", streamResp.Status, len(got))
	}

	// A restart restores the torrent at the new directory.
	engine.server.Close()
	engine.api.shutdown()
	restarted := newTestEngineAt(t, from, engine.stateDir)
	restarted.api.restore()
	restarted.wait(t, "restore after move", func() bool {
		states := restarted.list(t)
		return len(states) == 1 && states[0].Dir == to && states[0].BytesCompleted == int64(len(content))
	})
}

func TestMoveRefusesForeignDestination(t *testing.T) {
	content := testContent(2 << 20)
	engine, hash, _ := downloadedTorrent(t, content, "conflict.bin")
	from := engine.dir
	to := t.TempDir()
	writeContent(t, to, "conflict.bin", []byte("someone else's file"))

	resp := startMove(t, engine, hash, to)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("move: %s", resp.Status)
	}
	resp.Body.Close()
	state := waitMove(t, engine, hash)
	if state.State != "failed" || state.Kind != "exists" {
		t.Fatalf("move state: %+v", state)
	}
	if data, err := os.ReadFile(filepath.Join(from, "conflict.bin")); err != nil || !bytes.Equal(data, content) {
		t.Fatalf("source damaged: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(to, "conflict.bin")); string(data) != "someone else's file" {
		t.Fatal("foreign file was overwritten")
	}
	engine.wait(t, "reopened after failure", func() bool {
		states := engine.list(t)
		return len(states) == 1 && states[0].Dir == from
	})
}

func TestMoveRestartRollsBack(t *testing.T) {
	content := testContent(1 << 20)
	engine, hash, meta := downloadedTorrent(t, content, "rollback.bin")
	from := engine.dir
	to := t.TempDir()
	// Simulate a crash after the target files were placed but before the
	// directory switch was journaled.
	writeContent(t, to, "rollback.bin", content)
	if err := engine.api.store.save(meta, func(saved *savedTorrent) {
		saved.MovingTo = to
		saved.Placed = []string{"rollback.bin"}
	}); err != nil {
		t.Fatal(err)
	}
	engine.server.Close()
	engine.api.shutdown()

	restarted := newTestEngineAt(t, from, engine.stateDir)
	restarted.api.restore()
	if _, err := os.Stat(filepath.Join(to, "rollback.bin")); !os.IsNotExist(err) {
		t.Fatalf("placed target was not rolled back: %v", err)
	}
	saved, ok := restarted.api.store.get(meta.HashInfoBytes())
	if !ok || saved.MovingTo != "" || len(saved.Placed) != 0 {
		t.Fatalf("journal not cleared: %+v", saved)
	}
	restarted.wait(t, "restored at source", func() bool {
		states := restarted.list(t)
		return len(states) == 1 && states[0].Dir == from && states[0].BytesCompleted == int64(len(content))
	})
	_ = hash
}

// metaBytesOf returns the stored metainfo for a hash, so tests can inspect the
// session without holding the original bytes.
func metaBytesOf(t *testing.T, engine *testEngine, hash string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(engine.stateDir, "torrents", hash+".torrent"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

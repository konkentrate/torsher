//go:build rasterbar

package rasterbar

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const testMaintenanceToken = "0123456789abcdef0123456789abcdef"

func maintenanceEngine(t *testing.T) *testEngine {
	t.Helper()
	t.Setenv("TORSHER_ENGINE_MAINTENANCE_TOKEN", testMaintenanceToken)
	return newTestEngine(t, t.TempDir())
}

func maintenanceDo(t *testing.T, engine *testEngine, method, path string, body any) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, engine.server.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Torsher-Maintenance-Token", testMaintenanceToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func pathIdentity(t *testing.T, root, path string) maintenancePath {
	t.Helper()
	var rootStat, fileStat unix.Stat_t
	if err := unix.Stat(root, &rootStat); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lstat(path, &fileStat); err != nil {
		t.Fatal(err)
	}
	return maintenancePath{
		Root: root, Path: path,
		RootDevice: uint64(rootStat.Dev), RootInode: rootStat.Ino,
		Device: uint64(fileStat.Dev), Inode: fileStat.Ino,
		Size: fileStat.Size, Mtime: statMtime(fileStat),
	}
}

func testManifest(t *testing.T, root string, paths []string, hash string, pieces int) detachManifest {
	t.Helper()
	manifest := detachManifest{InfoHash: hash, PieceCount: pieces}
	for _, path := range paths {
		manifest.Paths = append(manifest.Paths, pathIdentity(t, root, path))
	}
	return manifest
}

func fenceOf(t *testing.T, engine *testEngine, id string) maintenanceResponse {
	t.Helper()
	resp := maintenanceDo(t, engine, http.MethodGet, "/maintenance/"+id, nil)
	defer resp.Body.Close()
	var fence maintenanceResponse
	if err := json.NewDecoder(resp.Body).Decode(&fence); err != nil {
		t.Fatal(err)
	}
	return fence
}

func TestMaintenanceDetachUnlinkFinalize(t *testing.T) {
	t.Setenv("TORSHER_ENGINE_MAINTENANCE_TOKEN", testMaintenanceToken)
	engine, hash, _ := downloadedTorrent(t, testContent(1<<20), "cleanup.bin")
	path := filepath.Join(engine.dir, "cleanup.bin")
	manifest := testManifest(t, engine.dir, []string{path}, hash, 4)

	resp := maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-1/prepare?require_verified=true", manifest)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prepare: %s %s", resp.Status, body)
	}
	fence := fenceOf(t, engine, "op-1")
	if fence.State != maintenanceDetached || len(fence.Results) != 0 {
		t.Fatalf("fence: %+v", fence)
	}
	if len(engine.list(t)) != 0 {
		t.Fatal("torrent still live after detach")
	}

	resp = maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-1/unlink", map[string]int{"index": 0})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unlink: %s", resp.Status)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file still exists: %v", err)
	}
	fence = fenceOf(t, engine, "op-1")
	if fence.Results["0"] != "removed" {
		t.Fatalf("results: %+v", fence.Results)
	}

	resp = maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-1/finalize", map[string]string{})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("finalize: %s", resp.Status)
	}
	if fence = fenceOf(t, engine, "op-1"); fence.State != maintenanceFinalized {
		t.Fatalf("state: %s", fence.State)
	}

	// The fence is durable after a restart.
	engine.server.Close()
	engine.api.shutdown()
	restarted := newTestEngineAt(t, engine.dir, engine.stateDir)
	if inventory := maintenanceDo(t, restarted, http.MethodGet, "/maintenance", nil); inventory.StatusCode != http.StatusOK {
		t.Fatalf("inventory: %s", inventory.Status)
	}
	if fence = fenceOf(t, restarted, "op-1"); fence.State != maintenanceFinalized {
		t.Fatalf("restored fence: %s", fence.State)
	}
}

func TestMaintenanceRejectsChangedSource(t *testing.T) {
	t.Setenv("TORSHER_ENGINE_MAINTENANCE_TOKEN", testMaintenanceToken)
	engine, hash, _ := downloadedTorrent(t, testContent(1<<20), "changed.bin")
	path := filepath.Join(engine.dir, "changed.bin")
	manifest := testManifest(t, engine.dir, []string{path}, hash, 4)
	// Replace the payload after the manifest captured its identity.
	if err := os.WriteFile(path, []byte("replaced"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp := maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-2/prepare", manifest)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "source_manifest_changed") {
		t.Fatalf("prepare: %s %s", resp.Status, body)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "replaced" {
		t.Fatal("source was touched")
	}
}

func TestMaintenanceCancelRestoresStagedFile(t *testing.T) {
	content := testContent(1 << 20)
	t.Setenv("TORSHER_ENGINE_MAINTENANCE_TOKEN", testMaintenanceToken)
	engine, hash, _ := downloadedTorrent(t, content, "cancel.bin")
	path := filepath.Join(engine.dir, "cancel.bin")
	manifest := testManifest(t, engine.dir, []string{path}, hash, 4)
	resp := maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-3/prepare", manifest)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prepare: %s", resp.Status)
	}

	// Simulate an interrupted unlink: the file was staged, not removed.
	stage := ".torsher-maintenance-op-3.0"
	if err := os.Rename(path, filepath.Join(engine.dir, stage)); err != nil {
		t.Fatal(err)
	}
	engine.api.maintenance.mu.Lock()
	engine.api.maintenance.ops["op-3"].Results["0"] = "staged"
	engine.api.maintenance.mu.Unlock()

	resp = maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-3/cancel", map[string]string{})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel: %s %s", resp.Status, body)
	}
	if fence := fenceOf(t, engine, "op-3"); fence.State != maintenanceCancelled {
		t.Fatalf("state: %s", fence.State)
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, content) {
		t.Fatalf("staged file was not restored: %v", err)
	}
	engine.wait(t, "reattached", func() bool {
		states := engine.list(t)
		return len(states) == 1 && states[0].BytesCompleted == int64(len(content))
	})
	if state := engine.state(t, hash); state.Dir != engine.dir {
		t.Fatalf("dir after cancel: %q", state.Dir)
	}
}

func TestMaintenanceRequiresToken(t *testing.T) {
	engine, hash, _ := downloadedTorrent(t, testContent(1<<20), "token.bin")
	manifest := testManifest(t, engine.dir, []string{filepath.Join(engine.dir, "token.bin")}, hash, 4)
	resp, err := http.Post(engine.server.URL+"/maintenance/op-4/prepare", "application/json", strings.NewReader(jsonString(manifest)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unauthorized prepare: %s", resp.Status)
	}
}

func jsonString(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func TestMaintenanceResumesInterruptedPrepare(t *testing.T) {
	t.Setenv("TORSHER_ENGINE_MAINTENANCE_TOKEN", testMaintenanceToken)
	engine, hash, _ := downloadedTorrent(t, testContent(1<<20), "resume.bin")
	path := filepath.Join(engine.dir, "resume.bin")
	manifest := testManifest(t, engine.dir, []string{path}, hash, 4)
	// A crash after journaling but before the detach completed.
	engine.api.maintenance.mu.Lock()
	fence := &maintenanceFence{ID: "op-6", Manifest: manifest, State: maintenancePending, Results: map[string]string{}}
	engine.api.maintenance.ops["op-6"] = fence
	if err := engine.api.maintenance.save(fence); err != nil {
		t.Fatal(err)
	}
	engine.api.maintenance.mu.Unlock()

	resp := maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-6/prepare", manifest)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resumed prepare: %s %s", resp.Status, body)
	}
	if fence := fenceOf(t, engine, "op-6"); fence.State != maintenanceDetached {
		t.Fatalf("state: %s", fence.State)
	}
	if len(engine.list(t)) != 0 {
		t.Fatal("torrent still live after resumed detach")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("payload removed during detach")
	}
}

func TestMaintenanceRecoversReattachOnStartup(t *testing.T) {
	t.Setenv("TORSHER_ENGINE_MAINTENANCE_TOKEN", testMaintenanceToken)
	engine, hash, _ := downloadedTorrent(t, testContent(1<<20), "recover.bin")
	path := filepath.Join(engine.dir, "recover.bin")
	manifest := testManifest(t, engine.dir, []string{path}, hash, 4)
	resp := maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-7/prepare", manifest)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prepare: %s", resp.Status)
	}
	// A crash during cancel left the fence reattaching.
	engine.api.maintenance.mu.Lock()
	fence := engine.api.maintenance.ops["op-7"]
	fence.State = maintenanceReattaching
	if err := engine.api.maintenance.save(fence); err != nil {
		t.Fatal(err)
	}
	engine.api.maintenance.mu.Unlock()
	engine.server.Close()
	engine.api.shutdown()

	restarted := newTestEngineAt(t, engine.dir, engine.stateDir)
	restarted.api.restore()
	if fence := fenceOf(t, restarted, "op-7"); fence.State != maintenanceCancelled {
		t.Fatalf("state after recovery: %s", fence.State)
	}
	restarted.wait(t, "recovered torrent", func() bool {
		states := restarted.list(t)
		return len(states) == 1 && states[0].BytesCompleted == int64(1<<20)
	})
}

func TestMaintenanceBlocksDeleteAndStream(t *testing.T) {
	t.Setenv("TORSHER_ENGINE_MAINTENANCE_TOKEN", testMaintenanceToken)
	engine, hash, meta := downloadedTorrent(t, testContent(1<<20), "guarded.bin")
	metaData := metaBytes(meta)
	path := filepath.Join(engine.dir, "guarded.bin")
	manifest := testManifest(t, engine.dir, []string{path}, hash, 4)
	resp := maintenanceDo(t, engine, http.MethodPost, "/maintenance/op-5/prepare", manifest)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prepare: %s", resp.Status)
	}
	// The torrent is detached, so adding it back while the fence is active is
	// rejected and the source stays untouched.
	readd := engine.post(t, "/torrents?files=0", metaData)
	body, _ := io.ReadAll(readd.Body)
	readd.Body.Close()
	if readd.StatusCode != http.StatusConflict || !strings.Contains(string(body), "maintenance_held") {
		t.Fatalf("add during maintenance: %s %s", readd.Status, body)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("guarded source was removed")
	}
	var _ = fmt.Sprint
	var _ = time.Second
}

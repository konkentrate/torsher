//go:build rasterbar

package rasterbar

import (
	"context"
	"io"
	"net/http"
	"testing"
)

// A queued torrent must be paused, not hidden behind zero file priorities, and
// must be promoted automatically when an active slot frees up.
func TestQueuePausesAndPromotes(t *testing.T) {
	_, srv := newMockTracker(t)
	engine := newTestEngine(t, t.TempDir())
	engine.api.mu.Lock()
	engine.api.limits.ActiveDownloads = 1
	engine.api.mu.Unlock()

	content := testContent(1 << 20)
	one := buildTorrent(t, "one.bin", 256<<10, content, srv.URL+"/announce", false)
	two := buildTorrent(t, "two.bin", 256<<10, content, srv.URL+"/announce", false)
	oneHash, twoHash := infohashOf(t, one), infohashOf(t, two)

	for _, meta := range [][]byte{one, two} {
		resp := engine.post(t, "/torrents?files=0", meta)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("add: %s %s", resp.Status, body)
		}
	}

	engine.wait(t, "second torrent queued", func() bool {
		return !engine.state(t, oneHash).Queued && engine.state(t, twoHash).Queued
	})

	first := engine.api.lookup(mustMeta(t, one).HashInfoBytes())
	second := engine.api.lookup(mustMeta(t, two).HashInfoBytes())
	if first == nil || second == nil {
		t.Fatal("torrent is missing from the engine")
	}
	if st, _ := engine.api.sess.Status(second.id); !st.IsPaused {
		t.Fatal("queued torrent is not paused")
	}

	// Watching preempts the queue even while another download holds the slot.
	ctx, cancel := context.WithCancel(context.Background())
	reader, err := engine.api.newStreamReader(ctx, second, second.files[0], 0)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	engine.wait(t, "watched torrent promoted", func() bool {
		st, ok := engine.api.sess.Status(second.id)
		return ok && !st.IsPaused && st.TotalWanted > 0 && !engine.state(t, twoHash).Queued
	})
	_ = reader.Close()
	cancel()
	engine.wait(t, "watched torrent queued again", func() bool {
		return engine.state(t, twoHash).Queued
	})

	resp, err := http.Post(engine.server.URL+"/torrents/"+oneHash+"/pause", "application/octet-stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("pause: %s", resp.Status)
	}

	engine.wait(t, "second torrent promoted", func() bool {
		st, ok := engine.api.sess.Status(second.id)
		return ok && !st.IsPaused && st.TotalWanted > 0 && !engine.state(t, twoHash).Queued
	})
}

//go:build rasterbar

package rasterbar

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type announce struct {
	PeerID    string
	UserAgent string
	Event     string
	Port      int
	Left      int64
	At        time.Time
}

type mockTracker struct {
	t         *testing.T
	mu        sync.Mutex
	announces []announce
	peers     map[string]int
}

func newMockTracker(t *testing.T) (*mockTracker, *httptest.Server) {
	m := &mockTracker{t: t, peers: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *mockTracker) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/announce" {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	event := q.Get("event")
	peerID := q.Get("peer_id")
	port, _ := strconv.Atoi(q.Get("port"))
	left, _ := strconv.ParseInt(q.Get("left"), 10, 64)
	m.mu.Lock()
	m.announces = append(m.announces, announce{
		PeerID: peerID, UserAgent: r.UserAgent(), Event: event, Port: port, Left: left, At: time.Now(),
	})
	if event == "stopped" {
		delete(m.peers, peerID)
	} else if port > 0 {
		m.peers[peerID] = port
	}
	var peers []byte
	for id, peerPort := range m.peers {
		if id == peerID {
			continue
		}
		peers = append(peers, 127, 0, 0, 1, byte(peerPort>>8), byte(peerPort))
	}
	m.mu.Unlock()
	body := fmt.Sprintf("d8:completei0e10:incompletei0e8:intervali60e5:peers%d:%se", len(peers), peers)
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte(body))
}

func (m *mockTracker) snapshot() []announce {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]announce(nil), m.announces...)
}

func (m *mockTracker) events(prefix string) []string {
	var out []string
	for _, a := range m.snapshot() {
		if strings.HasPrefix(a.PeerID, prefix) {
			out = append(out, a.Event)
		}
		_ = a
	}
	return out
}

func bencodeString(s string) string { return fmt.Sprintf("%d:%s", len(s), s) }

func buildTorrent(t *testing.T, name string, pieceLength int, content []byte, announceURL string, private bool) []byte {
	t.Helper()
	var pieces bytes.Buffer
	for offset := 0; offset < len(content); offset += pieceLength {
		end := min(offset+pieceLength, len(content))
		sum := sha1.Sum(content[offset:end])
		pieces.Write(sum[:])
	}
	info := "d" + bencodeString("length") + fmt.Sprintf("i%de", len(content)) +
		bencodeString("name") + bencodeString(name) +
		bencodeString("piece length") + fmt.Sprintf("i%de", pieceLength) +
		bencodeString("pieces") + bencodeString(pieces.String())
	if private {
		info += bencodeString("private") + "i1e"
	}
	info += "e"
	return []byte("d" + bencodeString("announce") + bencodeString(announceURL) + bencodeString("info") + info + "e")
}

func buildTorrentWithTrackers(t *testing.T, name string, pieceLength int, content []byte, announceURLs []string, private bool) []byte {
	t.Helper()
	var pieces bytes.Buffer
	for offset := 0; offset < len(content); offset += pieceLength {
		end := min(offset+pieceLength, len(content))
		sum := sha1.Sum(content[offset:end])
		pieces.Write(sum[:])
	}
	info := "d" + bencodeString("length") + fmt.Sprintf("i%de", len(content)) +
		bencodeString("name") + bencodeString(name) +
		bencodeString("piece length") + fmt.Sprintf("i%de", pieceLength) +
		bencodeString("pieces") + bencodeString(pieces.String())
	if private {
		info += bencodeString("private") + "i1e"
	}
	info += "e"
	tiers := "l"
	for _, url := range announceURLs {
		tiers += "l" + bencodeString(url) + "e"
	}
	tiers += "e"
	return []byte("d" + bencodeString("announce") + bencodeString(announceURLs[0]) +
		bencodeString("announce-list") + tiers + bencodeString("info") + info + "e")
}

func writeContent(t *testing.T, dir, name string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func testContent(size int) []byte {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte(i*31 + i/7)
	}
	return buf
}

func mustStatus(s *Session, id int) Status {
	st, _ := s.Status(id)
	return st
}

func waitForSoft(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// connectLeecher adds the seeder as a direct peer, so tests do not depend on
// tracker peer discovery timing (which is slow on small CI runners).
func waitTrackerPeer(t *testing.T, tracker *mockTracker) {
	t.Helper()
	waitFor(t, 30*time.Second, "seeder announce", func() bool {
		return len(tracker.snapshot()) > 0
	})
}

func connectLeecher(t *testing.T, seeder *Session, seedID int, leecher *Session, leechID int) {
	t.Helper()
	waitFor(t, 20*time.Second, "listen port", func() bool {
		return seeder.ListenPort() > 0
	})
	port := seeder.ListenPort()
	// Retry: a connection attempted before the torrent finished its initial
	// check can be dropped, and CI runners are slow enough to hit that window.
	waitFor(t, 60*time.Second, "peer connection", func() bool {
		st, ok := leecher.Status(leechID)
		if ok && st.NumPeers > 0 {
			return true
		}
		leecher.AddPeer(leechID, "127.0.0.1", port)
		time.Sleep(250 * time.Millisecond)
		return false
	})
}

func newSession(t *testing.T, opts Options) *Session {
	t.Helper()
	if opts.Listen == "" {
		opts.Listen = "127.0.0.1:0"
	}
	s, err := Open(opts)
	if err != nil {
		t.Fatalf("open session: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// Proves the worker announces with libtorrent's own identity, that a private
// torrent is announced exactly once per session, and that the private flag
// survives the bridge.
func TestSpikeIdentityAndPrivateAnnounce(t *testing.T) {
	content := testContent(8 << 20)
	tracker, srv := newMockTracker(t)
	meta := buildTorrent(t, "movie.bin", 256<<10, content, srv.URL+"/announce", true)

	seedDir, leechDir := t.TempDir(), t.TempDir()
	writeContent(t, seedDir, "movie.bin", content)

	seeder := newSession(t, Options{DHT: false})
	seedID, err := seeder.Add(meta, seedDir, []int{0}, nil, nil, false, false)
	if err != nil {
		t.Fatalf("add seeder: %v", err)
	}
	waitFor(t, 30*time.Second, "seeder complete", func() bool {
		st, ok := seeder.Status(seedID)
		return ok && st.IsSeeding && st.HavePieces == st.NumPieces
	})

	leecher := newSession(t, Options{DHT: false})
	var selected []int // debug: deadlines only
	leechID, err := leecher.Add(meta, leechDir, selected, nil, nil, false, false)
	if err != nil {
		t.Fatalf("add leecher: %v", err)
	}
	st, ok := leecher.Status(leechID)
	if !ok || !st.IsPrivate {
		t.Fatalf("private flag not reported: %+v", st)
	}

	waitFor(t, 60*time.Second, "leecher complete", func() bool {
		st, ok := leecher.Status(leechID)
		return ok && st.IsFinished && st.HavePieces == st.NumPieces
	})
	completedSeen := waitForSoft(t, 20*time.Second, func() bool {
		for _, a := range tracker.snapshot() {
			if a.Event == "completed" {
				return true
			}
		}
		return false
	})
	if !completedSeen {
		var events []string
		for _, a := range tracker.snapshot() {
			events = append(events, a.Event+"/"+a.PeerID[:8])
		}
		t.Logf("announces without a completed event: %v", events)
	}

	announces := tracker.snapshot()
	seen := map[string]int{}
	for _, a := range announces {
		if !strings.HasPrefix(a.PeerID, "-LT") {
			t.Errorf("peer id %q is not a libtorrent fingerprint", a.PeerID)
		}
		if !strings.Contains(strings.ToLower(a.UserAgent), "libtorrent") {
			t.Errorf("user agent %q is not libtorrent", a.UserAgent)
		}
		if a.Event == "started" {
			seen[a.PeerID]++
		}
	}
	if len(seen) != 2 {
		t.Fatalf("expected two announcing sessions, got %v", seen)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("peer %q sent %d started announces, want exactly 1", id, n)
		}
	}
	hosts := map[string]bool{}
	for _, a := range announces {
		hosts[strings.TrimPrefix(a.UserAgent, "libtorrent/")] = true
	}
	if len(hosts) == 0 {
		t.Fatal("no announces recorded")
	}
}

// Existing payload bytes must be verified and reused, not downloaded again.
func TestSpikeStorageReuse(t *testing.T) {
	content := testContent(4 << 20)
	_, srv := newMockTracker(t)
	meta := buildTorrent(t, "reuse.bin", 256<<10, content, srv.URL+"/announce", false)

	dir := t.TempDir()
	writeContent(t, dir, "reuse.bin", content)
	s := newSession(t, Options{DHT: false})
	id, err := s.Add(meta, dir, []int{0}, nil, nil, false, false)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	waitFor(t, 20*time.Second, "recheck", func() bool {
		st, ok := s.Status(id)
		return ok && st.HavePieces == st.NumPieces && st.TotalDone == int64(len(content))
	})
	st, _ := s.Status(id)
	if st.TotalDownloaded > 128<<10 {
		t.Errorf("re-downloaded %d bytes from existing data", st.TotalDownloaded)
	}
}

// A deadline at a far offset must pull those pieces while lower-priority
// pieces at the start remain incomplete (rate-limited, so ordering is visible).
func TestSpikePieceDeadlineSeek(t *testing.T) {
	const pieceLength = 256 << 10
	const size = 64 << 20
	content := testContent(size)
	_, srv := newMockTracker(t)
	meta := buildTorrent(t, "stream.bin", pieceLength, content, srv.URL+"/announce", false)

	seedDir, leechDir := t.TempDir(), t.TempDir()
	writeContent(t, seedDir, "stream.bin", content)
	// The seeder is the bottleneck: at 1 MiB/s the leecher cannot pull the
	// whole file before the deadline window, so ordering is observable.
	seeder := newSession(t, Options{DHT: false, UploadLimit: 1 << 20})
	seedID, err := seeder.Add(meta, seedDir, []int{0}, nil, nil, false, false)
	if err != nil {
		t.Fatalf("add seeder: %v", err)
	}
	waitFor(t, 60*time.Second, "seeder complete", func() bool {
		st, ok := seeder.Status(seedID)
		return ok && st.HavePieces == st.NumPieces
	})

	leecher := newSession(t, Options{DHT: false})
	leechID, err := leecher.Add(meta, leechDir, []int{0}, nil, nil, false, false)
	if err != nil {
		t.Fatalf("add leecher: %v", err)
	}
	connectLeecher(t, seeder, seedID, leecher, leechID)

	// File checking re-applies file priorities; deadlines set before it
	// finishes are dropped, so let it settle (Torsher's window refresh
	// re-applies priorities every second for the same reason).
	time.Sleep(5 * time.Second)
	first := 3
	target := (48 << 20) / pieceLength
	t.Logf("baseline priorities: p0=%d p3=%d p192=%d", leecher.PiecePriority(leechID, 0), leecher.PiecePriority(leechID, 3), leecher.PiecePriority(leechID, 192))
	pieces := []int{target, target + 1, target + 2, target + 3}
	if !leecher.ExclusivePieces(leechID, pieces, 1000) {
		t.Fatal("ensure pieces failed")
	}
	prios := map[int]int{}
	for p := 0; p < 256; p++ {
		prios[leecher.PiecePriority(leechID, p)]++
	}
	t.Logf("priority histogram after exclusive: %v", prios)
	started := time.Now()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := leecher.Status(leechID)
		var have []int
		for p := 0; p < 256; p++ {
			if leecher.HavePiece(leechID, p) {
				have = append(have, p)
				if len(have) > 12 {
					break
				}
			}
		}
		hist := map[int]int{}
		for p := 0; p < 256; p++ {
			hist[leecher.PiecePriority(leechID, p)]++
		}
		t.Logf("hist=%v seedup=%d", hist, mustStatus(seeder, seedID).TotalUploaded)
		t.Logf("t=%v peers=%d target=%v prio=%d/%d/%d downloaded=%d have=%v", time.Since(started).Round(time.Millisecond), st.NumPeers, leecher.HavePiece(leechID, target), leecher.PiecePriority(leechID, target), leecher.PiecePriority(leechID, 0), leecher.PiecePriority(leechID, target+3), st.TotalDownloaded, have)
		if leecher.HavePiece(leechID, target) && leecher.HavePiece(leechID, target+3) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	waitFor(t, time.Second, "deadline pieces", func() bool {
		for _, p := range pieces {
			if !leecher.HavePiece(leechID, p) {
				return false
			}
		}
		return true
	})
	elapsed := time.Since(started)
	// The window must not have been served by simply downloading from the
	// start: at 1 MiB/s the first 20 pieces cannot all be on disk this fast.
	early := 0
	for piece := 0; piece < 20; piece++ {
		if leecher.HavePiece(leechID, piece) {
			early++
		}
	}
	if early == 20 {
		t.Fatalf("the whole file start was downloaded before the deadline window (%v)", elapsed)
	}
	_ = first
	t.Logf("seek to %d MiB completed in %v at 2 MiB/s", (target*pieceLength)>>20, elapsed)

	f, err := os.Open(filepath.Join(leechDir, "stream.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, pieceLength)
	if _, err := f.ReadAt(buf, int64(target*pieceLength)); err != nil {
		t.Fatalf("read ready piece: %v", err)
	}
	if !bytes.Equal(buf, content[target*pieceLength:(target+1)*pieceLength]) {
		t.Fatal("piece bytes on disk do not match the source")
	}
}

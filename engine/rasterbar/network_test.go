package rasterbar

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNetworkEndpointWithoutBinding(t *testing.T) {
	handler := networkHandler("", guardResponse{Status: "unbound"})
	recorder := httptest.NewRecorder()
	handler(recorder, httptest.NewRequest(http.MethodGet, "/network", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("unexpected status %d: %s", recorder.Code, recorder.Body)
	}
	var reply networkBinding
	if err := json.Unmarshal(recorder.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.BindInterface != "" || reply.Status != "unbound" || reply.Recoverable {
		t.Fatalf("unexpected network response: %+v", reply)
	}
	if len(reply.Interfaces) == 0 {
		t.Fatal("expected the interface list")
	}
}

func TestOfflineResolveTimesOutWithoutNetwork(t *testing.T) {
	temp := t.TempDir()
	store, err := newSessionStore(temp)
	if err != nil {
		t.Fatal(err)
	}
	engine := newAPI(nil, store, temp, liveSettings{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	engine.networkOffline = true
	req := httptest.NewRequest(http.MethodPost, "/torrents/resolve?timeout_ms=10",
		strings.NewReader("magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"))
	recorder := httptest.NewRecorder()
	engine.routes().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusGatewayTimeout {
		t.Fatalf("unexpected offline resolve status %d: %s", recorder.Code, recorder.Body)
	}
	if !strings.Contains(recorder.Body.String(), `"kind":"timeout"`) {
		t.Fatalf("expected a timeout error, got: %s", recorder.Body)
	}
}

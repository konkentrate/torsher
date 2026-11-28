//go:build rasterbar

// Package rasterbar is a libtorrent-rasterbar worker behind Torsher's local
// engine HTTP API. It is built only with the rasterbar tag and CGO.
package rasterbar

/*
#cgo CXXFLAGS: -std=c++17 -O2
#cgo LDFLAGS: -L/usr/local/lib -Wl,-Bstatic -ltorrent-rasterbar -lboost_system -lssl -lcrypto -lz -Wl,-Bdynamic -ldl -lpthread -lm
#include <stdlib.h>
#include "ltbridge.h"
*/
import "C"

import (
	"errors"
	"runtime"
	"time"
	"unsafe"
)

type Options struct {
	Listen        string
	Outgoing      string
	DHT           bool
	PEX           bool
	LSD           bool
	UPnP          bool
	Encryption    string
	DownloadLimit int64
	UploadLimit   int64
	ConnsLimit    int
}

type Session struct {
	ptr *C.lt_session
}

type Status struct {
	State           int
	HasMetadata     bool
	IsPrivate       bool
	IsPaused        bool
	IsFinished      bool
	IsSeeding       bool
	NumPieces       int
	HavePieces      int
	NumPeers        int
	NumSeeds        int
	NumComplete     int
	NumIncomplete   int
	DownloadRate    int
	UploadRate      int
	ErrorCode       int
	TrackerError    int
	TotalDone       int64
	TotalWanted     int64
	TotalUploaded   int64
	TotalDownloaded int64
	TotalFailed     int64
}

func Open(opts Options) (*Session, error) {
	listen := C.CString(opts.Listen)
	defer C.free(unsafe.Pointer(listen))
	outgoing := C.CString(opts.Outgoing)
	defer C.free(unsafe.Pointer(outgoing))
	enc := C.int(C.LT_ENC_PREFER)
	if opts.Encryption == "require" {
		enc = C.LT_ENC_REQUIRE
	}
	var errbuf [512]C.char
	ptr := C.lt_session_new(listen, outgoing, boolInt(opts.DHT), boolInt(opts.PEX), boolInt(opts.LSD),
		boolInt(opts.UPnP), enc, C.longlong(opts.DownloadLimit), C.longlong(opts.UploadLimit),
		C.int(opts.ConnsLimit), &errbuf[0], C.int(len(errbuf)))
	if ptr == nil {
		return nil, errors.New(C.GoString(&errbuf[0]))
	}
	s := &Session{ptr: ptr}
	runtime.SetFinalizer(s, (*Session).Close)
	return s, nil
}

func (s *Session) Close() {
	if s.ptr != nil {
		C.lt_session_delete(s.ptr)
		s.ptr = nil
		runtime.SetFinalizer(s, nil)
	}
}

func (s *Session) Add(metainfo []byte, savePath string, selected, high, low []int, paused, private bool) (int, error) {
	if len(metainfo) == 0 {
		return 0, errors.New("empty metainfo")
	}
	meta := C.CBytes(metainfo)
	defer C.free(meta)
	dir := C.CString(savePath)
	defer C.free(unsafe.Pointer(dir))
	sel, freeSel := intArray(selected)
	defer freeSel()
	highPtr, freeHigh := intArray(high)
	defer freeHigh()
	lowPtr, freeLow := intArray(low)
	defer freeLow()
	var errbuf [1024]C.char
	id := C.lt_add_torrent(s.ptr, (*C.char)(meta), C.int(len(metainfo)), dir,
		sel, C.int(len(selected)), highPtr, C.int(len(high)), lowPtr, C.int(len(low)),
		boolInt(paused), boolInt(private), &errbuf[0], C.int(len(errbuf)))
	if id <= 0 {
		return 0, errors.New(C.GoString(&errbuf[0]))
	}
	return int(id), nil
}

func (s *Session) AddMagnet(magnet, savePath string, paused bool) (int, error) {
	magnetPtr := C.CString(magnet)
	defer C.free(unsafe.Pointer(magnetPtr))
	dir := C.CString(savePath)
	defer C.free(unsafe.Pointer(dir))
	var errbuf [1024]C.char
	id := C.lt_add_magnet(s.ptr, magnetPtr, dir, boolInt(paused), &errbuf[0], C.int(len(errbuf)))
	if id <= 0 {
		return 0, errors.New(C.GoString(&errbuf[0]))
	}
	return int(id), nil
}

func (s *Session) Metainfo(id int) []byte {
	buf := make([]byte, 16<<20)
	n := C.lt_torrent_metainfo(s.ptr, C.int(id), (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf)))
	if n <= 0 {
		return nil
	}
	return buf[:n]
}

func (s *Session) RemoveSync(id int, timeout time.Duration) bool {
	return C.lt_remove_torrent_sync(s.ptr, C.int(id), C.int(timeout.Milliseconds())) != 0
}

func (s *Session) Remove(id int) bool { return C.lt_remove_torrent(s.ptr, C.int(id)) != 0 }
func (s *Session) Pause(id int, p bool) bool {
	return C.lt_pause_torrent(s.ptr, C.int(id), boolInt(p)) != 0
}

func (s *Session) SetFilePriority(id, index, priority int) bool {
	return C.lt_set_file_priority(s.ptr, C.int(id), C.int(index), C.int(priority)) != 0
}

func (s *Session) SetFiles(id int, selected, high, low []int) bool {
	sel, freeSel := intArray(selected)
	defer freeSel()
	highPtr, freeHigh := intArray(high)
	defer freeHigh()
	lowPtr, freeLow := intArray(low)
	defer freeLow()
	return C.lt_set_files(s.ptr, C.int(id), sel, C.int(len(selected)), highPtr, C.int(len(high)), lowPtr, C.int(len(low))) != 0
}

func (s *Session) Status(id int) (Status, bool) {
	var out C.lt_status
	if C.lt_torrent_status(s.ptr, C.int(id), &out) == 0 {
		return Status{}, false
	}
	return Status{
		State: int(out.state), HasMetadata: out.has_metadata != 0, IsPrivate: out.is_private != 0,
		IsPaused: out.is_paused != 0, IsFinished: out.is_finished != 0, IsSeeding: out.is_seeding != 0,
		NumPieces: int(out.num_pieces), HavePieces: int(out.have_pieces), NumPeers: int(out.num_peers),
		NumSeeds: int(out.num_seeds), NumComplete: int(out.num_complete), NumIncomplete: int(out.num_incomplete),
		DownloadRate: int(out.download_rate), UploadRate: int(out.upload_rate), ErrorCode: int(out.error_code),
		TrackerError: int(out.tracker_error), TotalDone: int64(out.total_done), TotalWanted: int64(out.total_wanted),
		TotalUploaded: int64(out.total_uploaded), TotalDownloaded: int64(out.total_downloaded),
		TotalFailed: int64(out.total_failed),
	}, true
}

func (s *Session) HavePiece(id, piece int) bool {
	return C.lt_is_piece_complete(s.ptr, C.int(id), C.int(piece)) != 0
}

func (s *Session) PiecePriority(id, piece int) int {
	return int(C.lt_piece_priority(s.ptr, C.int(id), C.int(piece)))
}

func (s *Session) KeepPrimaryTracker(id int) bool {
	return C.lt_keep_primary_tracker(s.ptr, C.int(id)) != 0
}

func (s *Session) Pieces(id int) []byte {
	st, ok := s.Status(id)
	if !ok || st.NumPieces <= 0 {
		return nil
	}
	buf := make([]byte, st.NumPieces)
	n := C.lt_torrent_pieces(s.ptr, C.int(id), (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf)))
	if n <= 0 {
		return nil
	}
	size := int(n)
	if size > len(buf) {
		size = len(buf)
	}
	return buf[:size]
}

func (s *Session) Recheck(id int) bool { return C.lt_force_recheck(s.ptr, C.int(id)) != 0 }

func (s *Session) EnsurePieces(id int, pieces []int, deadlineMs int) bool {
	ptr, free := intArray(pieces)
	defer free()
	return C.lt_ensure_pieces(s.ptr, C.int(id), ptr, C.int(len(pieces)), C.int(deadlineMs)) != 0
}

func (s *Session) ExclusivePieces(id int, pieces []int, deadlineMs int) bool {
	ptr, free := intArray(pieces)
	defer free()
	return C.lt_exclusive_pieces(s.ptr, C.int(id), ptr, C.int(len(pieces)), C.int(deadlineMs)) != 0
}

func (s *Session) ListenPort() int {
	return int(C.lt_session_listen_port(s.ptr))
}

func (s *Session) AddPeer(id int, ip string, port int) bool {
	address := C.CString(ip)
	defer C.free(unsafe.Pointer(address))
	return C.lt_add_peer(s.ptr, C.int(id), address, C.int(port)) != 0
}

func (s *Session) ApplyLimits(download, upload int64, conns int) {
	C.lt_session_apply_limits(s.ptr, C.longlong(download), C.longlong(upload), C.int(conns))
}

func (s *Session) ClearDeadlines(id int) bool { return C.lt_clear_deadlines(s.ptr, C.int(id)) != 0 }

func (s *Session) Alerts() string {
	buf := make([]byte, 1<<16)
	n := C.lt_drain_alerts(s.ptr, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf)))
	if n <= 0 {
		return "[]"
	}
	return string(buf[:n])
}

func boolInt(v bool) C.int {
	if v {
		return 1
	}
	return 0
}

func intArray(values []int) (*C.int, func()) {
	if len(values) == 0 {
		return nil, func() {}
	}
	converted := C.malloc(C.size_t(len(values)) * C.size_t(unsafe.Sizeof(C.int(0))))
	n := (*[1 << 20]C.int)(converted)[:len(values):len(values)]
	for i, v := range values {
		n[i] = C.int(v)
	}
	return (*C.int)(converted), func() { C.free(converted) }
}

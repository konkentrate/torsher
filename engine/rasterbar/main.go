package rasterbar

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// bindListenAddress returns libtorrent's listen_interfaces string for the
// bound interface: one concrete address per family, with the peer port.
func bindListenAddress(device guardedInterface, port int) string {
	listen := make([]string, 0, 2)
	if device.IPv4.IsValid() {
		listen = append(listen, fmt.Sprintf("%s:%d", device.IPv4.String(), port))
	}
	if device.IPv6.IsValid() {
		listen = append(listen, fmt.Sprintf("[%s]:%d", device.IPv6.String(), port))
	}
	return strings.Join(listen, ",")
}

func bindOutgoingAddresses(device guardedInterface) string {
	outgoing := make([]string, 0, 2)
	if device.IPv4.IsValid() {
		outgoing = append(outgoing, device.IPv4.String())
	}
	if device.IPv6.IsValid() {
		outgoing = append(outgoing, device.IPv6.String())
	}
	return strings.Join(outgoing, ",")
}

type options struct {
	peerPort      int
	seed          bool
	upnp          bool
	dht           bool
	pex           bool
	encryption    string
	bindInterface string
	live          liveSettings
}

// Main runs the libtorrent-rasterbar engine behind Torsher's loopback HTTP API.
func Main() {
	opts := options{seed: true, dht: true, pex: true, encryption: "prefer", live: liveSettings{ConnsPerTorrent: 50}}

	listen := flag.String("listen", "127.0.0.1:0", "HTTP API address (loopback only)")
	downloads := flag.String("downloads", "downloads", "default torrent files directory")
	dataDir := flag.String("data", "engine-data", "engine state directory")
	flag.IntVar(&opts.peerPort, "peer-port", 0, "incoming peer port (0 — any free port)")
	flag.BoolVar(&opts.seed, "seed", opts.seed, "seed downloaded data")
	flag.BoolVar(&opts.upnp, "upnp", false, "forward the peer port with UPnP")
	noDHT := flag.Bool("no-dht", false, "disable DHT")
	noPEX := flag.Bool("no-pex", false, "disable PEX")
	flag.StringVar(&opts.encryption, "encryption", opts.encryption, "connection encryption: prefer or require")
	flag.Int64Var(&opts.live.DownloadLimit, "download-limit", 0, "download limit, bytes/s (0 — unlimited)")
	flag.Int64Var(&opts.live.UploadLimit, "upload-limit", 0, "upload limit, bytes/s (0 — unlimited)")
	flag.IntVar(&opts.live.ConnsPerTorrent, "conns-per-torrent", opts.live.ConnsPerTorrent, "peer connections per torrent")
	flag.IntVar(&opts.live.ConnsTotal, "conns-total", 0, "total peer connections (0 — unlimited)")
	flag.IntVar(&opts.live.ActiveDownloads, "active-downloads", 0, "torrents downloading at once (0 — no queue)")
	flag.StringVar(&opts.bindInterface, "bind-interface", "", "network interface for torrent traffic")
	guard := flag.Bool("network-guard", false, "install interface binding rules on request")
	guardUID := flag.Uint("guard-uid", 1000, "UID of the engine process allowed to use the network helper")
	flag.Parse()

	opts.dht = !*noDHT
	opts.pex = !*noPEX

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if *guard {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if uint64(*guardUID) > uint64(^uint32(0)) {
			logger.Error("invalid network helper UID")
			os.Exit(2)
		}
		if err := serveNetworkGuard(ctx, guardSocketPath(), uint32(*guardUID)); err != nil {
			logger.Error("network helper stopped", "err", err)
			os.Exit(1)
		}
		return
	}

	if err := opts.validate(); err != nil {
		logger.Error("invalid options", "err", err)
		os.Exit(2)
	}

	if err := run(*listen, *downloads, *dataDir, opts, logger); err != nil {
		if errors.Is(err, errNetworkChanged) {
			os.Exit(12)
		}
		logger.Error("engine stopped", "err", err)
		os.Exit(1)
	}
}

func (o options) validate() error {
	if o.encryption != "prefer" && o.encryption != "require" {
		return fmt.Errorf("unknown encryption %q", o.encryption)
	}
	return o.live.validate()
}

func run(listen, downloads, dataDir string, opts options, logger *slog.Logger) error {
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		logger.Error("downloads directory", "err", err)
		return err
	}
	store, err := newSessionStore(filepath.Join(dataDir, "torrents"))
	if err != nil {
		logger.Error("engine state", "err", err)
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	state := guardResponse{Status: "unbound"}
	offline := false
	if opts.bindInterface != "" {
		state = authorizeBinding(ctx, opts.bindInterface)
		if state.Status != "bound" {
			offline = true
		}
	}

	// Both families: an IPv4-only listen socket cannot route IPv6 tracker and
	// peer endpoints, which makes libtorrent skip those announces entirely.
	listenAddr := fmt.Sprintf("0.0.0.0:%d,[::]:%d", opts.peerPort, opts.peerPort)
	outgoing := ""
	if opts.bindInterface != "" {
		if state.Status == "bound" {
			listenAddr = bindListenAddress(state.Device, opts.peerPort)
			outgoing = bindOutgoingAddresses(state.Device)
		} else {
			listenAddr = "127.0.0.1:0"
		}
	}

	sessionOptions := Options{
		Listen: listenAddr, Outgoing: outgoing,
		DHT: opts.dht && !offline, PEX: opts.pex && !offline, LSD: false,
		UPnP: opts.upnp && !offline, Encryption: opts.encryption,
		DownloadLimit: opts.live.DownloadLimit, UploadLimit: opts.live.UploadLimit,
		ConnsLimit: opts.live.ConnsTotal,
	}
	sess, err := Open(sessionOptions)
	if err != nil && !offline && opts.bindInterface != "" {
		// Binding could not be opened: stay offline until the helper and
		// interface are available and the supervisor restarts the engine.
		offline = true
		state.Status = bindFailureStatus(err)
		sessionOptions.Listen = "127.0.0.1:0"
		sessionOptions.Outgoing = ""
		sessionOptions.DHT = false
		sessionOptions.PEX = false
		sessionOptions.UPnP = false
		sess, err = Open(sessionOptions)
	}
	if err != nil {
		logger.Error("start libtorrent", "err", err)
		return err
	}
	defer sess.Close()

	engine := newAPI(sess, store, downloads, opts.live, logger)
	engine.network = networkHandler(opts.bindInterface, state)
	engine.networkOffline = offline
	engine.restore()
	engine.start(ctx, 5*time.Second)

	dhtEnabled := opts.dht && !offline
	upnpEnabled := opts.upnp && !offline
	peerPort := sess.ListenPort()
	logger.Info("engine network configured", "event", "engine.network", "peerPort", peerPort,
		"dht", dhtEnabled, "pex", opts.pex && !offline, "upnp", upnpEnabled,
		"encryption", opts.encryption, "connsPerTorrent", opts.live.ConnsPerTorrent,
		"connsTotal", opts.live.ConnsTotal)

	var changed atomic.Bool
	if opts.bindInterface != "" && !offline {
		go func() {
			ticker := time.NewTicker(networkPollInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					device, status := interfaceForBinding(opts.bindInterface)
					if status != "bound" || device != state.Device {
						changed.Store(true)
						stop()
						return
					}
				}
			}
		}()
	}

	server := &http.Server{
		Addr:              listen,
		Handler:           engine.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		logger.Error("listen", "err", err)
		return err
	}
	logger.Info("libtorrent-rasterbar engine listening", "addr", ln.Addr().String())
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("engine stopped", "err", err)
		return err
	}
	if ctx.Err() != nil {
		<-shutdownDone
	}
	if changed.Load() {
		return errNetworkChanged
	}
	return nil
}

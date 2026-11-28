//go:build rasterbar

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
	"syscall"
	"time"
)

// interfaceAddresses returns the unicast addresses of a network interface;
// libtorrent needs concrete addresses, not an interface name.
func interfaceAddresses(name string) ([]string, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, err
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, err
	}
	var v4, v6 []string
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err != nil || ip.IsLinkLocalUnicast() {
			continue
		}
		if ip.To4() != nil {
			v4 = append(v4, ip.String())
		} else {
			v6 = append(v6, ip.String())
		}
	}
	if len(v4)+len(v6) == 0 {
		return nil, errors.New("interface has no usable addresses")
	}
	return append(v4, v6...), nil
}

func bindListenAddress(addresses []string, port int) string {
	listen := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if strings.Contains(address, ":") {
			listen = append(listen, fmt.Sprintf("[%s]:%d", address, port))
		} else {
			listen = append(listen, fmt.Sprintf("%s:%d", address, port))
		}
	}
	return strings.Join(listen, ",")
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

// Main runs the libtorrent-rasterbar engine behind the same loopback HTTP API
// as the built-in anacrolix engine.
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
	// Accepted for CLI compatibility with the built-in engine; the network
	// guard helper is not started by this binary.
	_ = flag.Bool("network-guard", false, "unused")
	_ = flag.Uint("guard-uid", 1000, "unused")
	flag.Parse()

	opts.dht = !*noDHT
	opts.pex = !*noPEX

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if err := os.MkdirAll(*downloads, 0o755); err != nil {
		logger.Error("downloads directory", "err", err)
		os.Exit(1)
	}
	store, err := newSessionStore(filepath.Join(*dataDir, "torrents"))
	if err != nil {
		logger.Error("engine state", "err", err)
		os.Exit(1)
	}
	// Both families: an IPv4-only listen socket cannot route IPv6 tracker and
	// peer endpoints, which makes libtorrent skip those announces entirely.
	listenAddr := fmt.Sprintf("0.0.0.0:%d,[::]:%d", opts.peerPort, opts.peerPort)
	outgoing := ""
	if opts.bindInterface != "" {
		addresses, err := interfaceAddresses(opts.bindInterface)
		if err != nil {
			logger.Error("bind interface", "interface", opts.bindInterface, "err", err)
			os.Exit(1)
		}
		listenAddr = bindListenAddress(addresses, opts.peerPort)
		outgoing = strings.Join(addresses, ",")
	}
	sess, err := Open(Options{
		Listen: listenAddr, Outgoing: outgoing, DHT: opts.dht, PEX: opts.pex, LSD: false, UPnP: opts.upnp,
		Encryption: opts.encryption, DownloadLimit: opts.live.DownloadLimit,
		UploadLimit: opts.live.UploadLimit, ConnsLimit: opts.live.ConnsTotal,
	})
	if err != nil {
		logger.Error("start libtorrent", "err", err)
		os.Exit(1)
	}
	defer sess.Close()

	engine := newAPI(sess, store, *downloads, opts.live, logger)
	engine.restore()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	engine.start(ctx, 5*time.Second)

	server := &http.Server{
		Addr:              *listen,
		Handler:           engine.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		logger.Error("listen", "err", err)
		os.Exit(1)
	}
	logger.Info("libtorrent-rasterbar engine listening", "addr", ln.Addr().String())
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("engine stopped", "err", err)
		os.Exit(1)
	}
}

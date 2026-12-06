// spotify-gateway relays authenticated Spotify TCP traffic; no OAuth or audio state.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"github.com/FreeYaS/goy-spotify-plugin/internal/tunnel"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:19180", "private HTTP listener behind TLS Nginx")
	keys := flag.String("keys", "/etc/goy-spotify-gateway/clients.json", "private file with SHA-256 device token fingerprints")
	flag.Parse()
	b, err := os.ReadFile(*keys)
	if err != nil {
		log.Fatal("cannot read device keys")
	}
	var config struct {
		Keys []string `json:"keys"`
	}
	if json.Unmarshal(b, &config) != nil || len(config.Keys) == 0 {
		log.Fatal("no device keys configured")
	}
	for _, key := range config.Keys {
		if _, err := hex.DecodeString(key); len(key) != 64 || err != nil {
			log.Fatal("invalid device key fingerprint")
		}
	}
	gateway := &tunnel.Server{Keys: config.Keys}
	defer gateway.Close()
	server := &http.Server{Addr: *listen, Handler: gateway, ReadHeaderTimeout: 8 * time.Second, MaxHeaderBytes: 8 << 10}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { <-ctx.Done(); gateway.Close(); server.Close() }()
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal("gateway listener failed")
	}
}

package tunnel

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestDestinationAndRebindingProtection(t *testing.T) {
	for _, target := range []string{"api.spotify.com:443", "ap-gew4.spotify.com:443", "audio-cf.spotifycdn.com:443", "audio-ak-spotify-com.akamaized.net:443"} {
		if _, err := Target(target); err != nil {
			t.Fatal(target, err)
		}
	}
	for _, target := range []string{"evilspotify.com:443", "api.spotify.com.evil.example:443", "127.0.0.1:443", "api.spotify.com:80", "api.spotify.com:4070", "localhost:443", "api.spotify.com@127.0.0.1:443", "metadata.google.internal:443", "user@api.spotify.com:443"} {
		if _, err := Target(target); err == nil {
			t.Fatal("allowed", target)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "100.64.1.1", "169.254.169.254", "240.0.0.1", "::1", "fc00::1", "::ffff:192.168.1.1", "2001:db8::1"} {
		if PublicIP(netip.MustParseAddr(ip)) {
			t.Fatal("private or reserved IP accepted", ip)
		}
	}
	if !PublicIP(netip.MustParseAddr("35.186.224.24")) {
		t.Fatal("public Spotify address rejected")
	}
}
func testGateway(t *testing.T) (Client, *Server) {
	t.Helper()
	key := strings.Repeat("device-", 8)
	gateway := &Server{Keys: []string{KeyHash(key)}, Dial: func(ctx context.Context, address string) (net.Conn, error) {
		if address != "api.spotify.com:443" {
			t.Errorf("unexpected destination %s", address)
		}
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			buf := make([]byte, 1024)
			for {
				n, err := b.Read(buf)
				if n > 0 {
					if _, e := b.Write(buf[:n]); e != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
		return a, nil
	}}
	server := httptest.NewTLSServer(gateway)
	t.Cleanup(func() { gateway.Close(); server.Close() })
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return Client{Endpoint: server.URL + "/goy/tunnel", Key: key, TLS: &tls.Config{RootCAs: roots}}, gateway
}
func TestAuthenticatedTLSUpgradeCarriesBytes(t *testing.T) {
	client, _ := testGateway(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := client.DialContext(ctx, "tcp", "api.spotify.com:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	if _, err = conn.Write([]byte("opaque-Spotify-protocol")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len("opaque-Spotify-protocol"))
	if _, err = io.ReadFull(conn, b); err != nil || string(b) != "opaque-Spotify-protocol" {
		t.Fatal(string(b), err)
	}
}
func TestNoUnauthenticatedOrUnrestrictedProxy(t *testing.T) {
	client, gateway := testGateway(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client.Key = strings.Repeat("wrong", 8)
	if _, err := client.DialContext(ctx, "tcp", "api.spotify.com:443"); err == nil {
		t.Fatal("bad device credential accepted")
	}
	for _, test := range []struct {
		path, auth, target string
		want               int
	}{{"/goy/tunnel", "", "api.spotify.com:443", 401}, {"/goy/tunnel", "Bearer " + strings.Repeat("device-", 8), "example.com:443", 403}, {"/goy/tunnel?target=secret", "Bearer " + strings.Repeat("device-", 8), "api.spotify.com:443", 404}} {
		r := httptest.NewRequest("GET", test.path, nil)
		r.Header.Set("Authorization", test.auth)
		r.Header.Set("X-Spotify-Target", test.target)
		r.Header.Set("Upgrade", Protocol)
		r.Header.Set("Connection", "upgrade")
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if w.Code != test.want {
			t.Fatal(w.Code, test.want)
		}
	}
}
func TestLocalCONNECTAndShutdown(t *testing.T) {
	client, gateway := testGateway(t)
	proxy, err := StartLocal(client)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(proxy.URL(), "http://"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	io.WriteString(conn, "CONNECT api.spotify.com:443 HTTP/1.1\r\nHost: api.spotify.com:443\r\n\r\n")
	reader := bufio.NewReader(conn)
	request, _ := http.NewRequest("CONNECT", "http://api.spotify.com:443", nil)
	res, err := http.ReadResponse(reader, request)
	if err != nil || res.StatusCode != 200 {
		t.Fatal(res, err)
	}
	io.WriteString(conn, "one")
	b := make([]byte, 3)
	if _, err = io.ReadFull(reader, b); err != nil || string(b) != "one" {
		t.Fatal(string(b), err)
	}
	gateway.Close()
	if _, err = reader.ReadByte(); err == nil {
		t.Fatal("shutdown left stream open")
	}
}
func TestConnectionLimitsAccountForPendingDials(t *testing.T) {
	s := &Server{PerKey: 2, Total: 3}
	if !s.reserve("a") || !s.reserve("a") || s.reserve("a") || !s.reserve("b") || s.reserve("c") {
		t.Fatal("connection caps ignored")
	}
	s.release("a")
	if !s.reserve("c") {
		t.Fatal("slot not released")
	}
}

func TestLegacyAPUsesExistingSecurePortOnly(t *testing.T) {
	if LocalTarget("ap-gew1.spotify.com:4070") != "ap-gew1.spotify.com:443" {
		t.Fatal("legacy AP not mapped")
	}
	for _, v := range []string{"api.spotify.com:80", "example.com:4070", "127.0.0.1:4070", "ap-gew1.spotify.com:22"} {
		if LocalTarget(v) != v {
			t.Fatal("unrelated destination rewritten", v)
		}
	}
}

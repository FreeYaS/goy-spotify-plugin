// Package tunnel carries only Spotify TCP traffic through an authenticated
// HTTPS gateway. Spotify TLS remains end to end; the gateway holds no accounts.
package tunnel

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const Protocol = "goy-spotify-v1"

//go:embed callback.html
var callbackHTML string

func Target(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if err != nil || port != "443" || len(host) > 253 || net.ParseIP(host) != nil {
		return "", errors.New("only Spotify DNS names on port 443 are supported")
	}
	for _, c := range host {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return "", errors.New("invalid Spotify host")
		}
	}
	allowed := host == "audio-ak-spotify-com.akamaized.net"
	for _, domain := range []string{"spotify.com", "scdn.co", "spotifycdn.com", "spotifycdn.net"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			allowed = true
		}
	}
	if !allowed {
		return "", errors.New("destination is not a Spotify service")
	}
	return net.JoinHostPort(host, "443"), nil
}

var denied = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("224.0.0.0/3"), netip.MustParsePrefix("2001:db8::/32"),
}

func PublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, p := range denied {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}
func PublicDial(ctx context.Context, address string) (net.Conn, error) {
	address, err := Target(address)
	if err != nil {
		return nil, err
	}
	host, port, _ := net.SplitHostPort(address)
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, errors.New("Spotify DNS unavailable")
	}
	var d net.Dialer
	for _, ip := range ips {
		if !PublicIP(ip) {
			continue
		}
		// Dial the checked literal IP, preventing a second DNS lookup/rebinding.
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.New("Spotify connection unavailable")
}
func KeyHash(key string) string { h := sha256.Sum256([]byte(key)); return hex.EncodeToString(h[:]) }

type Server struct {
	// Keys are SHA-256 fingerprints of independent device tokens, not raw keys.
	Keys          []string
	Dial          func(context.Context, string) (net.Conn, error)
	PerKey, Total int
	mu            sync.Mutex
	activeTotal   int
	active        map[string]int
	conns         map[net.Conn]struct{}
	closed        bool
}

func (s *Server) reserve(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	per, total := s.PerKey, s.Total
	if per <= 0 {
		per = 16
	}
	if total <= 0 {
		total = 128
	}
	if s.closed || s.active[key] >= per || s.activeTotal >= total {
		return false
	}
	if s.active == nil {
		s.active = map[string]int{}
	}
	s.active[key]++
	s.activeTotal++
	return true
}
func (s *Server) release(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active[key]--
	s.activeTotal--
}
func (s *Server) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.conns == nil {
		s.conns = map[net.Conn]struct{}{}
	}
	s.conns[conn] = struct{}{}
	return true
}
func (s *Server) untrack(conn net.Conn) { s.mu.Lock(); defer s.mu.Unlock(); delete(s.conns, conn) }
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for conn := range s.conns {
		_ = conn.Close()
	}
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/goy/callback" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		io.WriteString(w, callbackHTML)
		return
	}
	if r.URL.Path == "/healthz" && r.Method == "GET" {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok","protocol":"goy-spotify-v1"}`)
		return
	}
	if r.URL.Path != "/goy/tunnel" || r.Method != "GET" || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if len(raw) < 32 || len(raw) > 256 {
		http.Error(w, "unauthorized", 401)
		return
	}
	hash := KeyHash(raw)
	valid := 0
	for _, key := range s.Keys {
		valid |= subtle.ConstantTimeCompare([]byte(hash), []byte(key))
	}
	if valid != 1 {
		http.Error(w, "unauthorized", 401)
		return
	}
	target, err := Target(r.Header.Get("X-Spotify-Target"))
	if err != nil {
		http.Error(w, "destination forbidden", 403)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), Protocol) || !strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		http.Error(w, "upgrade required", 426)
		return
	}
	if !s.reserve(hash) {
		http.Error(w, "connection limit", 429)
		return
	}
	defer s.release(hash)
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	dial := s.Dial
	if dial == nil {
		dial = PublicDial
	}
	upstream, err := dial(ctx, target)
	cancel()
	if err != nil {
		http.Error(w, "Spotify unavailable", 502)
		return
	}
	defer upstream.Close()
	if !s.track(upstream) {
		http.Error(w, "gateway stopping", 503)
		return
	}
	defer s.untrack(upstream)
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "upgrade unavailable", 500)
		return
	}
	client, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	if !s.track(client) {
		return
	}
	defer s.untrack(client)
	if _, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + Protocol + "\r\nCache-Control: no-store\r\n\r\n"); err != nil {
		return
	}
	if rw.Flush() != nil {
		return
	}
	_ = client.SetDeadline(time.Time{})
	pipe(client, rw.Reader, upstream)
}

// Close both ends on EOF/shutdown; buffers stay bounded independently of track size.
func pipe(client net.Conn, reader io.Reader, upstream net.Conn) {
	done := make(chan struct{}, 1)
	go func() {
		_, _ = io.CopyBuffer(upstream, reader, make([]byte, 32<<10))
		_ = upstream.Close()
		_ = client.Close()
		done <- struct{}{}
	}()
	_, _ = io.CopyBuffer(client, upstream, make([]byte, 32<<10))
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

type Client struct {
	Endpoint, Key string
	TLS           *tls.Config
}

func (c Client) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	target, err := Target(address)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/goy/tunnel" || len(c.Key) < 32 || strings.ContainsAny(c.Key, "\r\n") {
		return nil, errors.New("invalid Spotify gateway configuration")
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname()}
	if c.TLS != nil {
		config = c.TLS.Clone()
		config.ServerName = u.Hostname()
	}
	dialer := tls.Dialer{Config: config}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, errors.New("Spotify gateway TLS connection failed")
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	if deadline, exists := ctx.Deadline(); exists {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	req, err := http.NewRequest("GET", u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("X-Spotify-Target", target)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", Protocol)
	if err = req.Write(conn); err != nil {
		return nil, errors.New("Spotify gateway request failed")
	}
	reader := bufio.NewReader(conn)
	res, err := http.ReadResponse(reader, req)
	if err != nil {
		return nil, errors.New("Spotify gateway did not answer")
	}
	if res.StatusCode != 101 {
		res.Body.Close()
		return nil, fmt.Errorf("Spotify gateway rejected connection (%d)", res.StatusCode)
	}
	if !strings.EqualFold(res.Header.Get("Upgrade"), Protocol) {
		return nil, errors.New("Spotify gateway protocol mismatch")
	}
	_ = conn.SetDeadline(time.Time{})
	ok = true
	return &bufferedConn{Conn: conn, reader: reader}, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

// LocalProxy adapts librespot's ordinary HTTP CONNECT to our HTTPS gateway.
// It listens only on loopback and performs no local Spotify DNS lookups.
type LocalProxy struct {
	// Observe reports validated transport targets/status without account data.
	observe  func(string, error)
	listener net.Listener
	server   *http.Server
	client   Client
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	closed   bool
}

func StartLocal(client Client, observers ...func(string, error)) (*LocalProxy, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &LocalProxy{listener: listener, client: client, conns: map[net.Conn]struct{}{}}
	if len(observers) > 0 {
		p.observe = observers[0]
	}
	p.server = &http.Server{Handler: p, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 8 << 10}
	go p.server.Serve(listener)
	return p, nil
}
func (p *LocalProxy) URL() string { return "http://" + p.listener.Addr().String() }
func (p *LocalProxy) Close() {
	p.server.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for conn := range p.conns {
		conn.Close()
	}
}
func (p *LocalProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "CONNECT" {
		http.Error(w, "CONNECT required", 405)
		return
	}
	target := LocalTarget(r.Host)
	if _, err := Target(target); err != nil {
		http.Error(w, "destination forbidden", 403)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	upstream, err := p.client.DialContext(ctx, "tcp", target)
	cancel()
	if p.observe != nil {
		p.observe(r.Host, err)
	}
	if err != nil {
		http.Error(w, "Spotify proxy unavailable", 502)
		return
	}
	defer upstream.Close()
	client, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.conns[client] = struct{}{}
	p.conns[upstream] = struct{}{}
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.conns, client); delete(p.conns, upstream); p.mu.Unlock() }()
	rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
	if rw.Flush() != nil {
		return
	}
	_ = client.SetDeadline(time.Time{})
	pipe(client, rw.Reader, upstream)
}

// Spotify AP speaks the same binary protocol on 443. Preserve the gateway's
// port-443 policy when a native client first requests the legacy AP ports.
func LocalTarget(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err == nil && (port == "4070" || port == "80") && strings.HasPrefix(host, "ap-") && strings.HasSuffix(host, ".spotify.com") {
		return net.JoinHostPort(host, "443")
	}
	return address
}

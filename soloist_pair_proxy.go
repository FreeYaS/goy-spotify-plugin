package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Stable loopback endpoint for a temporary lab discovery bridge. Ordinary LANs
// discover Soloist itself. It never forwards to arbitrary user-supplied URLs.
func (a *app) startSoloistPairProxy(r *soloistReceiver) {
	ln, err := net.Listen("tcp4", "127.0.0.1:"+pairingPort)
	if err != nil {
		return
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	server := &http.Server{ReadHeaderTimeout: 3 * time.Second, MaxHeaderBytes: 8 << 10}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "POST" {
			r.pairPosts.Add(1)
		} else {
			r.pairGets.Add(1)
		}
		if req.Method != "GET" && req.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		a.mu.Lock()
		if a.soloist != r {
			a.mu.Unlock()
			http.Error(w, "closed", 503)
			return
		}
		_, _, err := a.soloistInfo(req.Context())
		target := r.infoURL
		open := a.pairingActive()
		a.mu.Unlock()
		if err != nil {
			http.Error(w, "starting", 503)
			return
		}
		if req.Method == "POST" && !open {
			http.Error(w, "pairing closed", 403)
			return
		}
		u, _ := url.Parse(target)
		u.RawQuery = req.URL.RawQuery
		if req.Method == "GET" && req.URL.Query().Get("action") != "getInfo" {
			http.Error(w, "action not allowed", 400)
			return
		}
		body := http.MaxBytesReader(w, req.Body, 64<<10)
		defer body.Close()
		data, e := io.ReadAll(body)
		if e != nil {
			http.Error(w, "body too large", 413)
			return
		}
		upstream, e := http.NewRequestWithContext(req.Context(), req.Method, u.String(), strings.NewReader(string(data)))
		if e != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		upstream.Header.Set("Content-Type", req.Header.Get("Content-Type"))
		res, e := client.Do(upstream)
		if e != nil {
			http.Error(w, "starting", 503)
			return
		}
		defer res.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		responseBody, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if req.Method == "POST" {
			r.pairStatus.Store(int64(res.StatusCode))
			var v struct {
				Status int `json:"status"`
			}
			if json.Unmarshal(responseBody, &v) == nil {
				r.pairCode.Store(int64(v.Status))
			}
		}
		w.WriteHeader(res.StatusCode)
		w.Write(responseBody)
		a.signal()
	})
	r.pairServer = server
	go server.Serve(ln)
	go func() { <-r.ctx.Done(); server.Close(); client.CloseIdleConnections() }()
}

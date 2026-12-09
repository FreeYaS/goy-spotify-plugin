package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

type discardCloser struct{ io.Writer }

func (discardCloser) Close() error { return nil }
func TestCredentialRejectionStopsReconnectLoop(t *testing.T) {
	a := testApp(t)
	diagnostic := &receiverDiagnostic{}
	diagnostic.Write([]byte("Login request was denied: INVALID_"))
	diagnostic.Write([]byte("CREDENTIALS private-account-data"))
	done := make(chan struct{})
	close(done)
	a.receiver = &receiver{cmd: &exec.Cmd{}, stream: discardCloser{io.Discard}, done: done, diagnostic: diagnostic}
	for i := 0; i < 2; i++ {
		err := a.ensureReceiver(context.Background())
		if err == nil || err.Error() != receiverAuthRejected {
			t.Fatal("credential denial retried or leaked provider log", err)
		}
	}
	if a.receiver != nil || !a.apiRetryAt.IsZero() {
		t.Fatal("receiver denial changed API throttle")
	}
}

func TestReceiverPCMThroughSDKAndCleanup(t *testing.T) {
	a := testApp(t)
	testPlaybackBinding(t, a, "test-user")
	// A deterministic decoder substitute verifies transport/lifecycle, not Spotify audio.
	// librespot's --autoplay is a value option, not a flag. Model that CLI
	// contract so a missing value cannot silently pass this lifecycle test.
	script := `#!/usr/bin/env python3
import os,sys,json
args=sys.argv[1:]
assert args[args.index('--autoplay')+1]=='on'
assert 'LIBRESPOT_ACCESS_TOKEN' not in os.environ
os.write(1,bytes([1,0,2,0]))
for line in sys.stdin:
 request=json.loads(line)
 with open(os.path.join(os.path.dirname(__file__),'commands.test'),'a') as f:f.write(request['action']+'\n')
 with open(os.path.join(os.path.dirname(__file__),'requests.test'),'a') as f:f.write(json.dumps(request)+'\n')
 sys.stderr.write('GOY_CONTROL:'+json.dumps({'id':request['id'],'ok':True})+'\n');sys.stderr.flush()
`

	if err := os.WriteFile(filepath.Join(a.p.Dir, "librespot"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "goy-sp-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "m.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	pcm := make(chan []byte, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		reader := bufio.NewReader(conn)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		var header struct {
			Player         string
			Rate, Channels int
		}
		if json.Unmarshal([]byte(line), &header) != nil || header.Player != "spotify" || header.Rate != 44100 || header.Channels != 2 {
			return
		}
		io.WriteString(conn, "ok\n")
		b := make([]byte, 4)
		if _, err = io.ReadFull(reader, b); err == nil {
			pcm <- b
		}
		_, _ = io.Copy(io.Discard, reader)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	coreSide, pluginSide := net.Pipe()
	defer coreSide.Close()
	defer pluginSide.Close()
	registered := false
	core := goyplugin.NewConn(coreSide, coreSide, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		var in struct {
			Point string `json:"point"`
		}
		_ = json.Unmarshal(raw, &in)
		if method != "point.call" {
			t.Errorf("unexpected SDK method %s", method)
			return nil, nil
		}
		switch in.Point {
		case "media.update":
			registered = true
			return struct{}{}, nil
		case "media.status":
			if !registered {
				t.Error("stream opened before player registration")
			}
			return map[string]string{"stream": socket}, nil
		}
		t.Errorf("unexpected point %s", in.Point)
		return nil, nil
	})
	go core.Run(ctx)
	go a.p.Serve(ctx, pluginSide, pluginSide)
	if err = core.Call(ctx, "initialize", goyplugin.InitParams{ID: "spotify", Dir: a.p.Dir, DataDir: a.p.DataDir}, nil); err != nil {
		t.Fatal(err)
	}
	if err = a.ensureReceiver(ctx); err != nil {
		t.Fatal(err)
	}
	defer a.stopReceiver()
	if strings.Contains(strings.Join(a.receiver.cmd.Args, " "), "private-access") {
		t.Fatal("token in argv")
	}
	select {
	case b := <-pcm:
		if string(b) != string([]byte{1, 0, 2, 0}) {
			t.Fatal("PCM changed")
		}
	case <-ctx.Done():
		t.Fatal("no PCM through core stream")
	}

	// Playback mutations and likes use the local receiver, never the phone.
	trackURI := "spotify:track:1234567890123456789012"
	a.last = goyplugin.MediaState{Player: "spotify", Name: "Spotify", State: goyplugin.MediaPlaying, Track: goyplugin.MediaTrack{URI: trackURI}, Can: capabilities}
	mutations := []string{}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/me/player/devices":
			return response(200, `{"devices":[{"id":"phone","name":"Phone"},{"id":"local","name":"goy Spotify"}]}`), nil
		case "/v1/me/player":
			return response(200, `{"device":{"id":"local","name":"goy Spotify"},"item":{"uri":"spotify:track:1234567890123456789012"}}`), nil
		case "/v1/me/library":
			if r.URL.Query().Get("uris") != trackURI {
				t.Error("wrong saved URI")
			}
		case "/v1/me/player/next", "/v1/me/player/previous", "/v1/me/player/pause":
			if r.URL.Query().Get("device_id") != "local" {
				t.Error("mutation targets another device")
			}
		default:
			t.Errorf("unexpected Spotify endpoint %s", r.URL.Path)
		}
		mutations = append(mutations, r.Method+" "+r.URL.Path)
		return response(204, ""), nil
	})
	if err = a.command(ctx, goyplugin.MediaCommand{Player: "spotify", Action: "like", Query: "spotify:track:another-track"}); err == nil || len(mutations) != 0 {
		t.Fatal("like applied after expected track changed", err, mutations)
	}
	for _, action := range []string{"like", "unlike", "next", "previous", "pause"} {
		if err = a.command(ctx, goyplugin.MediaCommand{Player: "spotify", Action: action}); err != nil {
			t.Fatal(action, err)
		}
	}
	if strings.Join(mutations, ",") != "PUT /v1/me/library,DELETE /v1/me/library" {
		t.Fatal(mutations)
	}
	if err = a.commandLocked(ctx, goyplugin.MediaCommand{Player: "spotify", Action: "play", Query: trackURI}); err != nil {
		t.Fatal(err)
	}
	commands, err := os.ReadFile(filepath.Join(a.p.Dir, "commands.test"))
	if err != nil || string(commands) != "next\nprevious\npause\nplay\n" {
		t.Fatal("commands did not use private native control", string(commands), err)
	}
	a.last.Track = goyplugin.MediaTrack{}
	if err = a.commandLocked(ctx, goyplugin.MediaCommand{Player: "spotify", Action: "resume"}); err != nil {
		t.Fatal("empty resume failed", err)
	}
	raw, err := os.ReadFile(filepath.Join(a.p.Dir, "requests.test"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var cold nativeCommand
	if json.Unmarshal([]byte(lines[len(lines)-1]), &cold) != nil || cold.ContextURI != "spotify:user:test-user:collection" || cold.Action != "play" {
		t.Fatal("cold start did not select owner favorites", cold)
	}
	a.stopReceiver()
	if a.receiver != nil {
		t.Fatal("receiver leaked")
	}
}

func testPlaybackBinding(t *testing.T, a *app, user string) {
	t.Helper()
	cache := filepath.Join(a.p.DataDir, "connect")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	c, _ := json.Marshal(map[string]any{"username": user, "auth_type": 1, "auth_data": "dGVzdA=="})
	if err := os.WriteFile(a.credentialsPath(), c, 0600); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(playbackBinding{User: user, Device: a.deviceName()})
	if err := os.WriteFile(a.bindingPath(), b, 0600); err != nil {
		t.Fatal(err)
	}
}

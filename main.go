// Spotify is a separate goyd plugin. No Spotify code is linked into goyd.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"github.com/FreeYaS/goy-spotify-plugin/internal/tunnel"
)

type publisher struct {
	ClientID string `json:"client_id"`
	// Optional fixed HTTPS panel origin; otherwise HTTPS or loopback browser origin.
	Origin         string `json:"origin"`
	RedirectURI    string `json:"redirect_uri"`
	ConnectionMode string `json:"connection_mode"`
}

type app struct {
	queryMemory                    musicQueryMemory   // guarded by mu
	queryHistory                   []musicQueryMemory // bounded recent musical entities, guarded by mu
	heardMu                        sync.Mutex
	heardText                      string
	heardAt                        time.Time
	catalogCache                   map[string]catalogSpelling // guarded by mu
	searchHints                    func(context.Context, string) ([]string, error)
	operationWG                    sync.WaitGroup
	operationMu                    sync.Mutex
	operationCancel                context.CancelFunc
	operationSeq                   uint64
	useSoloist                     bool
	autoplay                       bool
	soloistKey                     string
	soloist                        *soloistReceiver
	install                        soloistInstall
	p                              *goyplugin.Plugin
	ctx                            context.Context
	cancel                         context.CancelFunc
	mu                             sync.Mutex // account/session state and serialized Spotify requests
	pub                            publisher
	proxyEnabled                   bool
	proxyKey                       string
	settingsError                  string
	clientSecret                   string
	gateway                        *tunnel.Client
	localProxy                     *tunnel.LocalProxy
	token                          token
	pending                        pendingLogin
	httpClient                     *httpClient
	apiURL, tokenURL, authorizeURL string
	receiver                       *receiver
	receiverFailure                string
	pairUntil                      time.Time
	pairUser                       string
	pairInfoURL                    string
	pairUsingSaved                 bool
	pairTransferAt                 time.Time
	settingsSnapshot               map[string]any
	outputAllowed                  atomic.Bool
	last                           goyplugin.MediaState
	lastError                      string
	apiRetryAt                     time.Time
	receiverRetryAt                time.Time
	wake                           chan struct{}
	audioTime                      atomic.Int64
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p := goyplugin.New()
	a := newApp(p, ctx)
	a.searchHints = a.modelSearchHints
	a.registerMusicSearch()
	p.Player("spotify", a.command)
	p.ReplaceWhen("media.artwork", map[string]string{"player": "spotify"}, a.artwork)
	p.OnService = a.service
	p.OnSettings = func(p *goyplugin.Plugin) { a.applySettings(p.CurrentSettings()) }
	p.OnInit = func(p *goyplugin.Plugin) error {
		if b, err := os.ReadFile(filepath.Join(p.Dir, "publisher.json")); err == nil {
			if err = json.Unmarshal(b, &a.pub); err != nil {
				return errors.New("неверный publisher.json Spotify")
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.MkdirAll(p.DataDir, 0700); err != nil {
			return err
		}
		if err := os.Chmod(p.DataDir, 0700); err != nil {
			return err
		}
		a.applySettings(p.CurrentSettings())
		if b, err := os.ReadFile(a.tokenPath()); err == nil {
			if err = json.Unmarshal(b, &a.token); err != nil {
				return errors.New("повреждено подключение Spotify: подключите аккаунт заново")
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		// Runs outside initialize: host installs hooks before calls are made.
		if _, err := os.Stat(filepath.Join(p.DataDir, "device-name")); os.IsNotExist(err) {
			id, err := randomString()
			if err != nil {
				return err
			}
			if err = os.WriteFile(filepath.Join(p.DataDir, "device-name"), []byte("goy · "+id[:8]), 0600); err != nil {
				return err
			}
		}
		go a.run()
		return nil
	}
	err := p.Serve(ctx, os.Stdin, os.Stdout)
	a.cancel()
	a.cancelOperation()
	a.operationWG.Wait()
	a.mu.Lock()
	a.stopReceiver()
	if a.localProxy != nil {
		a.localProxy.Close()
	}
	a.mu.Unlock()
	if err != nil {
		p.Log.Print("Spotify plugin stopped")
	}
}

func newApp(p *goyplugin.Plugin, ctx context.Context) *app {
	ctx, cancel := context.WithCancel(ctx)
	return &app{useSoloist: true, autoplay: true, p: p, ctx: ctx, cancel: cancel, httpClient: newHTTPClient(), apiURL: "https://api.spotify.com/v1", tokenURL: "https://accounts.spotify.com/api/token", authorizeURL: "https://accounts.spotify.com/authorize", wake: make(chan struct{}, 1)}
}
func (a *app) signal() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}
func (a *app) run() {
	// Account-less plugins perform no network requests and start no decoder.
	delay := time.NewTimer(200 * time.Millisecond)
	defer delay.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-a.wake:
		case <-delay.C:
		}
		ctx, cancel := context.WithTimeout(a.ctx, 4*time.Second)
		a.mu.Lock()
		wait := time.Duration(0)
		if a.token.Refresh != "" {
			wait = 30 * time.Second
			err := a.pollPairing(ctx)
			if err == nil {
				err = a.ensureReceiver(ctx)
			}
			if err == nil && a.binding().User != "" {
				err = a.syncPlayback(ctx)
			}
			if err != nil {
				a.lastError = err.Error()
				if a.receiver == nil && a.last.State == goyplugin.MediaPlaying {
					stopped := a.last
					stopped.State = goyplugin.MediaStopped
					reportCtx, reportCancel := context.WithTimeout(a.ctx, time.Second)
					if a.p.MediaUpdate(reportCtx, stopped) == nil {
						a.last = stopped
					}
					reportCancel()
				}
			} else {
				a.lastError = ""
			}
			if a.last.State == goyplugin.MediaPlaying || time.Now().UnixNano()-a.audioTime.Load() < int64(5*time.Second) {
				wait = 3 * time.Second
			}
		}
		if a.pairingActive() {
			wait = 2 * time.Second
		}
		for _, retryAt := range []time.Time{a.apiRetryAt, a.receiverRetryAt} {
			if remaining := time.Until(retryAt); remaining > wait {
				wait = remaining
			}
		}
		a.mu.Unlock()
		cancel()
		if wait > 0 {
			delay.Reset(wait)
		} else {
			delay.Stop()
		}
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Soloist's local WebSocket is private, not routed through the network proxy.
type soloistEvents struct {
	mu             sync.Mutex
	conn           *websocket.Conn
	commandMu      sync.Mutex
	pending        chan bool
	pendingName    string
	state          map[string]json.RawMessage
	loggedIn       bool
	loginReady     chan struct{}
	playPending    bool // dispatched Play without a confirming playback event
	cold           bool
	active         bool
	playing        atomic.Bool
	startSeq       uint64
	ownerOK        atomic.Bool
	deviceID       string
	optionsChanged chan struct{}
	offlineSince   time.Time
	session        uint64
	shuffleBlocked bool
}

func (s *soloistEvents) command(ctx context.Context, name string, fields map[string]any) error {
	return s.sendCommand(ctx, name, fields, 0)
}

func (s *soloistEvents) sendCommand(ctx context.Context, name string, fields map[string]any, session uint64) error {
	s.commandMu.Lock()
	defer s.commandMu.Unlock()
	s.mu.Lock()
	conn := s.conn
	commandSession := s.session
	if conn == nil || (name == "set_shuffle" && (!s.canShuffleLocked(session) || s.shuffleBlocked)) {
		s.mu.Unlock()
		return errors.New("Soloist ещё подключается. Повторите через несколько секунд.")
	}
	reply := make(chan bool, 1)
	s.pending = reply
	s.pendingName = name
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.pending = nil; s.pendingName = ""; s.mu.Unlock() }()
	if fields == nil {
		fields = map[string]any{}
	}
	fields["type"] = "command"
	fields["command"] = name
	if err := ctx.Err(); err != nil {
		return err
	}
	// Cancelling a websocket write closes the shared connection. Finish the
	// local frame so Stop can use it, but let Stop interrupt the ACK wait.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	writeErr := wsjson.Write(writeCtx, conn, fields)
	cancel()
	if writeErr != nil {
		return errors.New("Соединение с Soloist закрыто.")
	}
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	var err error
	select {
	case ok := <-reply:
		if !ok {
			return errors.New("Soloist не принял команду.")
		}
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errors.New("Soloist не подтвердил команду.")
	}
	if name == "play" {
		// A written command can take effect even if its ACK hasn't arrived.
		s.markPlayPending(commandSession)
	} else if name == "pause" && err == nil {
		s.clearPlayPending()
	}
	return err
}

func (s *soloistEvents) markPlayPending(session uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == session {
		s.playPending = true
	}
}

func (s *soloistEvents) clearPlayPending() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.playPending = false
}

func (s *soloistEvents) needsPause() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loggedIn && s.ownerOK.Load() && (s.playPending || (s.active && s.playbackStatusLocked() == "playing"))
}

func (s *soloistEvents) playbackStatusLocked() string {
	var status string
	json.Unmarshal(s.state["status"], &status)
	return status
}

func (s *soloistEvents) snapshot() (bool, bool, playback) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p playback
	var options struct {
		Shuffle *bool `json:"shuffle"`
	}
	json.Unmarshal(s.state["options"], &options)
	p.Shuffle = options.Shuffle
	p.Device.ID = s.deviceID
	p.startSeq = s.startSeq
	json.Unmarshal(s.state["context"], &p.Context)
	// Connect also sends the account’s playback state while another device plays.
	p.Playing = s.loggedIn && s.active && s.ownerOK.Load() && s.playbackStatusLocked() == "playing"
	var entity struct {
		URI         string `json:"uri"`
		Decorations struct {
			Identity struct {
				Name string `json:"name"`
			} `json:"identity"`
			Playback struct {
				Duration int `json:"duration_ms"`
			} `json:"playback"`
			Visual struct {
				Cover []struct {
					URL string `json:"url"`
				} `json:"cover"`
			} `json:"visual_identity"`
			Parent struct {
				Entity struct {
					Decorations struct {
						Identity struct {
							Name string `json:"name"`
						} `json:"identity"`
					} `json:"decorations"`
				} `json:"entity"`
			} `json:"parent"`
			Creators []struct {
				Entity struct {
					URI         string `json:"uri"`
					Decorations struct {
						Identity struct {
							Name string `json:"name"`
						} `json:"identity"`
					} `json:"decorations"`
				} `json:"entity"`
			} `json:"creators"`
		} `json:"decorations"`
	}
	json.Unmarshal(s.state["item"], &entity)
	p.Item.URI = entity.URI
	p.Item.Name = entity.Decorations.Identity.Name
	p.Item.Duration = entity.Decorations.Playback.Duration
	p.Item.Album.Name = entity.Decorations.Parent.Entity.Decorations.Identity.Name
	for _, ar := range entity.Decorations.Creators {
		p.Item.Artists = append(p.Item.Artists, credit{Name: ar.Entity.Decorations.Identity.Name, URI: ar.Entity.URI})
	}
	for _, im := range entity.Decorations.Visual.Cover {
		p.Item.Album.Images = append(p.Item.Album.Images, struct {
			URL string `json:"url"`
		}{im.URL})
	}
	if strings.HasPrefix(p.Item.URI, "spotify:track:") {
		p.Item.External.Spotify = "https://open.spotify.com/track/" + strings.TrimPrefix(p.Item.URI, "spotify:track:")
	}
	var position struct {
		MS        int     `json:"position_ms"`
		Timestamp int64   `json:"timestamp_ms"`
		Speed     float64 `json:"speed"`
	}
	json.Unmarshal(s.state["position"], &position)
	p.Progress = position.MS
	if p.Playing && position.Timestamp > 0 && position.Speed > 0 {
		delta := time.Now().UnixMilli() - position.Timestamp
		if delta > 0 && delta < 3600000 {
			p.Progress += int(float64(delta) * position.Speed)
		}
	}
	return s.loggedIn, s.active, p
}

func (s *soloistEvents) applyPlaybackLocked(kind string, ev map[string]json.RawMessage) (refresh bool) {
	switch kind {
	case "playback_state":
		delete(s.state, "context")
		delete(s.state, "item")
		for k, v := range ev {
			s.state[k] = v
		}
		json.Unmarshal(ev["is_active"], &s.active)
		return false
	case "device_changed":
		json.Unmarshal(ev["is_active"], &s.active)
	case "context_changed":
		// Only a full state pairs the new context with the correct track.
		delete(s.state, "context")
		return true
	case "track_changed":
		delete(s.state, "context")
		s.state["item"] = ev["item"]
	}
	return ev["available_actions"] == nil
}

func (a *app) soloistEventLoop(ctx context.Context, s *soloistEvents) {
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()
	for ctx.Err() == nil {
		b, e := os.ReadFile(filepath.Join(a.soloistData(), "ws.port"))
		port, pe := strconv.Atoi(strings.TrimSpace(string(b)))
		if e != nil || pe != nil || port < 1 || port > 65535 {
			if !waitSoloist(ctx, 300*time.Millisecond) {
				return
			}
			continue
		}
		conn, _, e := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d", port), &websocket.DialOptions{HTTPClient: client})
		if e != nil {
			if !waitSoloist(ctx, time.Second) {
				return
			}
			continue
		}
		conn.SetReadLimit(512 << 10)
		s.mu.Lock()
		s.conn = conn
		s.session++
		s.mu.Unlock()
		var requested time.Time
		var dirty bool
		for {
			var ev map[string]json.RawMessage
			if wsjson.Read(ctx, conn, &ev) != nil {
				break
			}
			var kind string
			json.Unmarshal(ev["type"], &kind)
			s.mu.Lock()
			if s.state == nil {
				s.state = map[string]json.RawMessage{}
			}
			switch kind {
			case "auth_state":
				s.resetSessionLocked()
				json.Unmarshal(ev["logged_in"], &s.loggedIn)
				if s.loggedIn {
					s.loginReadyLocked()
				}
				json.Unmarshal(ev["is_active"], &s.active)
			case "playback_state", "device_changed", "context_changed", "track_changed":
				dirty = s.applyPlaybackLocked(kind, ev) || dirty
			case "playback_changed":
				s.state["status"] = ev["status"]
			case "options_changed":
				s.state["options"] = ev["options"]
			case "position_sync":
				s.state["position"] = ev["position"]
			case "command_result":
				var name string
				json.Unmarshal(ev["command"], &name)
				if s.pending != nil && name == s.pendingName {
					select {
					case s.pending <- true:
					default:
					}
				}
			case "error":
				if s.pending != nil {
					select {
					case s.pending <- false:
					default:
					}
				}
			}
			if raw, ok := ev["available_actions"]; ok {
				s.setActionsLocked(raw)
			}
			if (kind == "options_changed" || kind == "playback_state" || !s.active || !s.loggedIn) && s.optionsChanged != nil {
				close(s.optionsChanged)
				s.optionsChanged = nil
			}
			playing := s.loggedIn && s.active && s.playbackStatusLocked() == "playing"
			if !s.playing.Swap(playing) && playing {
				s.startSeq++
			}
			s.mu.Unlock()
			// One query in flight, plus at most one refresh for changes
			// that arrived while its reply was in transit.
			switch kind {
			case "playback_state":
				requested = time.Time{}
			case "auth_state":
				dirty = false
				requested = time.Time{}
			}
			if dirty && time.Since(requested) >= 3*time.Second {
				dirty, requested = false, time.Now()
				writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				err := wsjson.Write(writeCtx, conn, map[string]string{"type": "command", "command": "get_state"})
				cancel()
				if err != nil {
					break
				}
			}
			a.signal()
		}
		s.mu.Lock()
		s.conn = nil
		s.resetSessionLocked()
		if s.pending != nil {
			select {
			case s.pending <- false:
			default:
			}
		}
		s.mu.Unlock()
		a.signal()
		conn.CloseNow()
		if !waitSoloist(ctx, time.Second) {
			return
		}
	}
}
func waitSoloist(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
func (s *soloistEvents) resetSessionLocked() {
	s.session++
	s.ownerOK.Store(false)
	s.playing.Store(false)
	s.active, s.loggedIn, s.shuffleBlocked = false, false, false
	s.playPending = false
	clear(s.state)
	if s.offlineSince.IsZero() {
		s.offlineSince = time.Now()
	}
	if s.optionsChanged != nil {
		close(s.optionsChanged)
		s.optionsChanged = nil
	}
}

// Authentication is reported on the websocket independently of app.mu.
func (s *soloistEvents) loginReadyLocked() {
	s.offlineSince = time.Time{}
	s.cold = false
	if s.loginReady != nil {
		close(s.loginReady)
		s.loginReady = nil
	}
}

func (s *soloistEvents) login() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session, s.loggedIn
}

// A cloud check may have finished after a disconnect or account switch.
func (s *soloistEvents) verifyOwner(session uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session != s.session || !s.loggedIn {
		return false
	}
	s.ownerOK.Store(true)
	return true
}

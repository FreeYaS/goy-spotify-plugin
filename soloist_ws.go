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
	active         bool
	playing        atomic.Bool
	ownerOK        atomic.Bool
	deviceID       string
	optionsChanged chan struct{}
}

func (s *soloistEvents) command(ctx context.Context, name string, fields map[string]any) error {
	s.commandMu.Lock()
	defer s.commandMu.Unlock()
	s.mu.Lock()
	conn := s.conn
	if conn == nil {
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
	if err := wsjson.Write(ctx, conn, fields); err != nil {
		return errors.New("Соединение с Soloist закрыто.")
	}
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	select {
	case ok := <-reply:
		if !ok {
			return errors.New("Soloist не принял команду.")
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("Soloist не подтвердил команду.")
	}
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
	var status string
	json.Unmarshal(s.state["status"], &status)
	p.Playing = status == "playing"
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
		p.Item.Artists = append(p.Item.Artists, struct {
			Name string `json:"name"`
		}{ar.Entity.Decorations.Identity.Name})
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
		s.mu.Unlock()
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
			if raw, ok := ev["available_actions"]; ok {
				s.state["available_actions"] = raw
			}
			switch kind {
			case "auth_state":
				s.ownerOK.Store(false)
				json.Unmarshal(ev["logged_in"], &s.loggedIn)
				json.Unmarshal(ev["is_active"], &s.active)
			case "playback_state":
				for k, v := range ev {
					s.state[k] = v
				}
				json.Unmarshal(ev["is_active"], &s.active)
			case "device_changed":
				json.Unmarshal(ev["is_active"], &s.active)
			case "track_changed":
				s.state["item"] = ev["item"]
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
			if (kind == "options_changed" || kind == "playback_state") && s.optionsChanged != nil {
				close(s.optionsChanged)
				s.optionsChanged = nil
			}
			var st string
			json.Unmarshal(s.state["status"], &st)
			s.playing.Store(st == "playing" && s.loggedIn && s.active)
			s.mu.Unlock()
			if kind == "track_changed" || kind == "context_changed" || kind == "device_changed" {
				// Refresh action availability with the new context; query replies
				// are playback_state, never command_result for a control.
				if wsjson.Write(ctx, conn, map[string]string{"type": "command", "command": "get_state"}) != nil {
					break
				}
			}
			a.signal()
		}
		conn.CloseNow()
		s.mu.Lock()
		if s.conn == conn {
			s.conn = nil
		}
		s.playing.Store(false)
		if s.pending != nil {
			select {
			case s.pending <- false:
			default:
			}
		}
		s.mu.Unlock()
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

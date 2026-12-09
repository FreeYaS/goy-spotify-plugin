package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// Old cores reject unknown actions in media.update, so opt in only after
// the host advertises them. Existing playback remains available on old cores.
func (a *app) mediaCapabilities() []string {
	can := slices.Clone(capabilities)
	for _, action := range []string{"shuffle", "unshuffle"} {
		if slices.Contains(a.p.MediaActions, action) && (!a.useSoloist || a.soloist == nil || a.soloist.events.shuffleAvailable()) {
			can = append(can, action)
		}
	}
	return can
}

func (a *app) setShuffle(ctx context.Context, enabled bool) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if a.useSoloist {
		if a.soloist == nil || !a.soloist.events.ownerOK.Load() {
			return errors.New("Spotify Connect на колонке ещё не готов.")
		}
		s := &a.soloist.events
		if !s.shuffleAvailable() {
			return errors.New("Spotify не разрешает перемешивание текущей очереди. Откройте плейлист или понравившиеся треки.")
		}
		logged, active, p := s.snapshot()
		if !logged || !active || p.Item.URI == "" {
			return errors.New("На колонке нет текущей очереди для перемешивания.")
		}
		if p.Shuffle == nil || *p.Shuffle != enabled {
			if err := s.command(ctx, "set_shuffle", map[string]any{"enabled": enabled}); err != nil {
				return err
			}
			if err := s.waitShuffle(ctx, enabled); err != nil {
				return err
			}
		}
	} else {
		device, err := a.localDevice(ctx)
		if err != nil {
			return err
		}
		var current playback
		if err = a.request(ctx, "GET", "/me/player", nil, &current); err != nil {
			return err
		}
		if current.Device.ID != device || current.Item.URI == "" {
			return errors.New("На колонке нет текущей очереди для перемешивания.")
		}
		if current.Shuffle == nil || *current.Shuffle != enabled {
			path := "/me/player/shuffle?" + url.Values{"state": {strconv.FormatBool(enabled)}, "device_id": {device}}.Encode()
			if err = a.request(ctx, "PUT", path, nil, nil); err != nil {
				return err
			}
			var confirmed playback
			if err = a.request(ctx, "GET", "/me/player", nil, &confirmed); err != nil {
				return err
			}
			if confirmed.Device.ID != device || confirmed.Shuffle == nil || *confirmed.Shuffle != enabled {
				return errors.New("Spotify пока не подтвердил изменение перемешивания.")
			}
		}
	}
	// This value came from playback state, not just a command acknowledgement.
	a.last.Shuffle = &enabled
	a.signal()
	return nil
}

// Await existing state events; no polling or background goroutine.
func (s *soloistEvents) waitShuffle(ctx context.Context, enabled bool) error {
	for {
		s.mu.Lock()
		var options struct {
			Shuffle *bool `json:"shuffle"`
		}
		json.Unmarshal(s.state["options"], &options)
		if options.Shuffle != nil && *options.Shuffle == enabled {
			s.mu.Unlock()
			return nil
		}
		if s.optionsChanged == nil {
			s.optionsChanged = make(chan struct{})
		}
		changed := s.optionsChanged
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return errors.New("Spotify пока не подтвердил изменение перемешивания.")
		}
	}
}

// An advertised empty actions object means explicitly unavailable. Older
// receivers without the field keep their previous compatibility behavior.
func (s *soloistEvents) shuffleAvailable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, known := s.state["available_actions"]
	if !known {
		return true
	}
	var actions map[string]json.RawMessage
	if json.Unmarshal(raw, &actions) != nil {
		return false
	}
	_, ok := actions["shuffle"]
	return ok
}

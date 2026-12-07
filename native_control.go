package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"
)

type nativeCommand struct {
	ExpectedArtist string   `json:"expected_artist,omitempty"`
	ID             string   `json:"id"`
	Action         string   `json:"action"`
	URIs           []string `json:"uris,omitempty"`
	ContextURI     string   `json:"context_uri,omitempty"`
	PositionMS     int64    `json:"position_ms"`
}
type nativeReply struct {
	ID string `json:"id"`
	OK bool   `json:"ok"`
}

// Private stdin commands and nonce-bound stderr acknowledgements. Stdout stays
// PCM; no extra network listener or Spotify account data enters the core.
type nativeControl struct {
	writer io.WriteCloser
	mu     sync.Mutex
	id     string
	reply  chan nativeReply
}

func (c *nativeControl) receive(line string) {
	if !strings.HasPrefix(line, "GOY_CONTROL:") {
		return
	}
	var reply nativeReply
	if json.Unmarshal([]byte(strings.TrimPrefix(line, "GOY_CONTROL:")), &reply) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if reply.ID != c.id || c.reply == nil {
		return
	}
	select {
	case c.reply <- reply:
	default:
	}
}
func (c *nativeControl) command(ctx context.Context, done <-chan struct{}, command nativeCommand) error {
	id, err := randomString()
	if err != nil {
		return err
	}
	command.ID = id
	body, err := json.Marshal(command)
	if err != nil {
		return err
	}
	if len(body) > 32767 {
		return errors.New("слишком большая команда проигрывателю")
	}
	reply := make(chan nativeReply, 1)
	c.mu.Lock()
	if c.reply != nil {
		c.mu.Unlock()
		return errors.New("проигрыватель занят")
	}
	c.id, c.reply = id, reply
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.id = ""; c.reply = nil; c.mu.Unlock() }()
	if _, err = c.writer.Write(append(body, '\n')); err != nil {
		return errors.New("соединение с проигрывателем закрыто")
	}
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	select {
	case result := <-reply:
		if !result.OK {
			return errors.New("Spotify Connect пока не принял команду; повторите через несколько секунд")
		}
		return nil
	case <-done:
		return errors.New("Spotify Connect остановился")
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("проигрыватель не подтвердил команду; проверьте его подключение")
	}
}

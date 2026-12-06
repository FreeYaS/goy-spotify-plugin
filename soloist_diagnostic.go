package main

import (
	"bytes"
	"fmt"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"regexp"
	"strings"
	"sync"
)

// Bounded private stderr, exposed only as fixed diagnostic categories.
type soloistLog struct {
	mu sync.Mutex
	b  []byte
}

func (l *soloistLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(p)
	l.b = append(l.b, p...)
	if len(l.b) > 16384 {
		l.b = append([]byte(nil), l.b[len(l.b)-16384:]...)
	}
	return n, nil
}
func (l *soloistLog) summary() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := strings.ToLower(string(l.b))
	var found []string
	for _, v := range []string{"error", "warn", "proxy", "connect failed", "connection failed", "connection refused", "timeout", "timed out", "resolve", "dns", "certificate", "invalid api key", "api key rejected", "invalid key", "api key", "credentials", "authentication", "login", "logged in", "handshake", "4070", "unavailable", "denied", "forbidden", "invalid blob", "decrypt", "failed", "error=", "status=", "unsupported", "http 403", "http 401", "token", "nospak", "expired"} {
		if strings.Contains(s, v) {
			found = append(found, v)
		}
	}
	codes := regexp.MustCompile(`(?:http[/a-z0-9. ]*|status[=: ]+)([1-5][0-9]{2})(?:\D|$)`).FindAllStringSubmatch(s, -1)
	for _, c := range codes {
		found = append(found, "HTTP "+c[1])
	}
	if len(found) == 0 && len(bytes.TrimSpace(l.b)) > 0 {
		return "Есть служебные сообщения; известных ошибок не найдено."
	}
	return strings.Join(found, ", ")
}
func (a *app) soloistDiagnostics() goyplugin.ServiceStatus {
	s := a.status()
	if r := a.soloist; r != nil {
		logged, active, state := r.events.snapshot()
		msg := r.log.summary() + fmt.Sprintf("; authenticated=%t active=%t playing=%t owner=%t", logged, active, state.Playing, r.events.ownerOK.Load())
		if msg == "" {
			msg = "Ошибок проигрывателя нет."
		}
		s.Checks = []goyplugin.ServiceCheck{{Name: "Soloist", OK: true, Text: msg}, {Name: "Привязка", Text: "Запросы к native pairing: " + r.pairDiagnostic()}}
	}
	return s
}

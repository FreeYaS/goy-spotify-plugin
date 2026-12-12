package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/FreeYaS/goy-spotify-plugin/internal/tunnel"
)

// A gateway credential is bound to its HTTPS origin even across restarts.
// Changing the origin requires a new key; an existing key is never forwarded.
func (a *app) bindGateway(endpoint, key string) error {
	if a.p.DataDir == "" {
		return errors.New("не готов каталог настроек плагина")
	}
	path := filepath.Join(a.p.DataDir, "proxy-binding.json")
	u, _ := url.Parse(endpoint)
	origin := u.Scheme + "://" + u.Host
	var old struct {
		Origin string `json:"origin"`
		Hash   string `json:"hash"`
	}
	b, err := os.ReadFile(path)
	if err == nil {
		if json.Unmarshal(b, &old) != nil {
			return errors.New("повреждена привязка ключа прокси")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	hash := tunnel.KeyHash(key)
	if old.Hash == hash && old.Origin != "" && old.Origin != origin {
		return errors.New("Для другого адреса прокси введите новый ключ. Сохранённый ключ привязан к прежнему серверу.")
	}
	if old.Hash == hash && old.Origin == origin {
		return nil
	}
	data, _ := json.Marshal(struct {
		Origin string `json:"origin"`
		Hash   string `json:"hash"`
	}{origin, hash})
	if err = os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
func validHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
func (a *app) applySettings(values map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applySettingsLocked(values)
}
func (a *app) applySettingsLocked(values map[string]any) {
	if reflect.DeepEqual(a.settingsSnapshot, values) {
		return
	}
	previous := a.settingsSnapshot
	a.settingsSnapshot = make(map[string]any, len(values))
	for key, value := range values {
		a.settingsSnapshot[key] = value
	}
	a.autoplay = true
	if enabled, ok := values["autoplay"].(bool); ok {
		a.autoplay = enabled
	}
	// This preference changes how the next track is loaded, not the live
	// Connect session. Keep its process, owner gate and music uninterrupted.
	connectionSettings := func(in map[string]any) map[string]any {
		out := make(map[string]any, len(in))
		for k, v := range in {
			if k != "autoplay" {
				out[k] = v
			}
		}
		return out
	}
	if previous != nil && reflect.DeepEqual(connectionSettings(previous), connectionSettings(values)) {
		return
	}
	a.voice = voiceProfile{}
	a.dropLibrary(false)
	a.dropTaste(false)
	a.pairUntil = time.Time{}
	a.pairUser = ""
	// Configuring or reconfiguring transport never reuses a stale live socket.
	a.stopReceiver()
	if a.localProxy != nil {
		a.localProxy.Close()
		a.localProxy = nil
	}
	if transport, ok := a.httpClient.Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
	a.setArtwork("")
	a.httpClient = newHTTPClient()
	a.gateway = nil
	a.proxyEnabled = false
	a.proxyKey = ""
	a.settingsError = ""
	if engine, ok := values["player_engine"].(string); ok {
		a.useSoloist = engine != "librespot (совместимость)"
	}
	key, _ := values["soloist_api_key"].(string)
	a.soloistKey = strings.TrimSpace(key)
	a.apiURL = "https://api.spotify.com/v1"
	if id, ok := values["client_id"].(string); ok {
		id = strings.TrimSpace(id)
		if id != a.pub.ClientID {
			a.pending = pendingLogin{}
			a.apiRetryAt = time.Time{}
		}
		a.pub.ClientID = id
	}
	secret, _ := values["client_secret"].(string)
	a.clientSecret = strings.TrimSpace(secret)
	if redirect, ok := values["redirect_uri"].(string); ok {
		a.pub.RedirectURI = strings.TrimSpace(redirect)
	}
	mode, _ := values["transport_mode"].(string)
	if mode == "Полный Spotify-прокси" {
		endpoint, _ := values["gateway_url"].(string)
		endpoint = strings.TrimSpace(endpoint)
		key, _ := values["gateway_key"].(string)
		key = strings.TrimSpace(key)
		u, err := url.Parse(endpoint)
		if !validHTTPS(endpoint) || err != nil || u.Path != "/goy/tunnel" {
			a.settingsError = "Укажите HTTPS-адрес полного Spotify-прокси с путём /goy/tunnel."
			return
		}
		if len(key) < 32 || len(key) > 256 || strings.ContainsAny(key, "\r\n") {
			a.settingsError = "Введите ключ доступа к Spotify-прокси."
			return
		}
		if err = a.bindGateway(endpoint, key); err != nil {
			a.settingsError = err.Error()
			return
		}
		client := &tunnel.Client{Endpoint: endpoint, Key: key}
		a.gateway = client
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		transport.DialContext = client.DialContext
		a.httpClient.Transport = transport
	} else if mode != "" && mode != "Прямое подключение" {
		a.settingsError = "Выберите способ подключения Spotify."
		return
	} else if legacy, _ := values["use_proxy"].(bool); legacy {
		// Compatibility with the optional Web API-only gateway from plugin 0.1.
		raw, _ := values["api_base_url"].(string)
		raw = strings.TrimSpace(raw)
		u, err := url.Parse(raw)
		if !validHTTPS(raw) || err != nil || u.Hostname() == "api.spotify.com" {
			a.settingsError = "Укажите HTTPS-адрес Spotify-прокси без логина, пароля и параметров."
			return
		}
		key, _ := values["proxy_key"].(string)
		key = strings.TrimSpace(key)
		if len(key) < 32 || strings.ContainsAny(key, "\r\n") {
			a.settingsError = "Для Spotify-прокси нужен его служебный ключ. Настройте подключение ниже."
			return
		}
		a.apiURL = strings.TrimRight(raw, "/")
		a.proxyKey = key
		a.proxyEnabled = true
	}
	if a.pub.RedirectURI != "" {
		u, err := url.Parse(a.pub.RedirectURI)
		if err != nil || !validOrigin(u.Scheme+"://"+u.Host) || u.RawQuery != "" || u.Fragment != "" {
			a.settingsError = "Адрес возврата должен быть HTTPS или локальным loopback-адресом."
			return
		}
	}
	a.lastError = ""
	a.receiverRetryAt = time.Time{}
	a.soloistBackoff = 0
	a.receiverFailure = ""
	a.signal()
}

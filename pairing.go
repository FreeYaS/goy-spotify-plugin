package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

const pairingPort = "23957"
const pairingRequired = "Аккаунт подключён. Привяжите проигрыватель на следующем шаге мастера Spotify."
const librespotBindingFile = "playback-binding.json"
const soloistBindingFile = "soloist-binding.json"

type playbackBinding struct {
	DeviceID string `json:"device_id,omitempty"`
	User     string `json:"user"`
	Device   string `json:"device"`
}

func (a *app) bindingPath() string {
	if a.useSoloist {
		return filepath.Join(a.p.DataDir, soloistBindingFile)
	}
	return filepath.Join(a.p.DataDir, librespotBindingFile)
}
func (a *app) credentialsPath() string {
	return filepath.Join(a.p.DataDir, "connect", "credentials.json")
}
func (a *app) binding() playbackBinding {
	var b playbackBinding
	data, err := os.ReadFile(a.bindingPath())
	if err != nil || json.Unmarshal(data, &b) != nil || b.User == "" || b.Device != a.deviceName() {
		return playbackBinding{}
	}
	if a.useSoloist {
		if _, err := os.Stat(a.soloistData()); err != nil {
			return playbackBinding{}
		}
		return b
	}
	if !a.credentialsMatch(b.User) {
		return playbackBinding{}
	}
	return b
}
func (a *app) credentialsMatch(user string) bool {
	var c struct {
		Username string `json:"username"`
		AuthType int    `json:"auth_type"`
		AuthData string `json:"auth_data"`
	}
	data, err := os.ReadFile(a.credentialsPath())
	return err == nil && json.Unmarshal(data, &c) == nil && c.Username == user && c.AuthType == 1 && c.AuthData != ""
}
func (a *app) pairingActive() bool { return !a.pairUntil.IsZero() && time.Now().Before(a.pairUntil) }
func (a *app) clearBindingState() {
	a.voice = voiceProfile{}
	_ = os.Remove(a.recallPath())
	a.dropLibrary(true)
	a.dropTaste(true)
	a.outputAllowed.Store(false)
}
func (a *app) clearBinding() error {
	a.clearBindingState()
	if err := os.Remove(a.bindingPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
func (a *app) startPairing(ctx context.Context) error {
	if a.pairingActive() {
		return nil
	}
	var profile struct {
		ID string `json:"id"`
	}
	if err := a.request(ctx, "GET", "/me", nil, &profile); err != nil {
		return err
	}
	if profile.ID == "" {
		return errors.New("Spotify не подтвердил аккаунт для привязки")
	}
	a.stopReceiver()
	if err := a.clearBinding(); err != nil {
		return err
	}
	// Try an existing native session only during an explicit activation, and
	// verify ownership through Web API before accepting it. Invalid legacy
	// OAuth-derived caches fall back to fresh pairing instead of reconnecting.
	a.pairUsingSaved = a.credentialsMatch(profile.ID)
	if !a.pairUsingSaved {
		if err := a.archiveConnectCache(); err != nil {
			return err
		}
	}
	a.pairUser = profile.ID
	a.pairUntil = time.Now().Add(5 * time.Minute)
	a.receiverFailure = ""
	a.receiverRetryAt = time.Time{}
	a.lastError = ""
	if err := a.ensureReceiver(ctx); err != nil {
		a.pairUntil = time.Time{}
		return err
	}
	a.signal()
	return nil
}
func (a *app) pairInfo(ctx context.Context) (string, error) {
	target := a.pairInfoURL
	if target == "" {
		target = "http://127.0.0.1:" + pairingPort + "/?action=getInfo"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var info struct {
		ActiveUser string `json:"activeUser"`
	}
	if res.StatusCode != 200 {
		return "", errors.New("Connect ещё запускается")
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&info); err != nil {
		return "", err
	}
	return info.ActiveUser, nil
}
func (a *app) pollPairing(ctx context.Context) error {
	if a.useSoloist {
		return a.pollSoloistPairing(ctx)
	}
	if a.pairUntil.IsZero() {
		return nil
	}
	if a.receiverFailure != "" {
		a.pairUntil = time.Time{}
		return errors.New(a.receiverFailure)
	}
	if !a.pairingActive() {
		a.stopReceiver()
		a.pairUntil = time.Time{}
		return errors.New("Время привязки истекло. Нажмите «Начать привязку» ещё раз.")
	}
	user, err := a.pairInfo(ctx)
	if a.pairUsingSaved && user == "" {
		user = a.pairUser
		err = nil
	}
	if err != nil || user == "" {
		return nil
	}
	if user != a.pairUser {
		a.stopReceiver()
		a.pairUntil = time.Time{}
		_ = a.clearBinding()
		return errors.New("В приложении Spotify выбран другой аккаунт. Используйте аккаунт, подключённый в мастере.")
	}
	if !a.credentialsMatch(user) {
		return nil
	}
	if _, err = a.localDevice(ctx); err != nil {
		return nil
	}
	// Web API sees this exact receiver on the same account. Persist only after
	// native credentials and account ownership have both been verified.
	if err = os.Chmod(a.credentialsPath(), 0600); err != nil {
		return err
	}
	b, _ := json.Marshal(playbackBinding{User: user, Device: a.deviceName()})
	if err = os.WriteFile(a.bindingPath()+".tmp", b, 0600); err != nil {
		return err
	}
	if err = os.Rename(a.bindingPath()+".tmp", a.bindingPath()); err != nil {
		return err
	}
	a.stopReceiver()
	a.pairUntil = time.Time{}
	a.pairUser = ""
	a.pairUsingSaved = false
	a.receiverFailure = ""
	a.receiverRetryAt = time.Time{}
	a.lastError = ""
	// Restart once without discovery; future starts use only the saved native
	// session. Web API OAuth tokens are never passed to the receiver.
	a.signal()
	return nil
}
func (a *app) activate(ctx context.Context, origin string) goyplugin.ServiceStatus {
	status := a.status(origin)
	if !status.Ready || !status.Connected {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Аккаунт", Text: "Сначала завершите вход в Spotify."}}
		return status
	}
	var err error
	if a.binding().User != "" {
		err = a.ensureReceiver(ctx)
	} else if a.pairUntil.IsZero() {
		err = a.startPairing(ctx)
	} else {
		err = a.pollPairing(ctx)
	}
	status = a.status(origin)
	if err != nil {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Привязка проигрывателя", Text: err.Error()}}
		return status
	}
	paired := a.binding().User != ""
	text := "Откройте Spotify на телефоне или Mac и выберите «" + a.deviceName() + "» в списке устройств. Затем нажмите «Проверить привязку»."
	if paired {
		text = "Колонка привязана к этому аккаунту. Сессия сохранена."
	}
	status.Checks = []goyplugin.ServiceCheck{{Name: "Привязка проигрывателя", OK: paired, Text: text}}
	return status
}

func (a *app) pairButton() string {
	if a.binding().User != "" {
		return "Продолжить"
	}
	if a.pairingActive() {
		return "Проверить привязку"
	}
	return "Начать привязку"
}

func (a *app) archiveConnectCache() error {
	cache := filepath.Join(a.p.DataDir, "connect")
	if _, err := os.Stat(cache); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	previous := filepath.Join(a.p.DataDir, "connect.previous")
	if err := os.RemoveAll(previous); err != nil {
		return err
	}
	return os.Rename(cache, previous)
}

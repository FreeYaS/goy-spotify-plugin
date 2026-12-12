package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

type httpClient = http.Client

func newHTTPClient() *httpClient {
	return &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type token struct {
	Scope    string    `json:"scope,omitempty"`
	Access   string    `json:"access_token"`
	Refresh  string    `json:"refresh_token"`
	Expires  time.Time `json:"expires"`
	ClientID string    `json:"client_id,omitempty"`
}
type pendingLogin struct {
	state, verifier, redirect, origin, url string
	expires                                time.Time
}

func randomString() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func (a *app) tokenPath() string { return filepath.Join(a.p.DataDir, "account.json") }
func (a *app) saveToken(t token) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(a.tokenPath()+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(a.tokenPath()+".tmp", a.tokenPath())
}

// Hide both receiver bindings before publishing the replacement token so a
// restart cannot pair it with the old account. Leave live state alone until
// the token is saved, and put the bindings back if the switch fails.
func (a *app) replaceAccountToken(t token) error {
	dir := a.p.DataDir
	backup, err := os.MkdirTemp(dir, ".spotify-binding-")
	if err != nil {
		return err
	}
	defer os.Remove(backup) // A failed rollback leaves its backup available.

	var moved []string
	for _, name := range []string{librespotBindingFile, soloistBindingFile} {
		moveErr := os.Rename(filepath.Join(dir, name), filepath.Join(backup, name))
		if os.IsNotExist(moveErr) {
			continue
		}
		if moveErr != nil {
			err = moveErr
			break
		}
		moved = append(moved, name)
	}
	if err == nil {
		err = a.saveToken(t)
	}
	if err != nil {
		for _, name := range moved {
			if restoreErr := os.Rename(filepath.Join(backup, name), filepath.Join(dir, name)); restoreErr != nil {
				err = errors.Join(err, restoreErr)
			}
		}
		return err
	}
	for _, name := range moved {
		_ = os.Remove(filepath.Join(backup, name))
	}
	return nil
}

func validOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/") && (u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")))
}
func (a *app) redirectURI(origin string) string {
	if a.pub.RedirectURI != "" {
		return a.pub.RedirectURI
	}
	if validOrigin(origin) {
		return strings.TrimRight(origin, "/") + "/api/services/spotify/callback"
	}
	return "http://127.0.0.1:18080/api/services/spotify/callback"
}
func (a *app) status(origins ...string) goyplugin.ServiceStatus {
	origin := ""
	if len(origins) > 0 {
		origin = origins[0]
	}
	s := goyplugin.ServiceStatus{Connected: a.pub.ClientID != "" && a.token.Refresh != "" && a.token.ClientID == a.pub.ClientID, Ready: a.pub.ClientID != ""}
	appURL := "https://developer.spotify.com/dashboard"
	if a.pub.ClientID != "" {
		appURL += "/" + url.PathEscape(a.pub.ClientID)
	}
	s.Setup = []goyplugin.ServiceSetupStep{
		{Title: "Откройте своё Spotify-приложение", Text: "Войдите под владельцем приложения и откройте Settings. Приложение уже выбрано по настройкам этого плагина.", URL: appURL},
		{Title: "Добавьте Redirect URI", Text: "В Settings → Redirect URIs вставьте адрес ниже, нажмите Add, затем Save.", Value: a.redirectURI(origin)},
		{Title: "Проверьте доступ аккаунта", Text: "Нужен Spotify Premium. В Dev Mode аккаунт должен быть владельцем приложения или добавлен в User Management."},
		{Title: "Вернитесь и подключите аккаунт", Text: "Нажмите «Подключить», войдите в Spotify, затем скопируйте полный адрес после входа и вставьте его в поле панели. Если приложение уже настроено, предыдущие шаги можно пропустить."},
	}
	s.Wizard = []goyplugin.ServiceWizardStep{
		{ID: "account", Title: "Ваше Spotify-приложение", Text: "Введите Client ID своего приложения. Client Secret можно оставить пустым: используется PKCE.", Fields: []string{"client_id", "client_secret"}, Action: "configure", Instructions: []goyplugin.ServiceSetupStep{{Title: "Spotify Developer Dashboard", URL: appURL}}},
		{ID: "network", Title: "Подключение и регион", Text: "Выберите полный Spotify-прокси, чтобы трафик плагина выходил через его сервер. Страна аккаунта, Premium и разрешения приложения по-прежнему проверяются Spotify.", Fields: []string{"transport_mode", "gateway_url", "gateway_key"}, Action: "configure", RequireReady: false, CheckAction: "probe"},
		{ID: "redirect", Title: "Настройте возврат после входа", Text: "Откройте настройки своего приложения, добавьте адрес в Redirect URIs и нажмите Add → Save. Повторять при обычном перезапуске не нужно. Другой адрес можно задать в настройках плагина.", Instructions: []goyplugin.ServiceSetupStep{{Title: "Открыть своё приложение", URL: appURL}, {Title: "Скопируйте Redirect URI", Value: a.redirectURI(origin)}}, Action: "configure", RequireReady: false},
		{ID: "authorize", Title: "Подключите Spotify", Text: "Войдите в аккаунт Premium и подтвердите разрешения. В Dev Mode аккаунт должен быть владельцем приложения или находиться в его Users Management.", Action: "connect"},
		{ID: "player", Title: "Привяжите проигрыватель", Text: "Этот шаг связывает саму колонку с вашим Spotify. Подойдёт приложение Spotify на телефоне или Mac в домашней сети. После привязки можно управлять с обоих устройств, из панели и голосом.", Action: "activate", Button: a.pairButton(), Instructions: []goyplugin.ServiceSetupStep{{Title: "Имя колонки в Spotify", Value: a.deviceName()}, {Title: "Выберите устройство", Text: "Нажмите «Начать привязку», откройте Spotify → Устройства и выберите указанную колонку. Вернитесь в мастер и нажмите «Проверить привязку». На привязку даётся 5 минут."}}},
		{ID: "check", Title: "Проверим подключение", Text: "Проверим разрешение аккаунта, доступ к Spotify API и регистрацию плеера этой колонки. Музыка сама не включится.", Action: "check"},
		{ID: "sound", Title: "Проверим звук", Text: "Нажмите кнопку: колонка включит музыку. Проверим, что звук действительно доходит до аудиовыхода ядра. Громкость можно изменить обычными кнопками колонки.", Action: "verify", Button: "Включить тестовую музыку"},
		{ID: "finish", Title: "Spotify готов", Text: "Можно включать музыку, искать треки и плейлисты, переключать их и ставить лайки. Настройки всегда доступны в этом мастере.", Action: "finish"},
	}
	if a.useSoloist {
		a.soloistWizard(&s)
	}
	if s.Connected && !a.useSoloist {
		if a.binding().User == "" {
			s.NextStep = "player"
		} else {
			s.NextStep = "check"
		}
	}
	if s.Connected && s.NextStep == "check" && !a.token.personalized() {
		s.NextStep = "authorize"
		for i := range s.Wizard {
			step := &s.Wizard[i]
			if step.ID == "authorize" {
				step.Title = "Обновите разрешения Spotify"
				step.Text = "Для персонального поиска разрешите чтение топа, недавних треков и подписок. Войдите в тот же аккаунт, чтобы сохранить привязку и предпочтения. Другой аккаунт сбросит их."
				step.Button = "Обновить разрешения"
			}
		}
	}
	if a.settingsError != "" {
		s.Ready = false
		s.Message = a.settingsError
		return s
	}
	if !s.Ready {
		s.Message = "Откройте мастер подключения и укажите Client ID своего Spotify-приложения."
		return s
	}
	if _, err := os.Stat(filepath.Join(a.p.Dir, "librespot")); err != nil && !a.useSoloist {
		s.Ready = false
		s.Message = "В сборке отсутствует проигрыватель Spotify Connect."
		return s
	}
	if a.receiverFailure != "" {
		s.Message = a.receiverFailure
	} else if a.receiver != nil && a.receiver.diagnostic != nil && a.receiver.diagnostic.audioKeyDenied.Load() {
		s.Message = receiverAudioKeyDenied
	} else if a.lastError != "" {
		s.Message = a.lastError
	} else if s.Connected {
		if a.binding().User == "" {
			s.Message = pairingRequired
		} else {
			s.Message = "Spotify подключён. Колонка привязана к аккаунту."
		}
	} else {
		s.Message = "Войдите в Spotify и разрешите управление музыкой. Нужен Spotify Premium."
		if a.pub.ConnectionMode == "manual" {
			s.Message = "Войдите в Spotify, затем один раз вставьте адрес возврата в панель. Нужен Spotify Premium."
		}
	}
	return s
}
func (a *app) service(ctx context.Context, in goyplugin.ServiceRequest) (result any, serviceErr error) {
	if in.Action == "configure" || in.Action == "disconnect" {
		a.cancelOperation()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() {
		if status, ok := result.(goyplugin.ServiceStatus); ok {
			status.Ready = status.Ready && status.Connected && a.binding().User != ""
			if a.useSoloist {
				status.Ready = status.Ready && a.soloistInstalled() && a.soloist != nil
				if status.Ready {
					logged, _, native := a.soloist.events.snapshot()
					bound := a.binding()
					status.Ready = logged && bound.DeviceID != "" && native.Device.ID == bound.DeviceID
				}
			} else {
				status.Ready = status.Ready && a.receiver != nil
			}
			result = status
		}
	}()
	switch in.Action {
	case "status":
		return a.status(in.Origin), nil
	case "configure":
		a.applySettingsLocked(in.Settings)
		if in.Step == "key" && a.soloistKey == "" {
			return nil, errors.New("Введите личный API-ключ Soloist.")
		}
		return a.status(in.Origin), nil
	case "verify":
		return a.verifyPlayback(ctx, in.Origin), nil
	case "activate":
		if in.Step == "diagnostic" {
			return a.soloistDiagnostics(), nil
		}
		if a.useSoloist {
			return a.activateSoloist(ctx, in), nil
		}
		return a.activate(ctx, in.Origin), nil
	case "check":
		return a.checkConnection(ctx, in.Origin), nil
	case "probe":
		return a.probeConnection(ctx, in.Origin), nil
	case "connect":
		if a.pending.url != "" && time.Now().Before(a.pending.expires) {
			if strings.TrimRight(in.Origin, "/") != a.pending.origin {
				return nil, errors.New("Вход уже открыт в другой панели. Завершите его там или дождитесь истечения срока.")
			}
			status := a.status(in.Origin)
			status.Manual = a.manualLogin(in.Origin, a.pending.redirect)
			status.URL = a.pending.url
			u, _ := url.Parse(a.pending.redirect)
			status.CallbackOrigin = u.Scheme + "://" + u.Host
			return status, nil
		}
		if s := a.status(in.Origin); !s.Ready {
			return nil, errors.New(s.Message)
		}
		origin := strings.TrimRight(in.Origin, "/")
		if a.pub.Origin != "" {
			origin = strings.TrimRight(a.pub.Origin, "/")
			if origin != strings.TrimRight(in.Origin, "/") {
				return nil, fmt.Errorf("откройте панель по адресу %s", origin)
			}
		}
		if !validPanelOrigin(origin) {
			return nil, errors.New("Для входа Spotify откройте панель через HTTPS или SSH-туннель http://127.0.0.1:18080. Spotify не принимает HTTP-адреса локальной сети.")
		}
		nonce, err := randomString()
		if err != nil {
			return nil, err
		}
		verifier, err := randomString()
		if err != nil {
			return nil, err
		}
		stateJSON, _ := json.Marshal(map[string]string{"nonce": nonce, "origin": origin})
		state := base64.RawURLEncoding.EncodeToString(stateJSON)
		redirect := a.redirectURI(origin)
		u, err := url.Parse(redirect)
		if err != nil || !validOrigin(u.Scheme+"://"+u.Host) || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("неверный адрес возврата в сборке Spotify")
		}
		a.pending = pendingLogin{state: state, verifier: verifier, redirect: redirect, origin: origin, expires: time.Now().Add(10 * time.Minute)}
		hash := sha256.Sum256([]byte(verifier))
		q := url.Values{"client_id": {a.pub.ClientID}, "response_type": {"code"}, "redirect_uri": {redirect}, "state": {state}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "scope": {"streaming user-read-private user-read-playback-state user-modify-playback-state user-library-read user-library-modify playlist-read-private playlist-read-collaborative " + personalizationScopes}}
		a.pending.url = a.authorizeURL + "?" + q.Encode()
		return goyplugin.ServiceStatus{Ready: true, URL: a.pending.url, CallbackOrigin: u.Scheme + "://" + u.Host, Manual: a.manualLogin(origin, redirect)}, nil
	case "callback":
		pending := a.pending
		if in.CallbackURL != "" {
			u, err := url.Parse(strings.TrimSpace(in.CallbackURL))
			if err != nil || u.User != nil || u.Fragment != "" || u.Scheme+"://"+u.Host+u.Path != pending.redirect {
				return nil, errors.New("вставьте полный адрес возврата из окна входа Spotify")
			}
			in.Code = u.Query().Get("code")
			in.State = u.Query().Get("state")
			in.Error = u.Query().Get("error")
		}
		if in.Origin != "" && in.Origin != pending.origin {
			return nil, errors.New("возврат в другую панель запрещён")
		}
		if pending.state == "" || time.Now().After(pending.expires) || subtle.ConstantTimeCompare([]byte(pending.state), []byte(in.State)) != 1 {
			return nil, errors.New("вход устарел или не принадлежит этой колонке")
		}
		a.pending = pendingLogin{} // one-time, including declined consent
		if in.Error != "" || in.Code == "" {
			return nil, errors.New("вход Spotify отменён; можно повторить подключение")
		}
		t, err := a.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {in.Code}, "redirect_uri": {pending.redirect}, "client_id": {a.pub.ClientID}, "code_verifier": {pending.verifier}})
		if err != nil {
			return nil, err
		}
		if t.Refresh == "" {
			return nil, errors.New("Spotify не выдал постоянное разрешение; повторите вход")
		}
		keep, err := a.sameAccount(ctx, t)
		if err != nil {
			return nil, err
		}
		if keep && !t.personalized() {
			return nil, errors.New("Spotify не подтвердил новые разрешения. Старое подключение сохранено.")
		}
		if keep {
			if err = a.saveToken(t); err != nil {
				return nil, err
			}
			a.token = t
			a.signal()
			return a.status(in.Origin), nil
		}
		if err = a.replaceAccountToken(t); err != nil {
			return nil, err
		}
		a.stopReceiver()
		a.clearBindingState()
		a.last = goyplugin.MediaState{}
		a.token = t
		a.setArtwork("")
		a.clearCatalogContext()
		a.pairUntil = time.Time{}
		a.pairUser = ""
		a.lastError = ""
		a.receiverRetryAt = time.Time{}
		a.soloistBackoff = 0
		a.receiverFailure = ""
		a.signal()
		return a.status(in.Origin), nil
	case "disconnect":
		// Clear on disk before clearing memory so an IO failure is visible.
		if err := os.Remove(a.tokenPath()); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		a.stopReceiver()
		_ = os.RemoveAll(a.soloistData())
		a.token = token{}
		a.soloistBackoff = 0
		a.receiverRetryAt = time.Time{}
		a.setArtwork("")
		a.clearCatalogContext()
		a.pairUntil = time.Time{}
		a.pairUser = ""
		if err := a.clearBinding(); err != nil {
			return nil, err
		}
		a.pending = pendingLogin{}
		a.lastError = ""
		a.last = goyplugin.MediaState{}
		_ = os.RemoveAll(filepath.Join(a.p.DataDir, "connect"))
		_ = os.RemoveAll(filepath.Join(a.p.DataDir, "connect.previous"))
		if a.p != nil {
			_ = a.p.MediaUpdate(ctx, goyplugin.MediaState{Player: "spotify", State: goyplugin.MediaGone})
		}
		return a.status(in.Origin), nil
	}
	return nil, errors.New("неизвестное действие подключения")
}
func (a *app) exchange(ctx context.Context, form url.Values) (token, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if a.clientSecret != "" {
		req.SetBasicAuth(a.pub.ClientID, a.clientSecret)
	}
	res, err := a.httpClient.Do(req)
	if err != nil {
		return token{}, errors.New("не удалось связаться со Spotify; проверьте сеть")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return token{}, fmt.Errorf("Spotify не подтвердил вход (%d); подключите аккаунт заново", res.StatusCode)
	}
	var t struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int    `json:"expires_in"`
		Scope   string `json:"scope"`
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&t); err != nil {
		return token{}, errors.New("неверный ответ Spotify")
	}
	if t.Access == "" || t.Expires <= 0 {
		return token{}, errors.New("Spotify не выдал разрешение")
	}
	return token{Scope: t.Scope, Access: t.Access, Refresh: t.Refresh, Expires: time.Now().Add(time.Duration(t.Expires) * time.Second), ClientID: a.pub.ClientID}, nil
}
func (a *app) access(ctx context.Context) (string, error) {
	if a.token.Refresh != "" && a.token.ClientID != a.pub.ClientID {
		return "", errors.New("Приложение Spotify изменено. Подключите аккаунт заново.")
	}
	if a.token.Refresh == "" {
		return "", errors.New("сначала подключите Spotify в панели")
	}
	if time.Until(a.token.Expires) > time.Minute && a.token.Access != "" {
		return a.token.Access, nil
	}
	t, err := a.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.token.Refresh}, "client_id": {a.pub.ClientID}})
	if err != nil {
		return "", err
	}
	if t.Scope == "" {
		t.Scope = a.token.Scope
	}
	if t.Refresh == "" {
		t.Refresh = a.token.Refresh
	}
	if err = a.saveToken(t); err != nil {
		return "", err
	}
	a.token = t
	return t.Access, nil
}

// A hosted HTTPS callback bridge also supports panels opened over LAN HTTP.
func validPanelOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.Path == "" && (u.Scheme == "http" || u.Scheme == "https")
}

func (a *app) manualLogin(origin, redirect string) bool {
	if a.pub.ConnectionMode == "manual" {
		return true
	}
	u, e := url.Parse(redirect)
	if e != nil {
		return false
	}
	local := u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	return local && strings.TrimRight(origin, "/") != u.Scheme+"://"+u.Host
}

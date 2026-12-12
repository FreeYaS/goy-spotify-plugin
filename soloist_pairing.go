package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"os"
	"time"
)

func (a *app) activateSoloist(ctx context.Context, in goyplugin.ServiceRequest) goyplugin.ServiceStatus {
	status := a.status(in.Origin)
	if in.Step == "runtime" || !a.soloistInstalled() {
		a.install.mu.Lock()
		running, message, installErr := a.install.running, a.install.message, a.install.err
		a.install.mu.Unlock()
		if !a.soloistInstalled() {
			if !running && installErr == "" {
				a.installSoloist()
				running = true
				message = "Скачиваем Soloist с официального CDN Spotify…"
			}
			status.Pending = running
			if installErr != "" {
				message = installErr
				a.install.mu.Lock()
				a.install.err = ""
				a.install.mu.Unlock()
			}
			status.Checks = []goyplugin.ServiceCheck{{Name: "Установка плеера", Text: message}}
			return status
		}
		status.Checks = []goyplugin.ServiceCheck{{Name: "Установка плеера", OK: true, Text: "Soloist и отдельные библиотеки установлены на колонке."}}
		return status
	}
	if !status.Connected {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Аккаунт", Text: "Сначала подключите аккаунт Spotify."}}
		return status
	}
	if a.soloistKey == "" {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Ключ Soloist", Text: "Введите личный API-ключ Soloist на предыдущем шаге."}}
		return status
	}
	var err error
	if a.binding().User != "" {
		err = a.ensureSoloist(ctx)
		if err == nil {
			logged, _, _ := a.soloist.events.snapshot()
			if logged {
				err = a.restoreSoloistOwner(ctx, true)
			}
		}
	} else if !a.pairingActive() {
		var profile struct {
			ID string `json:"id"`
		}
		err = a.request(ctx, "GET", "/me", nil, &profile)
		if err == nil && profile.ID == "" {
			err = errors.New("Spotify не подтвердил владельца аккаунта.")
		}
		if err == nil {
			a.stopReceiver()
			a.pairUser = profile.ID
			a.pairTransferAt = time.Time{}
			a.pairUntil = time.Now().Add(5 * time.Minute)
			a.receiverRetryAt = time.Time{}
			a.soloistBackoff = 0
			err = a.ensureSoloist(ctx)
		}
	} else {
		err = a.pollSoloistPairing(ctx)
	}
	status = a.status(in.Origin)
	paired := a.binding().User != "" && a.soloist != nil && a.soloist.events.ownerOK.Load()
	text := "Откройте Spotify на телефоне или Mac и выберите «" + a.deviceName() + "». Затем нажмите «Проверить привязку»."
	if !paired && a.binding().User != "" {
		text = "Восстанавливаем сохранённое подключение Soloist. Повторный вход и выбор колонки в Spotify не требуются."
		status.Pending = err == nil || errors.Is(err, errDeviceConnecting)
	}
	if paired {
		text = "Soloist на этой колонке привязан к вашему аккаунту. Вход сохранён."
	}
	if err != nil {
		text = err.Error()
	}
	status.Checks = []goyplugin.ServiceCheck{{Name: "Привязка Soloist", OK: paired && err == nil, Text: text}}
	return status
}
func (a *app) pollSoloistPairing(ctx context.Context) error {
	bound := a.binding()
	if bound.User == "" && !a.pairingActive() {
		if !a.pairUntil.IsZero() {
			a.stopReceiver()
			a.pairUntil = time.Time{}
			return errors.New("Время привязки истекло. Начните привязку заново.")
		}
		return nil
	}
	if a.soloist == nil || (bound.User != "" && a.soloist.events.ownerOK.Load()) {
		return nil
	}
	session, logged := a.soloist.events.login()
	if !logged {
		return nil
	}
	user, id, err := a.soloistInfo(ctx)
	if err != nil {
		return nil
	}
	expected := a.pairUser
	if bound.User != "" {
		expected = bound.User
	}
	if expected == "" || (user != "" && user != expected) {
		a.stopReceiver()
		a.pairUntil = time.Time{}
		return errors.New("В Soloist выбран другой аккаунт. Выберите аккаунт, подключённый в мастере.")
	}
	// Current SDK no longer exposes activeUser in getInfo. The authenticated
	// Web API must report this exact native device as the account's player.
	var current playback
	if err := a.request(ctx, "GET", "/me/player", nil, &current); err != nil {
		return err
	}
	if current.Device.ID != id {
		// A cached Soloist session can be inactive after a restart. During the
		// explicit pairing window ask the account-scoped API to activate only
		// the exact device it sees; never infer ownership from a display name.
		if a.pairingActive() && time.Since(a.pairTransferAt) > 15*time.Second {
			device, e := a.localDevice(ctx)
			if e != nil || device != id {
				return nil
			}
			a.pairTransferAt = time.Now()
			return a.request(ctx, "PUT", "/me/player", map[string]any{"device_ids": []string{id}, "play": false}, nil)
		}
		return nil
	}
	if bound.User == "" {
		device, err := a.localDevice(ctx)
		if err != nil {
			return nil
		}
		if device != id {
			return errors.New("Spotify ещё не подтвердил устройство этой колонки.")
		}
		b, _ := json.Marshal(playbackBinding{User: expected, Device: a.deviceName(), DeviceID: id})
		if err = os.WriteFile(a.bindingPath()+".tmp", b, 0600); err != nil {
			return err
		}
		if err = os.Rename(a.bindingPath()+".tmp", a.bindingPath()); err != nil {
			return err
		}
	}
	if !a.soloist.events.verifyOwner(session) {
		return errDeviceConnecting
	}
	a.outputAllowed.Store(true)
	a.pairUntil = time.Time{}
	a.pairUser = ""
	a.lastError = ""
	return nil
}
func (a *app) soloistWizard(s *goyplugin.ServiceStatus) {
	// The core only renders provider-owned steps and polls asynchronous actions.
	runtimeStep := goyplugin.ServiceWizardStep{ID: "runtime", Title: "Установим плеер на колонку", Text: "Плагин подготовит отдельные библиотеки и скачает официальный Soloist. Прошивка не меняется. Обычно установка занимает меньше минуты.", Action: "activate", Button: "Установить Soloist"}
	keyStep := goyplugin.ServiceWizardStep{ID: "key", Title: "Личный ключ Soloist", Text: "Ключ Soloist отличается от Client ID. Откройте страницу Spotify, создайте ключ под своим Premium-аккаунтом и вставьте ниже. Он сохранится только на этой колонке.", Action: "configure", Fields: []string{"soloist_api_key"}, Instructions: []goyplugin.ServiceSetupStep{{Title: "Получить ключ Soloist", URL: "https://developer.spotify.com/dashboard/soloist"}}}
	wizard := append([]goyplugin.ServiceWizardStep{}, s.Wizard[:4]...)
	wizard = append(wizard, runtimeStep, keyStep)
	wizard = append(wizard, s.Wizard[4])
	wizard = append(wizard, goyplugin.ServiceWizardStep{ID: "playback", Title: "Продолжение музыки", Text: "После запрошенного трека Spotify может сам продолжить похожей музыкой. Рекомендации подбирает Spotify с учётом аккаунта; плейлисты и альбомы запускаются своей очередью.", Action: "configure", Fields: []string{"autoplay"}})
	wizard = append(wizard, s.Wizard[5:]...)
	s.Wizard = wizard
	if s.Connected {
		if !a.soloistInstalled() {
			s.NextStep = "runtime"
		} else if a.soloistKey == "" {
			s.NextStep = "key"
		} else if a.binding().User == "" {
			s.NextStep = "player"
		} else {
			s.NextStep = "check"
		}
	}
}

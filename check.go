package main

import (
	"context"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"net/http"
	"time"
)

func (a *app) checkConnection(ctx context.Context, origin string) goyplugin.ServiceStatus {
	status := a.status(origin)
	if !status.Ready {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Настройки", Text: status.Message}}
		return status
	}
	if !status.Connected {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Аккаунт", Text: "Сначала завершите вход в Spotify."}}
		return status
	}
	var profile struct {
		Product string `json:"product"`
		ID      string `json:"id"`
	}
	if err := a.request(ctx, "GET", "/me", nil, &profile); err != nil {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Spotify API", Text: err.Error()}}
		return status
	}
	status.Checks = append(status.Checks, goyplugin.ServiceCheck{Name: "Spotify API", OK: true, Text: "Аккаунт доступен через выбранное подключение."})
	if profile.Product != "" && profile.Product != "premium" {
		status.Checks = append(status.Checks, goyplugin.ServiceCheck{Name: "Premium", Text: "Для музыкального плеера нужен Spotify Premium."})
		return status
	}
	if bound := a.binding(); bound.User != "" && bound.User != profile.ID {
		status.Checks = append(status.Checks, goyplugin.ServiceCheck{Name: "Аккаунт проигрывателя", Text: "Проигрыватель связан с другим аккаунтом. Повторите привязку в мастере."})
		return status
	}
	if err := a.ensureReceiver(ctx); err != nil {
		status.Checks = append(status.Checks, goyplugin.ServiceCheck{Name: "Плеер колонки", Text: err.Error()})
		return status
	}
	if a.useSoloist && a.binding().User != "" {
		if err := a.restoreSoloistOwner(ctx, true); err != nil {
			status.Checks = append(status.Checks, goyplugin.ServiceCheck{Name: "Плеер колонки", Text: err.Error()})
			return status
		}
	}
	// Explicit setup check only; no permanent rapid polling or playback transfer.
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if _, err = a.localDevice(ctx); err == nil {
			break
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			status.Checks = append(status.Checks, goyplugin.ServiceCheck{Name: "Плеер колонки", Text: "Плеер ещё подключается. Повторите проверку."})
			return status
		case <-timer.C:
		}
	}
	check := goyplugin.ServiceCheck{Name: "Плеер колонки", OK: err == nil, Text: "Spotify Connect зарегистрировал эту колонку."}
	if err != nil {
		check.Text = err.Error()
	}
	status.Checks = append(status.Checks, check)
	return status
}

func (a *app) probeConnection(ctx context.Context, origin string) goyplugin.ServiceStatus {
	status := a.status(origin)
	if !status.Ready {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Настройки", Text: status.Message}}
		return status
	}
	request, err := http.NewRequestWithContext(ctx, "GET", "https://api.spotify.com/v1/me", nil)
	if err == nil {
		var response *http.Response
		response, err = a.httpClient.Do(request)
		if err == nil {
			response.Body.Close()
			if response.StatusCode == 401 {
				status.Checks = []goyplugin.ServiceCheck{{Name: "Подключение к Spotify", OK: true, Text: "Прокси и TLS работают. Можно подключать аккаунт."}}
				return status
			}
		}
	}
	status.Checks = []goyplugin.ServiceCheck{{Name: "Подключение к Spotify", Text: "Spotify недоступен через выбранный маршрут. Проверьте адрес и ключ прокси."}}
	return status
}

func (a *app) verifyPlayback(ctx context.Context, origin string) goyplugin.ServiceStatus {
	status := a.status(origin)
	if a.binding().User == "" {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Проигрыватель", Text: pairingRequired}}
		return status
	}
	start := time.Now().UnixNano()
	if err := a.commandLocked(ctx, goyplugin.MediaCommand{Player: "spotify", Action: "play", Kind: "genre", Query: "поп"}); err != nil {
		status.Checks = []goyplugin.ServiceCheck{{Name: "Воспроизведение", Text: err.Error()}}
		return status
	}
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := a.receiverPlaybackError(); err != nil {
			status.Checks = []goyplugin.ServiceCheck{{Name: "Совместимость плеера", Text: err.Error()}}
			status.Message = err.Error()
			return status
		}
		if a.audioTime.Load() > start {
			status.Checks = []goyplugin.ServiceCheck{{Name: "Звук колонки", OK: true, Text: "Плеер передаёт музыку в аудиовыход колонки. Доступны управление из панели, Spotify на телефоне и Mac, голосовые команды."}}
			return status
		}
		select {
		case <-ctx.Done():
			status.Checks = []goyplugin.ServiceCheck{{Name: "Звук колонки", Text: "Проверка прервана. Повторите её."}}
			return status
		case <-timer.C:
			status.Checks = []goyplugin.ServiceCheck{{Name: "Звук колонки", Text: "Команда отправлена, но звук от проигрывателя ещё не поступил. Проверьте подключение и повторите тест."}}
			return status
		case <-ticker.C:
		}
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

const personalizationScopes = "user-top-read user-read-recently-played user-follow-read"

func (t token) personalized() bool {
	var top, recent, followed bool
	for s := range strings.FieldsSeq(t.Scope) {
		switch s {
		case "user-top-read":
			top = true
		case "user-read-recently-played":
			recent = true
		case "user-follow-read":
			followed = true
		}
	}
	return top && recent && followed
}

// Verify the new authorization before committing it. A network failure must
// not discard a working login or mistake an unknown identity for a new one.
func (a *app) sameAccount(ctx context.Context, t token) (bool, error) {
	bound := a.binding().User
	if bound == "" {
		return false, nil
	}
	failed := errors.New("Не удалось подтвердить аккаунт Spotify. Старое подключение сохранено. Повторите вход.")
	req, err := a.apiRequest(ctx, "GET", "/me", nil, t.Access)
	if err != nil {
		return false, failed
	}
	res, err := a.httpClient.Do(req)
	if err != nil {
		return false, failed
	}
	defer res.Body.Close()
	var profile struct {
		ID string `json:"id"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&profile) != nil || profile.ID == "" {
		return false, failed
	}
	return profile.ID == bound, nil
}

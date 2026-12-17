package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const soloistDownload = "https://soloist-builds.spotifycdn.com/soloist_release_arm64.tar.gz"

type soloistInstall struct {
	mu      sync.Mutex
	running bool
	message string
	err     string
}

func (a *app) soloistRuntime() string { return filepath.Join(a.p.DataDir, "soloist-runtime") }
func (a *app) soloistData() string    { return filepath.Join(a.p.DataDir, "soloist") }
func (a *app) soloistInstalled() bool {
	_, e := os.Stat(filepath.Join(a.soloistRuntime(), "bin", "soloist"))
	return e == nil
}
func (a *app) installSoloist() {
	a.install.mu.Lock()
	defer a.install.mu.Unlock()
	if a.install.running {
		return
	}
	a.install.running = true
	a.install.err = ""
	a.install.message = "Скачиваем официальный Soloist и готовим библиотеки…"
	client := *a.httpClient
	client.Timeout = 90 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 3*time.Minute)
		defer cancel()
		err := a.installRuntime(ctx, &client)
		a.install.mu.Lock()
		defer a.install.mu.Unlock()
		a.install.running = false
		if err != nil {
			a.install.err = err.Error()
			a.install.message = ""
		} else {
			a.install.message = "Soloist установлен. Продолжите настройку ключа и привязки."
		}
		a.signal()
	}()
}
func (a *app) installRuntime(ctx context.Context, client *http.Client) error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "arm64" {
		return errors.New("Этот пакет Soloist предназначен для колонок Linux ARM64.")
	}
	tmp, err := os.MkdirTemp(a.p.DataDir, ".soloist-install-")
	if err != nil {
		return errors.New("Недостаточно места для установки Soloist.")
	}
	defer os.RemoveAll(tmp)
	b, err := os.ReadFile(filepath.Join(a.p.Dir, "runtime.json"))
	if err != nil {
		return errors.New("В пакете плагина нет библиотек Soloist.")
	}
	var manifest struct {
		SHA256 string `json:"sha256"`
	}
	if json.Unmarshal(b, &manifest) != nil || len(manifest.SHA256) != 64 {
		return errors.New("Неверный манифест библиотек Soloist.")
	}
	archive, err := os.Open(filepath.Join(a.p.Dir, "runtime.tar.gz"))
	if err != nil {
		return errors.New("Архив библиотек Soloist отсутствует.")
	}
	defer archive.Close()
	h := sha256.New()
	if _, err = io.Copy(h, io.LimitReader(archive, 40<<20)); err != nil || hex.EncodeToString(h.Sum(nil)) != manifest.SHA256 {
		return errors.New("Контрольная сумма библиотек Soloist не совпала.")
	}
	archive.Seek(0, 0)
	if err = unpackRuntime(archive, tmp); err != nil {
		return errors.New("Не удалось распаковать библиотеки Soloist.")
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", soloistDownload, nil)
	res, err := client.Do(req)
	if err != nil {
		return errors.New("Не удалось скачать Soloist. Проверьте подключение к Spotify.")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("CDN Spotify не отдал установочный файл Soloist.")
	}
	gz, err := gzip.NewReader(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return errors.New("Неверный архив Soloist.")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := false
	for {
		head, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return errors.New("Не удалось прочитать архив Soloist.")
		}
		if head.Typeflag != tar.TypeReg || filepath.Base(head.Name) != "soloist" {
			continue
		}
		if found || head.Size < 1<<20 || head.Size > 96<<20 {
			return errors.New("Неверный размер Soloist.")
		}
		found = true
		f, e := os.OpenFile(filepath.Join(tmp, "bin", "soloist"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
		if e != nil {
			return e
		}
		_, e = io.CopyN(f, tr, head.Size)
		ce := f.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
	}
	if !found {
		return errors.New("В архиве отсутствует Soloist.")
	}
	cmd := runtimeCommand(ctx, tmp, "soloist", "--version")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err = cmd.Run(); err != nil {
		return errors.New("Эта сборка Soloist несовместима с колонкой.")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopReceiver()
	current := a.soloistRuntime()
	previous := current + ".previous"
	if err = os.RemoveAll(previous); err != nil {
		return err
	}
	if _, err = os.Stat(current); err == nil {
		if err = os.Rename(current, previous); err != nil {
			return err
		}
	}
	if err = os.Rename(tmp, current); err != nil {
		_ = os.Rename(previous, current)
		return err
	}
	a.receiverFailure = ""
	a.receiverRetryAt = time.Time{}
	a.soloistBackoff = 0
	return nil
}
func unpackRuntime(input io.Reader, root string) error {
	gz, e := gzip.NewReader(input)
	if e != nil {
		return e
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	for {
		h, e := tr.Next()
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
		name := strings.TrimPrefix(h.Name, "./")
		if name == "" || name == "." {
			continue
		}
		clean := filepath.Clean(name)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || clean != strings.TrimSuffix(name, "/") {
			return errors.New("invalid archive path")
		}
		dst := filepath.Join(root, clean)
		if h.Typeflag == tar.TypeDir {
			if e = os.MkdirAll(dst, 0700); e != nil {
				return e
			}
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size < 0 {
			return errors.New("invalid archive member")
		}
		total += h.Size
		if total > 80<<20 {
			return errors.New("runtime too large")
		}
		if e = os.MkdirAll(filepath.Dir(dst), 0700); e != nil {
			return e
		}
		f, e := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		_, e = io.CopyN(f, tr, h.Size)
		ce := f.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
		if strings.HasPrefix(clean, "bin/") || strings.HasPrefix(clean, "lib/") {
			if e = os.Chmod(dst, 0700); e != nil {
				return e
			}
		}
	}
}

var startRuntime = (*exec.Cmd).Start

func runtimeCommand(ctx context.Context, root, name string, args ...string) *exec.Cmd {
	loader := filepath.Join(root, "lib", "ld-linux-aarch64.so.1")
	argv := append([]string{"--library-path", filepath.Join(root, "lib"), filepath.Join(root, "bin", name)}, args...)
	c := exec.CommandContext(ctx, loader, argv...)
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "LD_") && !strings.HasPrefix(env, "PROXYCHAINS_") && !strings.HasPrefix(env, "LIBRESPOT_") && !strings.HasPrefix(env, "GOY_SPOTIFY_") {
			c.Env = append(c.Env, env)
		}
	}
	c.Env = append(c.Env, "LD_LIBRARY_PATH="+filepath.Join(root, "lib"), "GLIBC_TUNABLES=glibc.pthread.rseq=0:glibc.malloc.arena_max=2:glibc.malloc.trim_threshold=262144")
	return c
}

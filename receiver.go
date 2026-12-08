package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"github.com/FreeYaS/goy-spotify-plugin/internal/tunnel"
)

// librespot 0.8.x: pipe backend is raw stereo S16, 44100 Hz. It owns
// preloading/gapless/Connect, while goyd owns ALSA, mixing and dialog ducking.
type receiver struct {
	cmd        *exec.Cmd
	stream     io.WriteCloser
	done       chan struct{}
	diagnostic *receiverDiagnostic
	control    *nativeControl
}

// Classify a bounded stderr tail in memory. Provider log text is never
// persisted or returned: it may contain account identifiers or credentials.
type receiverDiagnostic struct {
	tail           string
	rejected       bool
	audioKeyDenied atomic.Bool
	line           []byte
	discardLine    bool
	control        *nativeControl
}

func (d *receiverDiagnostic) Write(b []byte) (int, error) {
	n := len(b)
	if d.control != nil {
		for _, value := range b {
			if value == '\n' {
				if !d.discardLine {
					d.control.receive(string(d.line))
				}
				d.line = d.line[:0]
				d.discardLine = false
			} else if !d.discardLine {
				if len(d.line) >= 4096 {
					d.line = d.line[:0]
					d.discardLine = true
				} else {
					d.line = append(d.line, value)
				}
			}
		}
	}
	if len(b) > 512 {
		b = b[len(b)-512:]
	}
	d.tail += string(b)
	if strings.Contains(d.tail, "error audio key 0 1") {
		d.audioKeyDenied.Store(true)
	}
	if strings.Contains(d.tail, "Login request was denied: INVALID_CREDENTIALS") || strings.Contains(d.tail, "Login request was denied: BAD_REQUEST") {
		d.rejected = true
	}
	if len(d.tail) > 512 {
		d.tail = d.tail[len(d.tail)-512:]
	}
	return n, nil
}

const receiverAudioKeyDenied = "Spotify отказал этому аккаунту в ключе аудио для librespot (audio key error 0 1). Повторный вход и прокси это не исправляют. Для воспроизведения нужен официальный плеер Spotify Soloist; его подключение в этом мастере пока не реализовано."

func (a *app) receiverPlaybackError() error {
	if a.receiver != nil && a.receiver.diagnostic != nil && a.receiver.diagnostic.audioKeyDenied.Load() {
		a.receiverFailure = receiverAudioKeyDenied
		a.stopReceiver()
	}
	if a.receiverFailure != "" {
		return errors.New(a.receiverFailure)
	}
	return nil
}

const receiverAuthRejected = "Spotify Connect отклонил авторизацию проигрывателя. Вход в Web API сохранён; нужна отдельная привязка устройства Spotify Connect."

func (a *app) stopReceiver() {
	a.outputAllowed.Store(false)
	a.stopSoloist()
	if r := a.receiver; r != nil {
		if r.control != nil {
			_ = r.control.writer.Close()
		}
		_ = r.stream.Close()
		if r.cmd.Process != nil {
			_ = r.cmd.Process.Kill()
		}
		<-r.done
		a.receiver = nil
	}
}
func (a *app) deviceName() string {
	// Unique, stable and deliberately independent of the Spotify account.
	b, err := os.ReadFile(filepath.Join(a.p.DataDir, "device-name"))
	if err == nil && len(b) > 0 {
		if a.useSoloist {
			return string(b) + " · Soloist"
		}
		return string(b)
	}
	return "goy Spotify"
}
func (a *app) ensureReceiver(ctx context.Context) error {
	if a.useSoloist {
		return a.ensureSoloist(ctx)
	}
	if err := a.receiverPlaybackError(); err != nil {
		return err
	}
	if a.receiver != nil {
		select {
		case <-a.receiver.done:
			rejected := a.receiver.diagnostic != nil && a.receiver.diagnostic.rejected
			a.stopReceiver()
			if rejected && a.pairUsingSaved && a.pairingActive() {
				if err := a.archiveConnectCache(); err != nil {
					return err
				}
				a.pairUsingSaved = false
				return a.ensureReceiver(ctx)
			}
			if rejected {
				if err := a.clearBinding(); err != nil {
					return err
				}
				a.receiverFailure = receiverAuthRejected
				return errors.New(a.receiverFailure)
			}
			a.receiverRetryAt = time.Now().Add(30 * time.Second)
			return errors.New("Spotify Connect остановился; повторное подключение через 30 секунд")
		default:
			return nil
		}
	}
	if a.receiverFailure != "" {
		return errors.New(a.receiverFailure)
	}
	if time.Now().Before(a.receiverRetryAt) {
		return errors.New("Spotify Connect восстанавливает подключение")
	}
	paired := a.binding().User != ""
	if !paired && !a.pairingActive() {
		return errors.New(pairingRequired)
	}
	var err error
	binary := filepath.Join(a.p.Dir, "librespot")
	if _, err = os.Stat(binary); err != nil {
		return errors.New("в сборке отсутствует проигрыватель Spotify Connect")
	}
	// Registration must precede the core's PCM handshake.
	if err = a.p.MediaUpdate(ctx, goyplugin.MediaState{Player: "spotify", Name: "Spotify", State: goyplugin.MediaStopped, Can: a.mediaCapabilities()}); err != nil {
		return err
	}
	stream, err := a.p.MusicStream(ctx, "spotify", 44100, 2)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(a.ctx, binary, "--name", a.deviceName(), "--device-type", "speaker", "--ap-port", "443", "--backend", "pipe", "--format", "S16", "--initial-volume", "100", "--volume-ctrl", "fixed", "--system-cache", filepath.Join(a.p.DataDir, "connect"), "--disable-audio-cache", "--autoplay", "on")
	if a.pairingActive() {
		cmd.Args = append(cmd.Args, "--zeroconf-port", pairingPort, "--zeroconf-backend", "libmdns")
	} else {
		cmd.Args = append(cmd.Args, "--disable-discovery")
	}
	if a.gateway != nil {
		if a.localProxy == nil {
			a.localProxy, err = tunnel.StartLocal(*a.gateway)
			if err != nil {
				stream.Close()
				return errors.New("не удалось открыть локальный транспорт Spotify")
			}
		}
		cmd.Args = append(cmd.Args, "--proxy", a.localProxy.URL())
	}
	// The access token is never passed in argv, stdout or log output.
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "LIBRESPOT_") {
			cmd.Env = append(cmd.Env, env)
		}
	}
	cmd.Env = append(cmd.Env, "GOY_SPOTIFY_CONTROL=1")
	a.outputAllowed.Store(paired)
	cmd.Stdout = &audioActivity{Writer: stream, app: a}
	// Suppress provider diagnostics which may include account or token details.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stream.Close()
		return errors.New("не удалось открыть управление проигрывателем")
	}
	control := &nativeControl{writer: stdin}
	diagnostic := &receiverDiagnostic{control: control}
	cmd.Stderr = diagnostic
	if err = cmd.Start(); err != nil {
		stdin.Close()
		stream.Close()
		return errors.New("не удалось запустить Spotify Connect; проверьте сборку проигрывателя")
	}
	r := &receiver{cmd: cmd, stream: stream, done: make(chan struct{}), diagnostic: diagnostic, control: control}
	a.receiver = r
	go func() { _ = cmd.Wait(); _ = stream.Close(); close(r.done); a.signal() }()
	return nil
}

// A first PCM frame after silence wakes metadata sync immediately. Idle
// receivers do not need rapid API polling or a separate event daemon.
type audioActivity struct {
	io.Writer
	app  *app
	last int64 // only the child stdout copier writes this
}

func (w *audioActivity) Write(b []byte) (int, error) {
	if !w.app.outputAllowed.Load() {
		return len(b), nil
	}
	n, err := w.Writer.Write(b)
	nonzero := false
	for _, v := range b[:n] {
		if v != 0 {
			nonzero = true
			break
		}
	}
	if nonzero {
		now := time.Now().UnixNano()
		w.app.audioTime.Store(now)
		if now-w.last > int64(2*time.Second) {
			w.app.signal()
		}
		w.last = now
	}
	return n, err
}

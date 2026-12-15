package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"github.com/FreeYaS/goy-spotify-plugin/internal/tunnel"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type soloistReceiver struct {
	pairCode      atomic.Int64
	log           soloistLog
	pairGets      atomic.Int64
	pairPosts     atomic.Int64
	pairStatus    atomic.Int64
	ctx           context.Context
	pairServer    *http.Server
	cancel        context.CancelFunc
	done          chan struct{}
	pulse, player *exec.Cmd
	fifo          *os.File
	stream        io.WriteCloser
	events        soloistEvents
	infoURL       string
	exitCode      atomic.Int32
}

func (a *app) stopSoloist() {
	r := a.soloist
	if r == nil {
		return
	}
	r.cancel()
	r.events.playing.Store(false)
	if r.fifo != nil {
		r.fifo.Close()
	}
	if r.stream != nil {
		r.stream.Close()
	}
	for _, c := range []*exec.Cmd{r.player, r.pulse} {
		if c != nil && c.Process != nil {
			c.Process.Kill()
		}
	}
	<-r.done
	a.soloist = nil
}

// A first offline boot can miss the network entirely. Recycle that one
// receiver sooner; preserve normal reconnect grace and exponential backoff.
func (s *soloistEvents) loginGraceLocked() time.Duration {
	if s.cold {
		return 12 * time.Second
	}
	return 45 * time.Second
}

// Reuse run's timer. Never restart a healthy but inactive Connect device.
func (s *soloistEvents) nextCheck(idle time.Duration) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loggedIn || s.offlineSince.IsZero() {
		return idle
	}
	return min(idle, max(time.Second, s.loginGraceLocked()-time.Since(s.offlineSince)))
}

func (a *app) retrySoloist() {
	a.soloistBackoff = min(2*time.Minute, max(5*time.Second, 2*a.soloistBackoff))
	a.receiverRetryAt = time.Now().Add(a.soloistBackoff)
	a.signal()
}

func (a *app) ensureSoloist(ctx context.Context) error {
	if a.soloist != nil {
		select {
		case <-a.soloist.done:
			expired := a.soloist.exitCode.Load() == 10
			a.stopSoloist()
			if expired {
				a.installSoloist()
				return errors.New("Сборка Soloist истекла. Скачиваем обновление; привязка будет сохранена.")
			}
			a.retrySoloist()
			return errDeviceConnecting
		default:
			s := &a.soloist.events
			s.mu.Lock()
			logged, offline, grace := s.loggedIn, s.offlineSince, s.loginGraceLocked()
			s.mu.Unlock()
			if logged {
				a.soloistBackoff = 0
			} else if !offline.IsZero() && time.Since(offline) >= grace && !a.pairingActive() && a.binding().User != "" {
				// Soloist can stay alive indefinitely after an offline boot.
				a.stopSoloist()
				a.retrySoloist()
				return errDeviceConnecting
			}
			return nil
		}
	}
	if time.Now().Before(a.receiverRetryAt) {
		return errDeviceConnecting
	}
	a.receiverRetryAt = time.Time{}
	if !a.soloistInstalled() {
		return errors.New("Установите Soloist на шаге «Плеер» мастера.")
	}
	if a.soloistKey == "" {
		return errors.New("Добавьте личный API-ключ Soloist в мастере.")
	}
	bound := a.binding()
	if bound.User == "" && !a.pairingActive() {
		return errors.New(pairingRequired)
	}
	if err := a.startSoloist(ctx, bound); err != nil {
		if a.ctx.Err() == nil {
			a.retrySoloist()
		}
		return err
	}
	return nil
}

func (a *app) startSoloist(ctx context.Context, bound playbackBinding) error {
	root := a.soloistRuntime()
	data := a.soloistData()
	run := filepath.Join(a.p.DataDir, "soloist-run")
	for _, p := range []string{data, run, filepath.Join(a.p.DataDir, "soloist-cache")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			return err
		}
	}
	// Stdin setup avoids exposing the API key in arguments or provider logs.
	setupCtx, setupCancel := context.WithTimeout(ctx, 4*time.Second)
	setup := runtimeCommand(setupCtx, root, "soloist", "setup-api-key", "--data-dir", data)
	setup.Stdin = strings.NewReader(a.soloistKey + "\n")
	setup.Stdout = io.Discard
	setup.Stderr = io.Discard
	err := setup.Run()
	setupCancel()
	if err != nil {
		return errors.New("Soloist не смог сохранить API-ключ. Проверьте ключ и установку.")
	}
	ctxLife, cancel := context.WithCancel(a.ctx)
	r := &soloistReceiver{ctx: ctxLife, cancel: cancel, done: make(chan struct{})}
	fail := func(err error) error {
		cancel()
		for _, c := range []*exec.Cmd{r.player, r.pulse} {
			if c != nil && c.Process != nil {
				c.Process.Kill()
				c.Wait()
			}
		}
		if r.fifo != nil {
			r.fifo.Close()
		}
		if r.stream != nil {
			r.stream.Close()
		}
		return err
	}
	fifo := filepath.Join(run, "audio.pcm")
	_ = os.Remove(fifo)
	if err = syscall.Mkfifo(fifo, 0600); err != nil {
		return fail(err)
	}
	r.fifo, err = os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return fail(err)
	}
	config := fmt.Sprintf("load-module %s socket=%s auth-anonymous=1\nload-module %s sink_name=goy file=%s format=s16le rate=44100 channels=2 use_system_clock_for_timing=yes\nset-default-sink goy\n", filepath.Join(root, "lib", "module-native-protocol-unix.so"), filepath.Join(run, "pulse.sock"), filepath.Join(root, "lib", "module-pipe-sink.so"), fifo)
	if err = os.WriteFile(filepath.Join(run, "pulse.pa"), []byte(config), 0600); err != nil {
		return fail(err)
	}
	// Environment is scoped to these children; the core and firmware keep their loader.
	env := []string{"HOME=" + data, "XDG_RUNTIME_DIR=" + run, "PULSE_RUNTIME_PATH=" + run, "PULSE_STATE_PATH=" + run, "PULSE_SERVER=unix:" + filepath.Join(run, "pulse.sock")}
	_ = os.Remove(filepath.Join(run, "pulse.sock"))
	r.pulse = runtimeCommand(ctxLife, root, "pulseaudio", "-n", "-F", filepath.Join(run, "pulse.pa"), "--daemonize=no", "--exit-idle-time=-1", "--use-pid-file=no", "--disable-shm", "--log-level=error")
	r.pulse.Env = append(r.pulse.Env, env...)
	r.pulse.Stdout = io.Discard
	r.pulse.Stderr = io.Discard
	if err = r.pulse.Start(); err != nil {
		return fail(errors.New("Не удалось запустить частный аудиовывод Soloist."))
	}
	for i := 0; i < 30; i++ {
		if _, e := os.Stat(filepath.Join(run, "pulse.sock")); e == nil {
			break
		}
		if !waitSoloist(ctx, 50*time.Millisecond) {
			return fail(ctx.Err())
		}
	}
	if _, err = os.Stat(filepath.Join(run, "pulse.sock")); err != nil {
		return fail(errors.New("Аудиовывод Soloist не готов."))
	}
	if err = a.p.MediaUpdate(ctx, goyplugin.MediaState{Player: "spotify", Name: "Spotify", State: goyplugin.MediaStopped, Can: a.mediaCapabilities(), Pending: a.last.Pending}); err != nil {
		return fail(err)
	}
	r.stream, err = a.p.MusicStream(ctx, "spotify", 44100, 2)
	if err != nil {
		return fail(err)
	}
	_ = os.Remove(filepath.Join(data, "ws.port"))
	_ = os.Remove(filepath.Join(data, "ws.addr"))
	r.player = runtimeCommand(ctxLife, root, "soloist", "--device-name", a.deviceName(), "--data-dir", data, "--cache-dir", filepath.Join(a.p.DataDir, "soloist-cache"), "--cache-size", "100", "--initial-volume", "100", "--ws", "127.0.0.1:0")
	r.player.Env = append(r.player.Env, env...)
	r.player.Stdout = io.Discard
	r.player.Stderr = &r.log
	if a.gateway != nil {
		if a.localProxy == nil {
			a.localProxy, err = tunnel.StartLocal(*a.gateway)
			if err != nil {
				return fail(err)
			}
		}
		u, _ := url.Parse(a.localProxy.URL())
		host, port, _ := net.SplitHostPort(u.Host)
		proxyConfig := "strict_chain\nproxy_dns\nquiet_mode\nremote_dns_subnet 224\ntcp_read_time_out 15000\ntcp_connect_time_out 5000\nlocalnet 127.0.0.0/255.0.0.0\n[ProxyList]\nhttp " + host + " " + port + "\n"
		path := filepath.Join(run, "proxychains.conf")
		if err = os.WriteFile(path, []byte(proxyConfig), 0600); err != nil {
			return fail(err)
		}
		r.player.Env = append(r.player.Env, "LD_PRELOAD="+filepath.Join(root, "lib", "libproxychains.so.4"), "PROXYCHAINS_CONF_FILE="+path)
	}
	if err = r.player.Start(); err != nil {
		return fail(errors.New("Не удалось запустить Soloist."))
	}
	r.events.offlineSince = time.Now()
	r.events.cold = bound.User != "" && a.soloistBackoff == 0
	a.soloist = r
	a.startSoloistPairProxy(r)
	a.outputAllowed.Store(bound.User != "")
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		err := r.player.Wait()
		if r.player.ProcessState != nil {
			r.exitCode.Store(int32(r.player.ProcessState.ExitCode()))
		}
		_ = err
		cancel()
		r.fifo.Close()
		r.stream.Close()
		a.signal()
	}()
	go func() {
		defer wg.Done()
		r.pulse.Wait()
		cancel()
		r.fifo.Close()
		r.stream.Close()
		a.signal()
	}()
	go func() { defer wg.Done(); a.soloistEventLoop(ctxLife, &r.events) }()
	go func() {
		defer wg.Done()
		defer cancel() // A broken PCM stream also needs a fresh receiver.
		buf := make([]byte, 3528)
		writer := audioActivity{Writer: r.stream, app: a}
		for {
			n, e := r.fifo.Read(buf)
			// Go normally parks the reader in netpoll on Linux. A system
			// without pollable FIFOs may instead return a transient EAGAIN.
			if errors.Is(e, syscall.EAGAIN) && waitSoloist(ctxLife, 20*time.Millisecond) {
				continue
			}
			if e != nil {
				return
			}
			if n > 0 && r.events.ownerOK.Load() && r.events.playing.Load() && a.outputAllowed.Load() {
				if _, e = writer.Write(buf[:n]); e != nil {
					return
				}
			}
		}
	}()
	go func() { wg.Wait(); close(r.done); a.signal() }()
	return nil
}
func (a *app) soloistInfo(ctx context.Context) (string, string, error) {
	r := a.soloist
	if r == nil {
		return "", "", errors.New("Soloist не запущен.")
	}
	candidates := []string{}
	if r.infoURL != "" {
		candidates = append(candidates, r.infoURL)
	} else {
		inodes := map[string]bool{}
		fds, _ := os.ReadDir(fmt.Sprintf("/proc/%d/fd", r.player.Process.Pid))
		for _, fd := range fds {
			target, _ := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", r.player.Process.Pid, fd.Name()))
			if strings.HasPrefix(target, "socket:[") {
				inodes[strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")] = true
			}
		}
		ws, _ := os.ReadFile(filepath.Join(a.soloistData(), "ws.port"))
		for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
			b, _ := os.ReadFile(file)
			for _, line := range strings.Split(string(b), "\n") {
				f := strings.Fields(line)
				if len(f) < 10 || f[3] != "0A" || !inodes[f[9]] {
					continue
				}
				address := strings.Split(f[1], ":")
				if len(address) != 2 {
					continue
				}
				port, e := strconv.ParseUint(address[1], 16, 16)
				if e != nil || strconv.Itoa(int(port)) == strings.TrimSpace(string(ws)) {
					continue
				}
				for _, path := range []string{"/zc", "/spotify_info", "/"} {
					candidates = append(candidates, fmt.Sprintf("http://127.0.0.1:%d%s?action=getInfo", port, path))
				}
			}
		}
	}
	client := &http.Client{Timeout: 400 * time.Millisecond, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	for _, target := range candidates {
		req, _ := http.NewRequestWithContext(ctx, "GET", target, nil)
		res, e := client.Do(req)
		if e != nil {
			continue
		}
		var info struct {
			Device string `json:"deviceID"`
			User   string `json:"activeUser"`
			Name   string `json:"remoteName"`
		}
		e = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&info)
		res.Body.Close()
		if e == nil && res.StatusCode == 200 && info.Device != "" && info.Name == a.deviceName() {
			r.infoURL = target
			r.events.mu.Lock()
			r.events.deviceID = info.Device
			r.events.mu.Unlock()
			return info.User, info.Device, nil
		}
	}
	return "", "", errors.New("Soloist ещё готовит привязку. Подождите несколько секунд.")
}

// restoreSoloistOwner resumes a saved Connect binding without loading music.
// Both the panel wizard and player commands use the same ownership gate.
func (a *app) restoreSoloistOwner(ctx context.Context, allowTransfer bool) error {
	s := &a.soloist.events
	if !s.ownerOK.Load() {
		bound := a.binding()
		if bound.User == "" {
			return errors.New(pairingRequired)
		}
		session, logged := s.login()
		if !logged {
			return errors.New("Soloist ещё восстанавливает вход. Повторите через несколько секунд.")
		}
		user, id, err := a.soloistInfo(ctx)
		if err != nil {
			return err
		}
		if id != bound.DeviceID || (user != "" && user != bound.User) {
			return errors.New(pairingRequired)
		}
		for i := 0; i < 10; i++ {
			_, err = a.localDevice(ctx)
			if err == nil || !errors.Is(err, errDeviceConnecting) {
				break
			}
			if !waitSoloist(ctx, 200*time.Millisecond) {
				return ctx.Err()
			}
		}
		if err != nil {
			return err
		}
		// Restore activity through the native SDK, then independently verify
		// that the authenticated account reports this exact device as current.
		_, active, _ := s.snapshot()
		if !active {
			if err = s.command(ctx, "activate", nil); err != nil {
				return err
			}
			for i := 0; i < 20; i++ {
				_, active, _ = s.snapshot()
				if active {
					break
				}
				if !waitSoloist(ctx, 100*time.Millisecond) {
					return ctx.Err()
				}
			}
		}
		// Keep the fast path for normal Connect propagation. On explicit play
		// or setup only, allow two slower reads before giving up. Never retry
		// the playback command or treat an activation ACK as ownership proof.
		const fastReads = 8
		reads := fastReads
		if allowTransfer {
			reads += 2
		}
		emptyReads := 0
		transferred := false
		for i := 0; i < reads; i++ {
			if i > 0 {
				delay := 250 * time.Millisecond
				if i >= fastReads {
					delay = time.Duration(i-fastReads+1) * time.Second
				}
				if !waitSoloist(ctx, delay) {
					return ctx.Err()
				}
			}
			if seq, logged := s.login(); seq != session || !logged {
				return errDeviceConnecting
			}
			var current playback
			if err = a.request(ctx, "GET", "/me/player", nil, &current); err != nil {
				var upstream *spotifyHTTPError
				if !errors.As(err, &upstream) || upstream.status < 500 || upstream.status > 599 {
					return err
				}
				continue
			}
			_, active, _ := s.snapshot()
			confirmed := current.Device.ID == id
			if allowTransfer && active && current.Device.ID == "" && !current.Playing {
				emptyReads++
				// An idle account may keep returning 204 even after the
				// device list catches up. Transfer at most once, then read only.
				if emptyReads == 2 || emptyReads == 4 || i == reads-1 {
					var didTransfer bool
					confirmed, didTransfer, err = a.recoverIdlePlayer(ctx, bound, session, !transferred && i < reads-1)
					if err != nil {
						return err
					}
					transferred = transferred || didTransfer
				}
			}
			if confirmed && active {
				if !s.verifyOwner(session) {
					return errDeviceConnecting
				}
				a.outputAllowed.Store(true)
				break
			}
		}
		if !s.ownerOK.Load() {
			return errors.New("Soloist ещё восстанавливает подключение к аккаунту. Повторите команду через несколько секунд.")
		}
	}
	return nil
}

// recoverIdlePlayer runs only on explicit playback or setup. Never take
// playback from a different device, or treat a successful PUT as proof.
func (a *app) recoverIdlePlayer(ctx context.Context, bound playbackBinding, session uint64, transfer bool) (confirmed, transferred bool, err error) {
	var profile struct {
		ID string `json:"id"`
	}
	if err := a.request(ctx, "GET", "/me", nil, &profile); err != nil {
		return false, false, err
	}
	if profile.ID != bound.User {
		return false, false, errors.New("В Spotify выбран другой аккаунт. Проверьте привязку колонки.")
	}
	devices, err := a.devices(ctx)
	if err != nil {
		return false, false, err
	}
	var target connectDevice
	for _, dev := range devices {
		if dev.ID == bound.DeviceID {
			target = dev
		} else if dev.Active {
			return false, false, errDeviceConnecting
		}
	}
	if seq, logged := a.soloist.events.login(); !logged || seq != session {
		return false, false, errDeviceConnecting
	}
	if target.ID == "" {
		return false, false, nil
	}
	if target.Name != bound.Device || target.Restricted {
		return false, false, errDeviceConnecting
	}
	if target.Active || !transfer {
		return target.Active, false, nil
	}
	err = a.request(ctx, "PUT", "/me/player", map[string]any{"device_ids": []string{target.ID}, "play": false}, nil)
	return false, true, err
}

// Wait only before dispatch, never replay a command that might have run.
// A newer command cancels this operation through its existing context.
func (a *app) waitPlaybackLogin(ctx context.Context) error {
	r := a.soloist
	s := &r.events
	s.mu.Lock()
	if s.loggedIn || s.ownerOK.Load() {
		s.mu.Unlock()
		return ctx.Err()
	}
	if s.loginReady == nil {
		s.loginReady = make(chan struct{})
	}
	ready := s.loginReady
	s.mu.Unlock()
	if a.binding().User == "" {
		return errors.New(pairingRequired)
	}
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return errDeviceConnecting
	case <-timer.C: // restoreSoloistOwner rechecks state and reports the login error
	case <-ready:
	}
	return ctx.Err()
}

func (a *app) soloistCommand(ctx context.Context, c nativeCommand, before *playback) error {
	playback := c.Action == "play" || c.Action == "resume"
	if playback {
		if err := a.waitPlaybackLogin(ctx); err != nil {
			return err
		}
	}
	if err := a.restoreSoloistOwner(ctx, playback); err != nil {
		return err
	}
	s := &a.soloist.events
	if c.Action == "play" && (c.ContextURI != "" || len(c.URIs) > 0) {
		_, active, _ := s.snapshot()
		if !active {
			if err := s.command(ctx, "activate", nil); err != nil {
				return err
			}
			for i := 0; i < 30; i++ {
				_, active, _ = s.snapshot()
				if active {
					break
				}
				if !waitSoloist(ctx, 100*time.Millisecond) {
					return ctx.Err()
				}
			}
			if !active {
				return errors.New("Soloist ещё активирует воспроизведение. Повторите через несколько секунд.")
			}
		}
		// A native track context lets Spotify's own Autoplay continue from the
		// requested seed. A one-item Web API URI list creates a finite context.
		if a.autoplay && c.ContextURI == "" && len(c.URIs) == 1 && strings.HasPrefix(c.URIs[0], "spotify:track:") {
			return s.command(ctx, "play", map[string]any{"uri": c.URIs[0]})
		}
		// Load the new playback context in one account-scoped request instead
		// of appending each result to the user's manual queue. Spotify keeps
		// separately queued user tracks when changing contexts.
		s.mu.Lock()
		id, session := s.deviceID, s.session
		s.mu.Unlock()
		if id == "" {
			return errors.New("Soloist ещё регистрирует устройство.")
		}
		body := map[string]any{}
		if c.ContextURI != "" {
			body["context_uri"] = c.ContextURI
		} else {
			body["uris"] = c.URIs
			body["offset"] = map[string]int{"position": 0}
			body["position_ms"] = 0
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Activation can start cached account playback before the load.
		if before != nil {
			_, _, *before = s.snapshot()
		}
		err := a.loadSoloistQueue(ctx, id, body)
		if err == nil || ctx.Err() != nil {
			// Cancellation may arrive after Spotify received the load.
			s.markPlayPending(session)
		}
		return err
	}
	action := map[string]string{"resume": "play", "stop": "pause", "next": "skip_next", "previous": "skip_prev"}[c.Action]
	if action == "" {
		action = c.Action
	}
	if action == "pause" {
		s.playing.Store(false)
	}
	if action == "play" {
		_, active, _ := s.snapshot()
		if !active {
			if err := s.command(ctx, "activate", nil); err != nil {
				return err
			}
		}
	}
	fields := map[string]any{}
	if c.ContextURI != "" {
		fields["uri"] = c.ContextURI
	} else if len(c.URIs) > 0 {
		fields["uri"] = c.URIs[0]
	}
	if action == "seek" {
		fields["position_ms"] = c.PositionMS
	}
	if err := s.command(ctx, action, fields); err != nil {
		return err
	}
	return nil
}

func (r *soloistReceiver) pairDiagnostic() string {
	return fmt.Sprintf("GET %d, POST %d, HTTP %d, native %d", r.pairGets.Load(), r.pairPosts.Load(), r.pairStatus.Load(), r.pairCode.Load())
}

// Loading a queue is idempotent. The official service can briefly return 5xx
// while a restored Connect session is warming up. Retry this same load only;
// do not retry access denials, rate limits, skips or library mutations.
func (a *app) loadSoloistQueue(ctx context.Context, id string, body any) error {
	return a.idempotentSoloistRequest(ctx, "/me/player/play?device_id="+url.QueryEscape(id), body)
}

func (a *app) idempotentSoloistRequest(ctx context.Context, path string, body any) error {
	delays := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second}
	for attempt := 0; ; attempt++ {
		err := a.request(ctx, "PUT", path, body, nil)
		if err == nil {
			return nil
		}
		var upstream *spotifyHTTPError
		if !errors.As(err, &upstream) || upstream.status < 500 || upstream.status > 599 || attempt >= len(delays) {
			return err
		}
		if !waitSoloist(ctx, delays[attempt]) {
			return ctx.Err()
		}
	}
}

// A command ACK may precede the track_changed event. Do not clear Pending with
// the previous song: the voice model must see metadata for the requested music.
func (a *app) awaitSoloistPlayback(ctx context.Context, command nativeCommand, before playback) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var checked time.Time
	for {
		logged, active, current := a.soloist.events.snapshot()
		// A queue load can be acknowledged while the previous song still plays.
		// Restoring an invalidated context does not prove a playlist switch.
		switched := before.Context.URI != "" && current.Context.URI != "" && current.Context.URI != before.Context.URI
		stale := command.ContextURI != "" && command.ExpectedArtist == "" && before.Playing &&
			(before.Item.URI == "" || current.Item.URI == before.Item.URI) && current.startSeq == before.startSeq
		if logged && active && (!stale || switched) && requestedPlayback(command, before.Item.URI, current) {
			return a.syncPlayback(ctx)
		}
		// Older receivers may not expose context locally.
		if logged && active && !stale && current.Playing && current.Item.URI != "" && command.ContextURI != "" && command.ExpectedArtist == "" && time.Since(checked) >= time.Second {
			checked = time.Now()
			var cloud playback
			if err := a.request(ctx, "GET", "/me/player", nil, &cloud); err == nil && cloud.Device.ID == current.Device.ID && cloud.Context.URI == command.ContextURI {
				return a.syncPlayback(ctx)
			}
		}
		if !waitSoloist(ctx, 50*time.Millisecond) {
			return errors.New("Spotify принял команду, но пока не подтвердил запуск выбранной музыки. Повторите через несколько секунд.")
		}
	}
}
func requestedPlayback(command nativeCommand, previous string, current playback) bool {
	if !current.Playing || current.Item.URI == "" {
		return false
	}
	if len(command.URIs) > 0 {
		return current.Item.URI == command.URIs[0]
	}
	if command.ExpectedArtist != "" {
		for _, artist := range current.Item.Artists {
			if strings.EqualFold(artist.Name, command.ExpectedArtist) {
				return true
			}
		}
		return false
	}
	if command.ContextURI != "" {
		if (previous != "" && current.Item.URI != previous) || current.Context.URI == command.ContextURI {
			return true
		}
		// Soloist exposes the owner's collection as a Liked Songs playlist,
		// not the spotify:user:<owner>:collection URI used to load it.
		return strings.HasPrefix(command.ContextURI, "spotify:user:") &&
			strings.HasSuffix(command.ContextURI, ":collection") &&
			strings.HasPrefix(current.Context.URI, "spotify:playlist:") &&
			strings.EqualFold(current.Context.Decorations.Identity.Name, "Liked Songs")
	}
	return true // resume, already grounded by the ownership gate
}

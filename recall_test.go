package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

func TestRecallConfirmedPreferenceBeforeLibrary(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Genesis", "Other", "a"), likedTest("Genesis", "Justice", "b")})
	a.libraryJob = &libraryJob{user: "owner", next: time.Now().Add(time.Hour)}
	hit := a.library.songs[1]
	b, err := json.Marshal(map[string]any{"Account": fmt.Sprintf("%x", sha256.Sum256([]byte("owner"))), "Entries": []any{map[string]any{"Key": fmt.Sprintf("%x", sha256.Sum256([]byte("genesis"))), "URI": hit.URI, "Name": hit.Name, "Artist": "Justice", "Score": 3, "At": time.Now().Unix()}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(a.p.DataDir, "recall-v1.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	a.pollLibrary("owner")
	c, err := a.findCatalog(t.Context(), "Genesis", "Включи Genesis", false)
	if err != nil || c.Item.URI != hit.URI {
		t.Fatalf("learned tie break: %s %v", c.Item.URI, err)
	}
	c, err = a.findCatalog(t.Context(), "Genesis", "Включи трек Genesis от Other", false)
	if err != nil || c.Item.URI != a.library.songs[0].URI {
		t.Fatalf("explicit artist lost: %s %v", c.Item.URI, err)
	}
}

func heardTestSong(a *app, src string, s item, now time.Time) playback {
	s.Duration = 60000
	p := playback{Playing: true, Item: s}
	a.voiceControl(src, nativeCommand{Action: "play", URIs: []string{s.URI}}, "", now)
	a.voiceProgress(p, now)
	return p
}
func TestRecallListeningNeedsEvidence(t *testing.T) {
	a := testApp(t)
	a.loadRecall("owner")
	src := "Включи трек Инвизибл"
	hit := song("INVISIBLE", "Duran Duran", "a")
	now := time.Now().Add(-4 * time.Minute)
	for i := 0; i < 2; i++ {
		p := heardTestSong(a, src, hit, now)
		if _, ok := a.recalled(src, false); ok {
			t.Fatal("learned from launch or only one listen")
		}
		for n := 1; n <= 14; n++ {
			p.Progress = 3000 * n
			a.voiceProgress(p, now.Add(time.Duration(n)*3*time.Second))
		}
		now = now.Add(90 * time.Second)
	}
	c, ok := a.recalled("Поставь Инвизибл", false)
	if !ok || c.Item.URI != hit.URI {
		t.Fatal("lost pronunciation", c)
	}
	if _, ok = a.recalled("Включи группу Инвизибл", false); ok {
		t.Fatal("song became an artist")
	}
	data, err := os.ReadFile(a.recallPath())
	if err != nil || strings.Contains(strings.ToLower(string(data)), "инвизибл") || strings.Contains(string(data), "owner") {
		t.Fatal("raw words or identifier on disk", err)
	}
	a.voice = voiceProfile{}
	a.loadRecall("owner")
	if _, ok = a.recalled(src, false); !ok {
		t.Fatal("lost persisted choice")
	}
	a.loadRecall("other")
	if _, ok = a.recalled(src, false); ok {
		t.Fatal("account leak")
	}
	if err = a.clearBinding(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(a.recallPath()); !os.IsNotExist(err) {
		t.Fatal("not erased")
	}
}
func TestRecallSkipPauseSeekAndLike(t *testing.T) {
	a := testApp(t)
	a.loadRecall("owner")
	s := song("Genesis", "Justice", "a")
	src := "Включи Genesis"
	now := time.Now().Add(-time.Minute)
	p := heardTestSong(a, src, s, now)
	p.Progress = 50000
	a.voiceProgress(p, now.Add(time.Second))
	p.Playing = false
	a.voiceProgress(p, now.Add(2*time.Second))
	p.Playing = true
	p.Progress = 56000
	a.voiceProgress(p, now.Add(30*time.Second))
	if len(a.voice.Entries) != 0 {
		t.Fatal("credited a seek or pause")
	}
	a.voiceLike("spotify:track:other", true, now)
	if len(a.voice.Entries) != 0 {
		t.Fatal("wrong track liked")
	}
	a.voiceLike(s.URI, true, now)
	if _, ok := a.recalled(src, false); !ok {
		t.Fatal("like ignored")
	}
	heardTestSong(a, src, s, now)
	a.voiceControl("", nativeCommand{Action: "next"}, "", now.Add(time.Second))
	if a.voice.Entries[0].Score != 2 {
		t.Fatal("early skip", a.voice.Entries)
	}
	a.voiceLike(s.URI, false, now)
	if _, ok := a.recalled(src, false); ok {
		t.Fatal("unlike ignored")
	}
}

// Exercise the real control framing without sending audio or playback requests.
type recallReceiver struct {
	nativeCommand
	ctl *nativeControl
}

func (r *recallReceiver) Write(b []byte) (int, error) {
	r.nativeCommand = nativeCommand{}
	if err := json.Unmarshal(b, &r.nativeCommand); err != nil {
		return 0, err
	}
	ack, _ := json.Marshal(nativeReply{ID: r.ID, OK: true})
	r.ctl.receive("GOY_CONTROL:" + string(ack))
	return len(b), nil
}
func (r *recallReceiver) Close() error { return nil }
func recallApp(t *testing.T) (*app, *recallReceiver) {
	a := testApp(t)
	a.loadRecall("owner")
	r := &recallReceiver{ctl: &nativeControl{}}
	r.ctl.writer = r
	a.receiver = &receiver{control: r.ctl, done: make(chan struct{})}
	return a, r
}
func TestRecallCorrectionThroughControl(t *testing.T) {
	a, r := recallApp(t)
	now := time.Now().Add(-30 * time.Second)
	a.library = indexLibrary([]savedSong{likedTest("Genesis", "Other", "a"), likedTest("Genesis", "Justice", "b")})
	heardTestSong(a, "Включи Genesis", song("Genesis", "Other", "a"), now)
	if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Source: "Нет, от Justice.", Kind: "artist", Query: "Justice"}); err != nil {
		t.Fatal(err)
	}
	if len(r.URIs) != 1 || r.URIs[0] != a.library.songs[1].URI {
		t.Fatal("wrong correction", r.nativeCommand)
	}
	if _, ok := a.recalled("Включи Genesis", false); ok {
		t.Fatal("learned before playback")
	}
	p := playback{Playing: true, Item: song("Genesis", "Justice", "b")}
	p.Item.Duration = 60000
	a.voice.play.started = now
	for n := 0; n <= 4; n++ {
		p.Progress = n * 3000
		a.voiceProgress(p, now.Add(time.Duration(n)*3*time.Second))
	}
	if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Source: "Включи Genesis.", Kind: "artist", Query: "Genesis"}); err != nil {
		t.Fatal(err)
	}
	if len(r.URIs) != 1 || r.URIs[0] != a.library.songs[1].URI {
		t.Fatal("model kind overrode correction", r.nativeCommand)
	}
}
func TestRecallArtistAliasThroughControl(t *testing.T) {
	a, r := recallApp(t)
	now := time.Now().Add(-time.Minute)
	src := "Включи свой сайт Бойз."
	artist := "$uicideboy$"
	uri := "spotify:artist:" + strings.Repeat("d", 22)
	a.voiceControl(src, nativeCommand{Action: "play", ContextURI: uri, ExpectedArtist: artist}, "", now)
	p := playback{Playing: true, Item: song("Track", artist, "e")}
	a.voiceProgress(p, now)
	a.voiceLike(p.Item.URI, true, now)
	if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Source: src, Kind: "artist", Query: "Wrong"}); err != nil {
		t.Fatal(err)
	}
	if r.ContextURI != uri || r.ExpectedArtist != artist {
		t.Fatal(r.nativeCommand)
	}
	if _, ok := a.recalled("Включи трек свой сайт Бойз.", false); ok {
		t.Fatal("artist stole song")
	}
}
func TestRecallRejectBeatsSavedAndLearned(t *testing.T) {
	a, r := recallApp(t)
	now := time.Now().Add(-5 * time.Second)
	src := "Включи трек Genesis"
	a.library = indexLibrary([]savedSong{likedTest("Genesis", "Other", "a")})
	p := heardTestSong(a, src, song("Genesis", "Other", "a"), now)
	a.voiceLike(p.Item.URI, true, now)
	a.heardText = "Нет, не это!"
	a.heardAt = time.Now()
	if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Source: src, Query: "Genesis", Kind: "track"}); err == nil || r.Action != "" {
		t.Fatal("replayed rejected track")
	}
	a.voice = voiceProfile{}
	a.loadRecall("owner")
	if _, err := a.findCatalog(t.Context(), "Genesis", src, false); err == nil {
		t.Fatal("rejection forgotten")
	}
	if v, err := a.findCatalog(t.Context(), "Genesis", src+" от Other", false); err != nil || v.Item.URI != p.Item.URI {
		t.Fatal("explicit request blocked", err)
	}
}
func TestRejectionWakeWord(t *testing.T) {
	for _, text := range []string{"Нет, не это!", "«АЛИСА», Алиса! Нет, не это."} {
		if !rejection(text) {
			t.Errorf("missed rejection in %q", text)
		}
	}
}
func TestRecallCorrectionUsesHeardAlias(t *testing.T) {
	a, _ := recallApp(t)
	src := "Включи Дженезис"
	now := time.Now().Add(-30 * time.Second)
	a.library = indexLibrary([]savedSong{likedTest("Genesis", "Other", "a"), likedTest("Genesis", "Justice", "b")})
	heardTestSong(a, src, song("Genesis", "Other", "a"), now)
	if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Source: "Нет, от Justice", Query: "Justice", Kind: "artist"}); err != nil {
		t.Fatal(err)
	}
	a.voice.play.started = now
	p := playback{Playing: true, Item: song("Genesis", "Justice", "b")}
	for n := 0; n <= 4; n++ {
		p.Progress = n * 3000
		a.voiceProgress(p, now.Add(time.Duration(n)*3*time.Second))
	}
	if v, ok := a.recalled(src, false); !ok || v.Item.URI != p.Item.URI {
		t.Fatal("lost corrected pronunciation")
	}
}
func TestRecallTieAndDecay(t *testing.T) {
	a := testApp(t)
	a.loadRecall("owner")
	src := "Включи Genesis"
	key, _, _ := voiceKey(src)
	now := time.Now()
	for _, s := range []item{song("Genesis", "Other", "a"), song("Genesis", "Justice", "b")} {
		a.vote(voiceEntry{Key: key, URI: s.URI, Name: s.Name, Artist: s.Artists[0].Name}, 2, now)
	}
	if _, ok := a.recalled(src, false); ok {
		t.Error("tie broken by file order")
	}
	a.voice.Entries[0].At = now.Add(-31 * 24 * time.Hour).Unix()
	if c, ok := a.recalled(src, false); !ok || c.Item.Artists[0].Name != "Justice" {
		t.Error("recent preference lost")
	}
	a.voice.Entries[1].At = now.Add(-181 * 24 * time.Hour).Unix()
	if _, ok := a.recalled(src, false); ok {
		t.Error("expired preference")
	}
}
func TestRecallRequiresRequestedCredit(t *testing.T) {
	a := testApp(t)
	a.loadRecall("owner")
	now := time.Now().Add(-30 * time.Second)
	p := heardTestSong(a, "Включи трек Genesis от Justice", song("Genesis", "Other", "a"), now)
	a.voiceLike(p.Item.URI, true, now)
	if len(a.voice.Entries) != 0 {
		t.Fatal("wrong artist learned despite named credit")
	}
}
func TestRecallBoundedProfile(t *testing.T) {
	a := testApp(t)
	a.loadRecall("owner")
	now := time.Now()
	src := "Включи трек Genesis"
	key, _, _ := voiceKey(src)
	for i := 0; i < recallLimit; i++ {
		a.voice.Entries = append(a.voice.Entries, voiceEntry{Key: voiceHash(fmt.Sprint(i)), URI: fmt.Sprintf("spotify:track:%022d", i), Name: "Title", Artist: "Artist", Score: 2, At: now.Unix()})
	}
	a.vote(voiceEntry{Key: key, URI: song("Genesis", "Justice", "b").URI, Name: "Genesis", Artist: "Justice"}, 3, now)
	a.voice = voiceProfile{}
	a.loadRecall("owner")
	if len(a.voice.Entries) != recallLimit || a.voice.Entries[0].Key != voiceHash("1") {
		t.Fatal("limit or eviction")
	}
	if _, ok := a.recalled(src, false); !ok {
		t.Fatal("lost newest choice")
	}
	stat, err := os.Stat(a.recallPath())
	if err != nil || stat.Mode().Perm() != 0600 {
		t.Fatal("not private", err)
	}
	t.Logf("entries=%d profile_bytes=%d", len(a.voice.Entries), stat.Size())
	if err = os.WriteFile(a.recallPath(), []byte(`{"Account":`), 0600); err != nil {
		t.Fatal(err)
	}
	a.voice = voiceProfile{}
	a.loadRecall("owner")
	if len(a.voice.Entries) != 0 {
		t.Fatal("loaded incomplete profile")
	}
}
func TestRecallNoRemoteOrAutoplay(t *testing.T) {
	a := testApp(t)
	a.loadRecall("owner")
	src := "Включи трек Genesis"
	now := time.Now().Add(-time.Minute)
	s := soloistEvents{loggedIn: true, active: false, state: map[string]json.RawMessage{"status": json.RawMessage(`"playing"`), "item": json.RawMessage(`{"uri":"spotify:track:aaaaaaaaaaaaaaaaaaaaaa","decorations":{"identity":{"name":"Genesis"},"playback":{"duration_ms":60000},"creators":[{"entity":{"decorations":{"identity":{"name":"Justice"}}}}]}}`)}}
	s.ownerOK.Store(true)
	_, _, p := s.snapshot()
	a.voiceControl(src, nativeCommand{Action: "play", URIs: []string{p.Item.URI}}, "", now)
	a.voiceProgress(p, now)
	a.voiceLike(p.Item.URI, true, now)
	if len(a.voice.Entries) != 0 {
		t.Fatal("remote playback credited")
	}
	s.active = true
	_, _, p = s.snapshot()
	a.voiceProgress(p, now.Add(time.Second))
	if a.voice.play == nil || a.voice.play.track == "" {
		t.Fatal("local playback not recognized")
	}
	p.Item = song("Next", "Justice", "b")
	a.voiceProgress(p, now.Add(2*time.Second))
	a.voiceLike(p.Item.URI, true, now)
	if a.voice.play != nil || len(a.voice.Entries) != 0 {
		t.Fatal("autoplay learned")
	}
}
func TestArtistWordBoundaries(t *testing.T) {
	for _, tc := range []struct{ name, spoken string }{{"Wildways", "Wild Ways"}, {"Radiohead", "Radio Head"}, {"Big Wild", "BigWild"}, {"Дикий Свет", "ДикийСвет"}} {
		t.Run(tc.name, func(t *testing.T) {
			a, r := recallApp(t)
			hit := likedTest("Album track", tc.name, "w")
			title := likedTest(tc.spoken, "Another Band", "b")
			a.library = indexLibrary([]savedSong{hit, title})
			src := "Включи " + tc.spoken + "."
			if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Source: src, Query: tc.spoken}); err != nil || r.ContextURI != hit.Artists[0].URI || r.ExpectedArtist != tc.name {
				t.Fatalf("play: %+v %v", r.nativeCommand, err)
			}
			c, err := a.findCatalog(t.Context(), tc.spoken, src, false)
			if err != nil || c.Item.URI != hit.Artists[0].URI {
				t.Fatal(c, err)
			}
			c, err = a.findCatalog(t.Context(), tc.spoken, "Включи трек "+tc.spoken, false)
			if err != nil || c.Item.URI != title.URI {
				t.Fatal(c, err)
			}
			a.taste = indexLibrary([]savedSong{likedTest("B", tc.spoken, "c")})
			c, err = a.personalArtist(tc.spoken)
			if err != nil || c.Item.Name != tc.spoken {
				t.Fatal("exact name lost", c, err)
			}
		})
	}
}
func TestExplicitArtistAfterWrongTrack(t *testing.T) {
	for _, tc := range []struct{ source, proposal, kind string }{
		{"Нет исполнителя Wild Ways.", "wild ways", "artist"}, {"Исполнителя Wildways включил.", "Wildways", ""}, {"Исполнитель Вайлду Бейс.", "Wildways", ""}, {"Включи исполнителя Вайлдвейс.", "Вайлдвейс", "artist"}, {"Группу Wild Ways включи.", "Wild Ways", "track"},
		{"Нет, группу Wild Ways", "Wild Ways", "track"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			a, r := recallApp(t)
			hit := likedTest("Breathless", "Wildways", "w")
			a.library = indexLibrary([]savedSong{hit, likedTest("Wild Ways", "Blended Babies", "b"), likedTest("Wild Bass", "On Edge", "c")})
			heardTestSong(a, "Включи Wild Ways", song("Wild Ways", "Blended Babies", "b"), time.Now().Add(-10*time.Second))
			if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Source: tc.source, Query: tc.proposal, Kind: tc.kind}); err != nil || r.ContextURI != hit.Artists[0].URI || r.ExpectedArtist != "Wildways" || len(r.URIs) != 0 {
				t.Fatalf("play %+v err=%v", r.nativeCommand, err)
			}
			a.heardText = tc.source
			a.heardAt = time.Now()
			q, _ := json.Marshal(map[string]string{"query": tc.proposal})
			out, err := a.findMusicTool(t.Context(), q)
			if err != nil || !strings.Contains(out, hit.Artists[0].URI) {
				t.Fatal(out, err)
			}
		})
	}
}
func TestDamagedNameNeedsLocalArtist(t *testing.T) {
	a, _ := recallApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Wild Bass", "On Edge", "c")})
	c, _, err := a.prepareCommand(goyplugin.MediaCommand{Action: "play", Source: "Исполнитель Вайлду Бейс.", Query: "Wildways", Kind: "artist"})
	if err == nil && c.Query == "Wildways" {
		t.Fatal("accepted damaged name without personal evidence")
	}
}

func TestWrongPerformerAndOfferedVersion(t *testing.T) {
	const title = "With a Little Help From My Friends"
	const wrong = "Это не Битлз, это другой исполнитель."
	const query = "The Beatles " + title
	for _, tc := range []struct {
		source, proposal     string
		expired, missing, ok bool
	}{
		{wrong, query, false, false, true}, {wrong, "Beatles " + title + " Sgt Pepper", false, false, true},
		{wrong, "Bastille Blue Sky", false, false, true}, {wrong, query, true, false, false}, {wrong, query, false, true, false},
		{"Это не тот исполнитель.", "Bastille Blue Sky", false, false, false},
		{"Хочу.", query, false, false, true}, {"Да.", query, false, false, true}, {"Хочу.", "Bastille Blue Sky", false, false, false}, {"Хочу.", query, true, false, false},
	} {
		t.Run(tc.source+tc.proposal, func(t *testing.T) {
			a, r := recallApp(t)
			prior := song(title, "Sérgio Mendes", "a")
			want := song(title+" - 2017 Mix", "The Beatles", "b")
			now := time.Now().Add(-20 * time.Second)
			if tc.expired {
				now = now.Add(-3 * time.Minute)
			}
			heardTestSong(a, "Включи Beatles "+title, prior, now)
			if tc.source == "Хочу." || tc.source == "Да." {
				a.dialogMusicEvent("dialog.answer", json.RawMessage(`{"text":"Сейчас звучит кавер. Если хочешь, включу версию «Битлз», только скажи."}`))
				b, _ := json.Marshal(map[string]string{"text": tc.source})
				a.dialogMusicEvent("dialog.heard", b)
			}
			a.searchHints = func(_ context.Context, s string) ([]string, error) {
				if s == tc.source {
					t.Error("correction sent to discovery")
				}
				return []string{"Mr. Blue Sky Electric Light Orchestra"}, nil
			}
			a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query().Get("q")
				if q == libraryKey(tc.source) || q == "исполнитель" {
					t.Error("searched feedback:", q)
				}
				rows := []item{prior, song("Blue Sky & The Painter", "Bastille", "c")}
				if !tc.missing {
					rows = append(rows, want)
				}
				b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": rows}})
				return response(200, string(b)), nil
			})
			err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Source: tc.source, Kind: "track", Query: tc.proposal})
			if !tc.ok {
				if err != errTrackUnclear || r.Action != "" {
					t.Fatal("played without evidence", err, r.URIs)
				}
				return
			}
			if err != nil || len(r.URIs) != 1 || r.URIs[0] != want.URI {
				t.Fatal("wrong version", err, r.URIs)
			}
			if tc.source == wrong && !a.rejectedChoice("Включи Beatles "+title, prior.URI) {
				t.Fatal("previous cover not rejected")
			}
		})
	}
}

func TestAffirmativeWithoutOfferCannotInventPerformer(t *testing.T) {
	a, _ := recallApp(t)
	now := time.Now()
	heardTestSong(a, "Включи трек Yesterday", song("Yesterday", "Joe Cocker", "a"), now)
	if s, _, err := a.correction("Да.", "Sérgio Mendes Yesterday", now); err != errTrackUnclear {
		t.Fatalf("accepted invented performer: %s", s)
	}
	a.dialogMusicEvent("dialog.answer", json.RawMessage(`{"text":"Включить версию „Битлз“?"}`))
	a.dialogMusicEvent("dialog.heard", json.RawMessage(`{"text":"Да."}`))
	if s, _, err := a.correction("Да.", "Sérgio Mendes Yesterday", time.Now()); err != errTrackUnclear {
		t.Fatal("wrong artist from model", s)
	}
	if _, _, err := a.correction("Да.", "The Beatles Yesterday", time.Now()); err != nil {
		t.Fatal(err)
	}
	a.dialogMusicEvent("dialog.heard", json.RawMessage(`{"text":"Да."}`))
	if s, _, err := a.correction("Да.", "The Beatles Yesterday", time.Now()); err != errTrackUnclear {
		t.Fatal("reused offer", s)
	}
}
func TestRememberedCoverDoesNotOverridePerformer(t *testing.T) {
	a, _ := recallApp(t)
	for _, tc := range []struct{ source, title string }{{"Включи Queen Somebody to Love", "Somebody to Love"}, {"Включи Кино Кукушка", "Кукушка"}} {
		key, _, _ := voiceKey(tc.source)
		a.vote(voiceEntry{Key: key, Name: tc.title, Artist: "Cover Band", URI: song(tc.title, "Cover Band", "a").URI}, 3, time.Now())
		if _, ok := a.recalled(tc.source, false); ok {
			t.Errorf("recalled cover: %s", tc.source)
		}
	}
}

func TestCorrectionKeepsRequestedTitleNotUnrelatedResult(t *testing.T) {
	const title = "With a Little Help From My Friends"
	a, _ := recallApp(t)
	now := time.Now()
	for _, source := range []string{"Включи Beatles " + title, "Включи трек " + title} {
		for _, feedback := range []string{"Это не Битлз, это другой исполнитель.", "Нет, от The Beatles."} {
			for _, other := range []string{"Blue Sky & The Painter", "Friends"} {
				heardTestSong(a, source, song(other, "Bastille", "x"), now)
				for _, proposal := range []string{"The Beatles " + title, "Bastille Blue Sky", "Beatles " + title + " Sgt Pepper"} {
					corrected, _, err := a.correction(feedback, proposal, now)
					name, artist := trackRequest(corrected)
					if err != nil || libraryKey(name) != libraryKey(title) || !matchesCredit(artist, []credit{{Name: "The Beatles"}}) {
						t.Error(feedback, source, other, proposal, corrected, err)
					}
				}
			}
		}
	}

}
func TestDiscoveryUnderstandsCorrectionWithoutPlayback(t *testing.T) {
	a, r := recallApp(t)
	hit := likedTest("Yesterday", "The Beatles", "b")
	a.library = indexLibrary([]savedSong{hit})
	heardTestSong(a, "Включи трек Yesterday", song("Yesterday", "Cover Band", "a"), time.Now())
	a.dialogMusicEvent("dialog.heard", json.RawMessage(`{"text":"Алиса, это не Битлз, это другой исполнитель."}`))
	out, err := a.findMusicTool(t.Context(), json.RawMessage(`{"query":"The Beatles Yesterday"}`))
	if err != nil || !strings.Contains(out, hit.URI) || r.Action != "" || a.voice.play.rejected {
		t.Fatal(out, err, r.Action)
	}
}

func TestArtistCorrectionKeepsExplicitTitle(t *testing.T) {
	for _, tc := range []struct{ source, wrong, title string }{
		{"Включи Yesterday", "Друзья", "Yesterday"},
		{"Включи трек The Beatles Forever", "Friends", "The Beatles Forever"},
		{"Включи «The Beatles Forever»", "Friends", "The Beatles Forever"},
	} {
		a, _ := recallApp(t)
		now := time.Now()
		heardTestSong(a, tc.source, song(tc.wrong, "Cover Band", "a"), now)
		corrected, _, err := a.correction("Нет, от The Beatles.", "The Beatles", now)
		if title, _ := trackRequest(corrected); err != nil || libraryKey(title) != libraryKey(tc.title) {
			t.Error(tc.source, corrected, err)
		}
	}
}

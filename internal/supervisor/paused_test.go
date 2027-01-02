package supervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Apollogeddon/supervisarr/internal/config"
)

// forgets has the app know nothing of a release until it's searched for again, and counts how often it's asked for one.
func forgets(t *testing.T, l *living) (grabs *int) {
	t.Helper()
	w := &wrong{how: unheard, at: 1, only: "POST /api/v3/release"}
	l.through(t, w)
	grabs = new(int)
	w.see = func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v3/release" {
			*grabs++
		}
		if w.count = 0; r.Method == http.MethodGet && r.URL.Path == "/api/v3/release" {
			w.at = -1
		}
	}
	w.on = true
	return grabs
}

// An indexer that an app has switched off for a while is left out of a search, which says nothing of it.

func TestSearchesAgainSoonWhenAnIndexerWasOff(t *testing.T) {
	t.Parallel()
	r := &fakeArr{titles: []obj{movie(1, nil)}, off: "Two"}
	s := &fakeArr{titles: []obj{series(1, nil)}, episodes: []obj{episode(1, nil)}, off: "Two"}
	h := newHarness(t, r, s, []string{"m1", "s1"}, nil)
	h.pass(t)
	r.off, s.off = "", ""
	r.single = map[string][]obj{"movie": {release("a", 50)}}
	s.single = map[string][]obj{"1": {release("e1", 50, 1)}}
	h.clock = h.clock.Add(retryFailed)
	h.pass(t)
	equal(t, "movie grabs", r.grabs, []string{"a"})
	equal(t, "episode grabs", s.grabs, []string{"e1"})
}

func TestOffersAgainWhatAnIndexerThatWasOffHas(t *testing.T) {
	t.Parallel()
	l := newLiving(t, true, true, map[int]string{0: "old"})
	l.off = "Two"
	l.single = map[string][]obj{"movie": {release("other", 50)}}
	if o := offered(t, l.Supervisor, kindFilm, "", 0); o.Paused == nil || o.Paused.Back || !o.Paused.Until.IsZero() || !slices.Equal(o.Paused.Names, []string{"Two"}) {
		t.Errorf("whilst it's off: %+v", o.Paused)
	}
	l.off = ""
	l.clock = l.clock.Add(pausedFor / 2)
	s := l.Supervisor
	s.pausedLock.Lock()
	clear(s.paused)
	s.pausedLock.Unlock()
	l.single = map[string][]obj{"movie": {release("other", 50), release("better", 90)}}
	if o := offered(t, l.Supervisor, kindFilm, "", 0); o.Paused == nil || o.Paused.Back || !o.Paused.Until.Equal(l.clock.Add(pausedFor)) {
		t.Errorf("right after the search: %+v", o.Paused)
	}
	l.clock = l.clock.Add(pausedFor)
	if o := offered(t, l.Supervisor, kindFilm, "", 0); len(o.Choices)+len(o.TurnedDown) != 2 {
		t.Errorf("offers %v and %v", ids(o.Choices), ids(o.TurnedDown))
	}
}

func TestWaitsForTheIndexerOfAForgottenRelease(t *testing.T) {
	t.Parallel()
	l := newLiving(t, true, true, map[int]string{0: "old"})
	l.names["new"] = obj{"title": "new", "movie": obj{"id": 1}}
	l.off = "Two"
	l.single = map[string][]obj{"movie": {release("other", 5)}}
	l.sends("new", 1, []int{0}, "new/new.mkv")
	l.swapTo(t, partOf("new", 0))
	forgets(t, l)
	l.goOn(time.Minute)
	l.off = ""
	l.single = map[string][]obj{"movie": {with(release("new", 9), obj{"infoHash": "new"})}}
	l.goOn(30 * time.Minute)
	if got := l.from(t, 0); got != "new" {
		t.Errorf("it's from %q; told %q", got, l.told(t))
	}
}

func TestLeavesASearchUntilItsIndexerIsBack(t *testing.T) {
	t.Parallel()
	r := &fakeArr{titles: []obj{movie(1, nil)}, off: "Two"}
	h := newHarness(t, r, nil, []string{"m1"}, nil)
	for _, c := range []struct {
		after time.Duration
		off   string
		want  int
	}{{0, "Two", 1}, {time.Hour, "Two", 1}, {time.Hour, "One", 2}, {retryFailed, "", 3}, {time.Hour, "", 3}} {
		h.clock, r.off = h.clock.Add(c.after), c.off
		h.pass(t)
		if len(r.searches) != c.want {
			t.Fatalf("%s later, without %q: %d searches, want %d", c.after, c.off, len(r.searches), c.want)
		}
	}
}

// checks counts how often an app was to look at itself.
func (f *fakeArr) checks() int {
	return len(slices.DeleteFunc(slices.Clone(f.bodies), func(b obj) bool { return b["name"] != "CheckHealth" }))
}

// An app goes on saying that an indexer is paused until it looks at itself again, which has it ask its own website.
func TestHasAnAppLookAgainNowAndThen(t *testing.T) {
	t.Parallel()
	r := &fakeArr{titles: []obj{movie(1, obj{"hasFile": true})}}
	h := newHarness(t, r, nil, nil, nil)
	for i, c := range []struct {
		after      time.Duration
		off, stale string
		unable     bool
		checks     int
		says       []string
	}{
		{0, "", "", false, 0, nil},
		{time.Minute, "", "Two", false, 1, nil},
		{time.Minute, "", "", false, 1, nil},
		{time.Minute, "Two", "", false, 2, []string{"Two"}},
		{time.Minute, "Two", "", false, 2, []string{"Two"}},
		{confirmEvery, "Two", "", false, 3, []string{"Two"}},
		{confirmEvery, "", "Two", true, 4, []string{"Two"}}, // and there is no Prowlarr to say otherwise
	} {
		h.clock, r.off, r.stale, r.unable = h.clock.Add(c.after), c.off, c.stale, c.unable
		got, err := h.readPaused(t.Context(), kindFilm)
		if err != nil || !slices.Equal(got, c.says) || r.checks() != c.checks {
			t.Errorf("%d: says %v, want %v, and looked %d times, want %d, %v", i, got, c.says, r.checks(), c.checks, err)
		}
	}
	dry := &fakeArr{titles: []obj{movie(1, nil)}, off: "Two"}
	newHarness(t, dry, nil, []string{"m1"}, func(c *config.Config) { c.DryRun = true }).pass(t)
	equal(t, "writes of a dry run", dry.writes, nil)
}

// prowlarrPausing is a Prowlarr that has paused Two until some time, or nothing.
func prowlarrPausing(t *testing.T, until *time.Time) func(*config.Config) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := []obj{{"id": 4, "name": "Two"}}
		if strings.HasSuffix(r.URL.Path, "/indexerstatus") {
			if out = []obj{}; !until.IsZero() {
				out = []obj{{"indexerId": 4, "disabledTill": until}}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return func(c *config.Config) { c.Prowlarr.URL, c.Prowlarr.APIKey = srv.URL, "key" }
}

func TestBelievesProwlarrOverAnAppThatCannotLookAgain(t *testing.T) {
	t.Parallel()
	const two = "Two (Prowlarr)"
	until := testNow.Add(5 * time.Minute)
	r := &fakeArr{titles: []obj{movie(1, obj{"hasFile": true})}, indexers: []obj{searchable(two), searchable("Own")}, stale: two, unable: true}
	h := newHarness(t, r, nil, nil, prowlarrPausing(t, &until))
	paused := func(want ...string) {
		t.Helper()
		if got, err := h.readPaused(t.Context(), kindFilm); err != nil || !slices.Equal(got, want) {
			t.Errorf("says %v, want %v, %v", got, want, err)
		}
	}
	paused(two)
	if r.checks() != 0 {
		t.Error("had it look again whilst Prowlarr says the same")
	}
	until = time.Time{}
	h.clock = h.clock.Add(6 * time.Minute)
	paused()
	h.clock = h.clock.Add(time.Minute)
	paused()
	if r.checks() != 1 {
		t.Errorf("had it look again %d times", r.checks())
	}
	if p := h.PausedStill(t.Context(), kindFilm, []string{two}); !p.Back {
		t.Errorf("the dialog says %+v", p)
	}
	r.stale = "Own" // which Prowlarr knows nothing of
	h.clock = h.clock.Add(time.Minute)
	paused("Own")
	// It looked, and it still is: the app has failures of its own.
	r.stale, r.off, r.unable = "", two, false
	h.clock = h.clock.Add(confirmEvery)
	paused(two)
}

// Prowlarr says which it has paused before the app knows.
func TestKnowsWhatProwlarrHasPaused(t *testing.T) {
	t.Parallel()
	until := testNow.Add(20 * time.Minute)
	prowlarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/indexerstatus"):
			_ = json.NewEncoder(w).Encode([]obj{{"indexerId": 4, "disabledTill": until}, {"indexerId": 5, "disabledTill": nil}, {"indexerId": 6, "disabledTill": until}})
		default:
			_ = json.NewEncoder(w).Encode([]obj{{"id": 4, "name": "Two"}, {"id": 5, "name": "One"}, {"id": 6, "name": "Three"}})
		}
	}))
	defer prowlarr.Close()
	r := &fakeArr{titles: []obj{movie(1, nil)}}
	h := newHarness(t, r, nil, []string{"m1"}, func(c *config.Config) {
		c.Prowlarr.URL, c.Prowlarr.APIKey = prowlarr.URL, "key"
	})
	got, err := h.readPaused(t.Context(), kindFilm)
	if err != nil || !slices.Equal(got, []string{"Two"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if p := h.PausedStill(t.Context(), kindFilm, []string{"Two"}); p.Back || !p.Until.Equal(until) {
		t.Errorf("one that Prowlarr has the time of: %+v", p)
	}
	if p := h.PausedStill(t.Context(), kindFilm, []string{"One"}); !p.Back || !slices.Equal(p.Names, []string{"One"}) {
		t.Errorf("one that is back: %+v", p)
	}
	if p := h.PausedStill(t.Context(), kindFilm, []string{"One", "Two"}); p.Back || !slices.Equal(p.Names, []string{"Two"}) {
		t.Errorf("one of two is back: %+v", p)
	}
	h.pass(t)
	for _, c := range []struct {
		after time.Duration
		want  int
	}{{retryFailed, 1}, {6 * time.Minute, 2}, {time.Hour, 2}} {
		h.clock = h.clock.Add(c.after)
		if h.pass(t); len(r.searches) != c.want {
			t.Fatalf("%s later: %d searches, want %d", c.after, len(r.searches), c.want)
		}
	}
	prowlarr.Close()
	h.clock, r.off = h.clock.Add(time.Hour), "One"
	if got, err := h.readPaused(t.Context(), kindFilm); err != nil || !slices.Equal(got, []string{"One"}) {
		t.Errorf("without Prowlarr: %v, %v", got, err)
	}
}

func TestLooksForASeasonAgainOnceAnIndexerIsBack(t *testing.T) {
	t.Parallel()
	h, f := aLongShow(t, nil, nil)
	f.off = "Two"
	for range 2 {
		if err := h.finds(t, 2); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.searches) != 1 || h.noted(t) != "find 2; " {
		t.Fatalf("searched %v, and is to look for %q", f.searches, h.noted(t))
	}
	f.off, f.season = "", []obj{seasonPack("late", 10, 90, 21, 22)}
	h.clock = h.clock.Add(retryFailed)
	if err := h.finds(t); err != nil {
		t.Fatal(err)
	}
	equal(t, "grabs", f.grabs, []string{"late"})
	if left := h.noted(t); left != "" {
		t.Errorf("still to look for %q", left)
	}
}

func TestLooksForASwapAgainOnceAnIndexerIsBack(t *testing.T) {
	t.Parallel()
	l := newLiving(t, true, true, map[int]string{0: "old"})
	l.off = "Two"
	offered(t, l.Supervisor, kindFilm, "", 0)
	if err := l.KeepLooking(serverWide(t.Context()), kindFilm, 1, Picked{}); err != nil {
		t.Fatal(err)
	}
	key := l.key(serverWide(t.Context()), "swap/"+kindFilm, 1)
	l.clock = l.clock.Add(retryAfter)
	if err := l.lookForSwaps(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p, ok := l.waitsFor(t.Context(), key); !ok || !slices.Equal(p.without, []string{"Two"}) {
		t.Fatalf("waits for %v", p)
	}
	l.off = ""
	l.clock = l.clock.Add(retryFailed)
	before := len(l.searches)
	if err := l.lookForSwaps(t.Context()); err != nil || len(l.searches) != before+1 {
		t.Errorf("%v, searched %v", err, l.searches)
	}
}

// The search in the dialog is the one that went without, so the first after it is for that indexer too.
func TestLooksForASwapAsSoonAsTheIndexerOfTheDialogIsBack(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ open, restart bool }{
		"after the dialog":              {open: true},
		"after a restart":               {},
		"with a restart while it waits": {open: true, restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLiving(t, true, true, map[int]string{0: "old"})
			l.off = "Two"
			if c.open {
				offered(t, l.Supervisor, kindFilm, "", 0)
			}
			if err := l.KeepLooking(serverWide(t.Context()), kindFilm, 1, Picked{}); err != nil {
				t.Fatal(err)
			}
			if c.restart {
				l.restarts()
			}
			before := len(l.searches)
			for _, c := range []struct {
				after time.Duration
				off   string
				want  int
			}{{retryFailed, "Two", 0}, {time.Minute, "", 1}, {time.Hour, "", 1}} {
				l.clock, l.off = l.clock.Add(c.after), c.off
				if err := l.lookForSwaps(t.Context()); err != nil || len(l.searches)-before != c.want {
					t.Fatalf("%s later, without %q: %d searches, want %d, %v", c.after, c.off, len(l.searches)-before, c.want, err)
				}
			}
		})
	}
}

func TestLooksForAnotherDownloadAsSoonAsTheIndexerIsBack(t *testing.T) {
	t.Parallel()
	h, f := aStuckShow(t)
	f.off = "Two"
	f.season = []obj{with(pack("A.Pack", 90, 21, 22), obj{"infoHash": "ab"})}
	if err := h.KeepFixing(t.Context(), kindShow, "AB", Picked{}); err != nil {
		t.Fatal(err)
	}
	f.off = ""
	f.season = append(f.season, with(pack("better", 50, 21, 22), obj{"infoHash": "cd"}))
	h.clock = h.clock.Add(retryFailed)
	if h.pass(t); !slices.Equal(f.grabs, []string{"better"}) {
		t.Errorf("grabbed %v", f.grabs)
	}
}

// The pause is over, but the app goes on saying otherwise and can't look again.
func TestASwapGoesOnPastAnOldMessage(t *testing.T) {
	t.Parallel()
	const two = "Two (Prowlarr)"
	l := newLiving(t, true, true, map[int]string{0: "old"})
	until := l.clock.Add(5 * time.Minute)
	prowlarrPausing(t, &until)(&l.cfg) // which forgets makes a supervisor by
	l.indexers, l.stale, l.unable = []obj{searchable(two)}, two, true
	l.names["new"] = obj{"title": "new", "movie": obj{"id": 1}}
	l.sends("new", 1, []int{0}, "new/new.mkv")
	part := partOf("new", 0)
	part.Release.Indexer = two
	l.swapTo(t, part)
	forgets(t, l)
	l.goOn(4 * time.Minute)
	if len(l.searches) > 0 {
		t.Fatalf("searched %v whilst it's paused", l.searches)
	}
	until = time.Time{}
	l.single = map[string][]obj{"movie": {with(release("new", 9), obj{"infoHash": "new"})}}
	l.goOn(10 * time.Minute)
	if got := l.from(t, 0); got != "new" {
		t.Errorf("it's from %q; told %q", got, l.told(t))
	}
}

func TestSaysWhatALookForASwapWaitsFor(t *testing.T) {
	t.Parallel()
	until := testNow.Add(time.Hour)
	l := newLiving(t, true, true, map[int]string{0: "old"})
	l.clock, l.indexers = testNow, []obj{searchable("Two (Prowlarr)")}
	prowlarrPausing(t, &until)(&l.cfg)
	l.restarts()
	if err := l.KeepLooking(serverWide(t.Context()), kindFilm, 1, Picked{}); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		after  time.Duration
		until  time.Time
		next   time.Duration // after the search
		paused []string
	}{
		{0, until, retryAfter, []string{"Two"}},
		{2 * time.Minute, testNow.Add(retryAfter + time.Hour), retryAfter, nil}, // it looks without it before then
		{2 * time.Minute, time.Time{}, retryFailed, nil},
	} {
		l.clock, until = l.clock.Add(c.after), c.until
		got, err := l.swapState(serverWide(t.Context()), kindFilm, 1)
		if err != nil || got == nil || !got.Next.Equal(testNow.Add(c.next)) || !slices.Equal(got.Paused, c.paused) {
			t.Errorf("%d: %+v, %v", i, got, err)
		}
	}
}

// Its website can take as long as it likes to answer the app.
func TestAPageDoesNotWaitForAnAppToLookAgain(t *testing.T) {
	t.Parallel()
	r := &fakeArr{titles: []obj{movie(1, obj{"hasFile": true})}, stale: "Two", looking: new(atomic.Bool)}
	r.looking.Store(true)
	h := newHarness(t, r, nil, nil, nil)
	began := time.Now()
	for range 2 {
		if p := h.PausedStill(t.Context(), kindFilm, []string{"Two"}); p.Back {
			t.Errorf("says %+v before the app has looked", p)
		}
	}
	if took := time.Since(began); took > pageWait+3*time.Second {
		t.Errorf("took %s", took)
	}
	r.looking.Store(false)
	for range 100 {
		if h.PausedStill(t.Context(), kindFilm, []string{"Two"}).Back {
			equal(t, "checks", r.writes, []string{"POST command"})
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("goes on saying that it's paused")
}

func TestReadsAgainOnceAPauseIsOver(t *testing.T) {
	t.Parallel()
	until := testNow.Add(10 * time.Second)
	r := &fakeArr{titles: []obj{movie(1, obj{"hasFile": true})}}
	h := newHarness(t, r, nil, nil, prowlarrPausing(t, &until))
	h.clock = testNow
	if p := h.PausedStill(t.Context(), kindFilm, []string{"Two"}); p.Back {
		t.Errorf("says %+v", p)
	}
	h.clock = h.clock.Add(11 * time.Second) // less than what was read holds for
	if p := h.PausedStill(t.Context(), kindFilm, []string{"Two"}); !p.Back {
		t.Errorf("says %+v once it's over", p)
	}
}

// Asking the others over and over doesn't bring the release back.
func TestDoesNotSearchForAReleaseWhilstItsIndexerIsPaused(t *testing.T) {
	t.Parallel()
	l := newLiving(t, true, true, map[int]string{0: "old"})
	l.off = "Two"
	part := partOf("new", 0)
	part.Release.Indexer = "Two"
	l.swapTo(t, part)
	grabs := forgets(t, l)
	l.goOn(2 * time.Hour)
	if *grabs != 1 {
		t.Errorf("asked %d times for a release that the app has forgotten", *grabs)
	}
	if len(l.searches) > 0 || strings.Contains(strings.Join(l.told(t), "\n"), "not swap") {
		t.Errorf("searched %v, told %q", l.searches, l.told(t))
	}
}

func TestWarnsOfTheSameTroubleNowAndThen(t *testing.T) {
	t.Parallel()
	h := newHarness(t, &fakeArr{}, nil, nil, nil)
	var out bytes.Buffer
	h.log = slog.New(slog.NewTextHandler(&out, nil))
	for range 50 {
		h.warnEvery("down", "a", "err", errors.New("refused"))
	}
	h.warnEvery("down", "b")
	h.clock = h.clock.Add(warnAgain)
	h.warnEvery("down", "a")
	if n := strings.Count(out.String(), "msg=down"); n != 3 {
		t.Errorf("warned %d times, want 3", n)
	}
}

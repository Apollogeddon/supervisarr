package supervisor

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Apollogeddon/supervisarr/internal/arr"
)

const (
	// pausedFor is how long what was last read of the paused indexers holds, as a whole season asks for each episode.
	pausedFor = time.Minute
	// warnAgain is the least time between two warnings about the same thing, as some is tried every few seconds.
	warnAgain = 10 * time.Minute
	// confirmEvery is how often an app is to look again at an indexer that it says is paused. That has it ask its own website.
	confirmEvery = 15 * time.Minute
	// pageWait is how long a page waits for that, which goes on without it.
	pageWait = time.Second
)

// pausedSet is the indexers that an app was going without at some time.
type pausedSet struct {
	at    time.Time
	names []string
	until map[string]time.Time // of those that Prowlarr says it of
	err   error
}

// partly is a search that came to nothing without some indexers.
type partly struct {
	kind    string
	without []string
}

// confirmed is when an app last looked again at what it says of these indexers, and whether it couldn't.
type confirmed struct {
	at     time.Time
	names  []string
	failed bool
}

// readPaused returns the indexers that a search for a kind of title goes without, which the app's answer doesn't say.
func (s *Supervisor) readPaused(ctx context.Context, kind string) ([]string, error) {
	return s.readPausedIn(ctx, kind, time.Minute) // longer than an app gets
}

// readPausedIn is readPaused, which waits so long at most for an app to look again.
func (s *Supervisor) readPausedIn(ctx context.Context, kind string, wait time.Duration) ([]string, error) {
	app := s.apps()[kind]
	if app == nil {
		return nil, nil
	}
	off, until, answered, err := s.readOff(ctx, app)
	if err == nil {
		// Prowlarr knows nothing of these, and the app may go on saying it for hours after it's over.
		old := slices.DeleteFunc(slices.Clone(off), func(name string) bool { _, ok := until[name]; return ok })
		looked, failed := s.confirm(ctx, kind, app, old, wait)
		if looked {
			off, until, answered, err = s.readOff(ctx, app)
		}
		if failed && answered {
			off = slices.DeleteFunc(off, func(name string) bool {
				return slices.Contains(old, name) && strings.HasSuffix(name, arr.FromProwlarr)
			})
		}
	}
	s.pausedLock.Lock()
	defer s.pausedLock.Unlock()
	s.paused[kind] = pausedSet{s.now(), off, until, err}
	return off, err
}

// confirm has an app look again at the indexers that it says are paused, now and then. failed means that it couldn't, so
// that what it says may be out of date. Neither is so when it takes longer than wait, and what was read then counts only
// until it's done.
func (s *Supervisor) confirm(ctx context.Context, kind string, app *arr.Client, names []string, wait time.Duration) (looked, failed bool) {
	if s.dry(ctx) {
		return false, false
	}
	s.pausedLock.Lock()
	last := s.confirmed[kind]
	again := len(names) > 0 && (!slices.Equal(last.names, names) || s.now().Sub(last.at) >= confirmEvery)
	now := confirmed{at: s.now(), names: names}
	if again || len(names) == 0 {
		s.confirmed[kind] = now
	}
	s.pausedLock.Unlock()
	if !again {
		return false, last.failed && len(names) > 0
	}
	done := make(chan bool, 1)
	go func() {
		err := app.Recheck(context.WithoutCancel(serverWide(ctx)))
		if err != nil {
			s.log.Debug("could not have an app check itself", "err", err)
		}
		s.pausedLock.Lock()
		defer s.pausedLock.Unlock()
		if now.failed = err != nil; now.failed {
			s.confirmed[kind] = now
		}
		delete(s.paused, kind)
		done <- err == nil
	}()
	select {
	case ok := <-done:
		return ok, !ok
	case <-time.After(wait):
		return false, false
	}
}

// readOff returns what the app and Prowlarr say is paused, and whether Prowlarr answered.
func (s *Supervisor) readOff(ctx context.Context, app *arr.Client) (off []string, until map[string]time.Time, answered bool, err error) {
	off, err = app.Off(ctx)
	if err == nil && s.prowlarr != nil {
		off, until, answered, err = s.addPaused(ctx, app, off)
	}
	slices.Sort(off)
	return off, until, answered, err
}

// addPaused adds those that Prowlarr answers nothing for, which an app finds out by asking and only says later.
func (s *Supervisor) addPaused(ctx context.Context, app *arr.Client, off []string) (all []string, until map[string]time.Time, answered bool, err error) {
	paused, err := s.prowlarr.Paused(ctx)
	if err != nil {
		s.log.Debug("could not ask Prowlarr what it has paused", "err", err)
		return off, nil, false, nil // the app's own word is still worth having
	}
	if len(paused) == 0 {
		return off, nil, true, nil
	}
	indexers, err := app.Indexers(ctx)
	if err != nil {
		return off, nil, true, err
	}
	until = map[string]time.Time{}
	for _, i := range indexers {
		at := paused[ownName(i.Name)]
		if !i.CanSearch() || !at.After(s.now()) {
			continue
		}
		if until[i.Name] = at; !slices.Contains(off, i.Name) {
			off = append(off, i.Name)
		}
	}
	return off, until, true, nil
}

// ownName is what an indexer is called in Prowlarr, which adds its own name to those that it puts in an app.
func ownName(name string) string { return strings.TrimSuffix(name, arr.FromProwlarr) }

// Paused is the indexers that a search went without.
type Paused struct {
	Without []string // as the app calls them
	Names   []string // those that it's about, for the user
	// Back is whether all of them are in use again. Until is when that is about to be, or zero when nobody knows.
	Back  bool
	Until time.Time
}

// PausedStill returns how it is now with the indexers that a search went without. It searches nothing.
func (s *Supervisor) PausedStill(ctx context.Context, kind string, without []string) Paused {
	out := Paused{Without: without}
	off, err := s.latelyIn(ctx, kind, pageWait)
	s.pausedLock.Lock()
	until := s.paused[kind].until
	s.pausedLock.Unlock()
	still := slices.DeleteFunc(slices.Clone(without), func(name string) bool { return err == nil && !slices.Contains(off, name) })
	about := still
	if out.Back = len(still) == 0; out.Back {
		about = without
	}
	known := true
	for _, name := range about {
		out.Names = append(out.Names, ownName(name))
		at, ok := until[name]
		if known = known && ok; at.After(out.Until) {
			out.Until = at
		}
	}
	if !known {
		out.Until = time.Time{}
	}
	return out
}

// lately is readPaused for what asks often.
func (s *Supervisor) lately(ctx context.Context, kind string) ([]string, error) {
	return s.latelyIn(ctx, kind, time.Minute)
}

func (s *Supervisor) latelyIn(ctx context.Context, kind string, wait time.Duration) ([]string, error) {
	s.pausedLock.Lock()
	last, ok := s.paused[kind]
	s.pausedLock.Unlock()
	for _, at := range last.until {
		ok = ok && at.After(s.now()) // or that one is over since
	}
	if ok && s.now().Sub(last.at) < pausedFor {
		return last.names, last.err
	}
	return s.readPausedIn(ctx, kind, wait)
}

// back reports whether every indexer that a search went without is in use again.
func (s *Supervisor) back(ctx context.Context, kind string, without []string) bool {
	off, err := s.lately(ctx, kind)
	return err == nil && !slices.ContainsFunc(without, func(name string) bool { return slices.Contains(off, name) })
}

// noteWithout remembers that a search came to nothing without some indexers, so that it's due once they are back. It
// still saves when ctx is done, as the search would otherwise wait as long as any other.
func (s *Supervisor) noteWithout(ctx context.Context, key, kind string, without []string) {
	if err := s.store.SetWithout(context.WithoutCancel(ctx), key, kind, without, s.now()); err != nil {
		s.log.Error("could not save what a search went without", "search", key, "err", err)
	}
}

// waitsFor returns the indexers that a search is to be done again for.
func (s *Supervisor) waitsFor(ctx context.Context, key string) (p partly, ok bool) {
	kind, without, err := s.store.Without(ctx, key)
	if err != nil {
		s.log.Debug("could not read what a search went without", "search", key, "err", err)
		return partly{}, false
	}
	return partly{kind, without}, len(without) > 0
}

// warnEvery is a warning about something that is tried again and again. what tells it from others with the same message.
func (s *Supervisor) warnEvery(msg, what string, args ...any) {
	key := msg + "\n" + what
	s.mu.Lock()
	last, told := s.warned[key]
	again := !told || s.now().Sub(last) >= warnAgain
	if again {
		s.warned[key] = s.now()
	}
	s.mu.Unlock()
	if again {
		s.log.Warn(msg, args...)
	}
}

func union(a, b []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(slices.Concat(a, b))))
}

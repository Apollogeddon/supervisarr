package store

import (
	"slices"
	"testing"
	"time"
)

func TestWithout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := open(t, dir)
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, key := range []string{"old", "new"} {
		if err := s.SetWithout(t.Context(), key, "movie", []string{"One", "Two"}, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetWithout(t.Context(), "new", "series", []string{"Two"}, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	says := func(key, kind string, indexers ...string) {
		t.Helper()
		if k, i, err := s.Without(t.Context(), key); err != nil || k != kind || !slices.Equal(i, indexers) {
			t.Errorf("%s: %q %v, %v", key, k, i, err)
		}
	}
	says("old", "movie", "One", "Two")
	says("new", "series", "Two")
	if err := s.Prune(t.Context(), at.Add(time.Minute), at); err != nil {
		t.Fatal(err)
	}
	says("old", "")
	says("new", "series", "Two")
	if err := s.SetWithout(t.Context(), "new", "series", nil, at); err != nil {
		t.Fatal(err)
	}
	says("new", "")
}

package arr

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSaysWhetherAnAppLookedAgain(t *testing.T) {
	t.Parallel()
	for ends, ok := range map[string]bool{"completed": true, "failed": false, "aborted": false, "orphaned": false, "": true} {
		t.Run(ends, func(t *testing.T) {
			t.Parallel()
			asked := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					_, _ = fmt.Fprint(w, `{"id": 8}`)
					return
				}
				state := "started"
				if asked++; asked > 1 {
					state = ends
				}
				if state == "" { // it forgets old ones
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprintf(w, `{"status": %q}`, state)
			}))
			defer srv.Close()
			if err := NewRadarr(srv.URL, "key").Recheck(t.Context()); (err == nil) != ok || asked != 2 {
				t.Errorf("asked %d times, %v", asked, err)
			}
		})
	}
}

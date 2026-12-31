package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// The second build drops a lazy chunk that is still referenced by tabs on the first build.
func TestRolloutOverHTTP(t *testing.T) {
	var promoted atomic.Bool
	var handlers sync.WaitGroup
	defer handlers.Wait()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		switch r.URL.Path {
		case "/js/app.js":
			if promoted.Load() {
				fmt.Fprint(w, `import("./after-ABCD1234.js")`)
			} else {
				fmt.Fprint(w, `import("./before-01234567.js")`)
			}
		case "/js/before-01234567.js":
			if promoted.Load() {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, "export default 1")
		case "/js/after-ABCD1234.js":
			fmt.Fprint(w, "export default 2")
		default:
			http.NotFound(w, r)
		}
	})
	// Exercise HTTP serialization and parsing with no network access.
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			local, peer := net.Pipe()
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				defer peer.Close()
				request, err := http.ReadRequest(bufio.NewReader(peer))
				if err != nil {
					t.Error(err)
					return
				}
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, request)
				response := recorder.Result()
				response.Close = true
				// The client closes non-200 responses without reading their body.
				if err := response.Write(peer); err != nil && !(err == io.ErrClosedPipe && response.StatusCode == 404) {
					t.Error(err)
				}
			}()
			return local, nil
		},
	}
	serve := func(r *http.Request) (*http.Response, error) {
		req := r.Clone(r.Context())
		req.URL.Scheme = "http"
		return tr.RoundTrip(req)
	}
	snap := filepath.Join(t.TempDir(), "one.json")
	execute(t, serve, 0, "-site", "ui", "-save", snap)
	promoted.Store(true)
	execute(t, serve, 0, "-site", "ui")
	got := execute(t, serve, 1, "-site", "ui", "-before", snap)
	if !strings.Contains(got, "previous asset /js/before-01234567.js: HTTP 404") {
		t.Fatal(got)
	}
}

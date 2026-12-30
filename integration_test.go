package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
		case "/app.js":
			if promoted.Load() {
				fmt.Fprint(w, `import("./after-ABCD1234.js")`)
			} else {
				fmt.Fprint(w, `import("./before-01234567.js")`)
			}
		case "/before-01234567.js":
			if promoted.Load() {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, "export default 1")
		case "/after-ABCD1234.js":
			fmt.Fprint(w, "export default 2")
		default:
			http.NotFound(w, r)
		}
	})
	// Exercise HTTP serialization and parsing with no network access.
	client := &http.Client{Transport: &http.Transport{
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
	}}
	var c Config
	if err := decode("examples/xprmts.json", &c); err != nil {
		t.Fatal(err)
	}
	ui := c.Sites[2]
	ui.Paths = []string{"/app.js"}
	ui.Origin = "http://rollout.test"
	dir := t.TempDir()
	config := filepath.Join(dir, "release.json")
	snap := filepath.Join(dir, "one.json")
	data, err := json.Marshal(Config{Sites: []Site{ui}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, data, 0600); err != nil {
		t.Fatal(err)
	}
	check := func(want int, args ...string) string {
		t.Helper()
		var log bytes.Buffer
		got := run(context.Background(), append([]string{"-config", config}, args...), &log, &log, client)
		if got != want {
			t.Fatalf("exit %d, want %d: %s", got, want, log.String())
		}
		return log.String()
	}
	check(0, "-save", snap)
	promoted.Store(true)
	check(0)
	if got := check(1, "-before", snap); !strings.Contains(got, "previous asset /before-01234567.js: HTTP 404") {
		t.Fatal(got)
	}
}

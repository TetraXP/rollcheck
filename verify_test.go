package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type page struct{ kind, body string }

type web map[string]page

func (w web) serve(r *http.Request) (*http.Response, error) {
	p, ok := w[r.URL.Host+r.URL.RequestURI()]
	code := 200
	if !ok {
		code = 404
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {p.kind}}, Body: io.NopCloser(strings.NewReader(p.body))}, nil
}

const js = "application/javascript; charset=utf-8"
const html = "text/html"
const app = "ui.xprmts.com/js/app.js"
const chunk = "ui.xprmts.com/js/tools/art-ABCD1234.js"
const pulse = "xprmts.studio/api/pulse"

func good() web {
	return web{
		"tetraxp.com/":                      {html, `<html data-dpl-id="abc"><script src="/app.js?dpl=abc"></script>`},
		"tetraxp.com/art":                   {html, `<script src="/app.js?dpl=abc"></script>`},
		"tetraxp.com/music":                 {html, `<html data-dpl-id="abc">`},
		pulse:                               {"application/json", `{"commit":"abc1234","tests":303}`},
		app:                                 {js, `import "./core-X1Y2Z3A4.js";import("./core-X1Y2Z3A4.js")`},
		"ui.xprmts.com/js/core-X1Y2Z3A4.js": {js, `import('./tools/art-ABCD1234.js')`},
		chunk:                               {js, `export const v=1`},
	}
}

func execute(t *testing.T, f transport, want int, args ...string) string {
	t.Helper()
	var out, err bytes.Buffer
	client := &http.Client{Transport: f, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	code := run(context.Background(), append([]string{"-config", "examples/xprmts.json"}, args...), &out, &err, client)
	if code != want {
		t.Fatalf("want %d got %d: %s %s", want, code, out.String(), err.String())
	}
	return out.String() + err.String()
}

func TestThreeSites(t *testing.T) {
	var out struct {
		OK      bool
		Results []Result
	}
	raw := execute(t, good().serve, 0, "-expect", "studio=abc1234", "-expect", "tetra=abc", "-json")
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || len(out.Results) != 3 || out.Results[2].Assets != 2 || out.Results[2].Requests != 3 || len(out.Results[2].Build) != 64 {
		t.Fatal(raw)
	}
}

func TestFailures(t *testing.T) {
	for _, v := range []struct {
		name, key string
		p         page
		part      string
	}{
		{"mixed", "tetraxp.com/art", page{html, `<html data-dpl-id="old">`}, "mixed releases"},
		{"in-page", "tetraxp.com/", page{html, `<html data-dpl-id="abc"><script src="/app.js?dpl=old">`}, "mixed build"},
		{"absent", "tetraxp.com/art", page{html, "oops"}, "marker absent"},
		{"empty", app, page{js, ""}, "empty response"},
		{"no imports", app, page{js, "new format"}, "no matching imports"},
		{"wrong type", chunk, page{html, "fallback"}, "expected JavaScript"},
		{"duplicate build", pulse, page{"application/json", `{"commit":"old","comm\u0069t":"abc1234"}`}, "duplicate"},
		{"json", pulse, page{"application/json", `{"commit":null}`}, "invalid field"},
		{"oversized", pulse, page{"application/json", strings.Repeat(" ", maxBody+1)}, "exceeds"},
	} {
		t.Run(v.name, func(t *testing.T) {
			w := good()
			w[v.key] = v.p
			if s := execute(t, w.serve, 1); !strings.Contains(s, v.part) {
				t.Fatal(s)
			}
		})
	}
}

func TestPreviousRelease(t *testing.T) {
	w := good()
	f := filepath.Join(t.TempDir(), "old.json")
	execute(t, w.serve, 0, "-save", f)
	original, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("uppercase asset digests", func(t *testing.T) {
		var old Snapshot
		if err := decode(f, &old); err != nil {
			t.Fatal(err)
		}
		assets := old.Sites["ui"].Assets
		for path, hash := range assets {
			assets[path] = strings.ToUpper(hash)
		}
		upper := filepath.Join(t.TempDir(), "uppercase.json")
		if err := save(upper, old); err != nil {
			t.Fatal(err)
		}
		if s := execute(t, w.serve, 0, "-site", "ui", "-before", upper); !strings.Contains(s, "previous=2") {
			t.Fatal(s)
		}
	})
	w[app] = page{js, `import "./new-01234567.js"`}
	w["ui.xprmts.com/js/new-01234567.js"] = page{js, "export default 2"}
	if s := execute(t, w.serve, 0, "-site", "ui", "-before", f); !strings.Contains(s, "previous=2") {
		t.Fatal(s)
	}
	w[chunk] = page{js, "different"}
	if s := execute(t, w.serve, 1, "-before", f); !strings.Contains(s, "changed in place") {
		t.Fatal(s)
	}
	delete(w, chunk)
	if s := execute(t, w.serve, 1, "-before", f, "-save", f+".new"); !strings.Contains(s, "previous asset") || !strings.Contains(s, "404") {
		t.Fatal(s)
	}
	if _, e := os.Stat(f + ".new"); !os.IsNotExist(e) {
		t.Fatal("saved a broken release")
	}
	execute(t, w.serve, 2, "-save", f)
	data, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, original) {
		t.Fatal("overwrote baseline")
	}
}

func TestAmbiguousBaseline(t *testing.T) {
	f := filepath.Join(t.TempDir(), "before.json")
	// A duplicate path can hide a digest mismatch if only its final value is checked.
	raw := fmt.Sprintf(`{"version":1,"sites":{"ui":{"origin":"https://ui.xprmts.com","build":"old",
		"assets":{"/js/tools/art-ABCD1234.js":%q,"/js/tools/art-ABCD1234.js":%q}}}}`,
		digest([]byte("old")), digest([]byte(good()[chunk].body)))
	if err := os.WriteFile(f, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if s := execute(t, good().serve, 2, "-site", "ui", "-before", f); !strings.Contains(s, "duplicate") {
		t.Fatal(s)
	}
}

func TestRetriesShareDeadline(t *testing.T) {
	var deadlines []time.Time
	call := func(r *http.Request) (*http.Response, error) {
		deadline, _ := r.Context().Deadline()
		deadlines = append(deadlines, deadline)
		if len(deadlines) == 1 {
			return nil, fmt.Errorf("not ready")
		}
		return good().serve(r)
	}
	execute(t, call, 0, "-site", "studio", "-attempts", "2", "-delay", "0")
	if len(deadlines) != 2 || deadlines[0].IsZero() || !deadlines[0].Equal(deadlines[1]) {
		t.Fatalf("expected two requests with the same deadline, got %v", deadlines)
	}
}

func TestResponseAfterDeadline(t *testing.T) {
	late := func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return good().serve(r)
	}
	f := filepath.Join(t.TempDir(), "late.json")
	s := execute(t, late, 1, "-site", "studio", "-timeout", "10ms", "-save", f)
	if !strings.Contains(s, context.DeadlineExceeded.Error()) {
		t.Fatal(s)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatal("saved a release after its deadline")
	}
}

func TestReportWriteFailure(t *testing.T) {
	reader, out := io.Pipe()
	reader.Close()
	defer out.Close()
	f := filepath.Join(t.TempDir(), "unreported.json")
	client := &http.Client{Transport: transport(good().serve)}
	for _, args := range [][]string{{"-config", "examples/xprmts.json", "-save", f}, {"-version"}} {
		var stderr bytes.Buffer
		code := run(context.Background(), args, out, &stderr, client)
		if code != 2 || !strings.Contains(stderr.String(), io.ErrClosedPipe.Error()) {
			t.Errorf("%v: exit %d, stderr %q", args, code, stderr.String())
		}
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatal("saved a release after report output failed")
	}
}

type interruptWriter struct{ cancel context.CancelFunc }

func (w interruptWriter) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

func TestInterruptedReportDoesNotSave(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := filepath.Join(t.TempDir(), "interrupted.json")
	client := &http.Client{Transport: transport(good().serve)}
	args := []string{"-config", "examples/xprmts.json", "-save", f}
	if code := run(ctx, args, interruptWriter{cancel}, io.Discard, client); code != 1 {
		t.Errorf("interrupted command exited %d, want 1", code)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatal("saved a release after interruption")
	}
}

func TestInput(t *testing.T) {
	never := func(r *http.Request) (*http.Response, error) { t.Fatal("unexpected network"); return nil, nil }
	for _, option := range []string{"-before", "-save", "-site"} {
		if s := execute(t, never, 2, option, ""); !strings.Contains(s, option) {
			t.Fatal(s)
		}
	}
	execute(t, never, 2, "-site", "bad")
	execute(t, never, 2, "-expect", "other=x")
	execute(t, never, 2, "-expect", "ui=")
	execute(t, never, 2, "-site", "ui", "-expect", "tetra=x")
	execute(t, good().serve, 1, "-site", "studio", "-expect", "studio=different")
	for i, s := range []string{
		`{"sites":[],"unknown":true}`,
		`{"sites":[{"name":"a","origin":"https://demo.com","paths":["//other.com/"]}]}`,
		`{"sites":[{"name":"a","origin":"https://demo.com","paths":["/old"],"paths":["/new"]}]}`,
		`{"sites":[]}{}`,
	} {
		f := filepath.Join(t.TempDir(), fmt.Sprint(i))
		if err := os.WriteFile(f, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		execute(t, never, 2, "-config", f)
	}
}

func TestRejectInvalidImports(t *testing.T) {
	c := Config{[]Site{{Name: "a", Origin: "https://example.com", Paths: []string{"/entry.js"}, Imports: `"([^"]+)"`}}}
	plans, err := prepare(c, "", nil, Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ ref, want string }{
		{"https://other.example/app.js", "off-origin"},
		{"https://example.com//app.js", "invalid path"},
	} {
		w := web{"example.com/entry.js": {js, fmt.Sprintf("import %q", tc.ref)}}
		r := Result{}
		_, err := plans[0].check(context.Background(), &http.Client{Transport: transport(w.serve)}, &r)
		if err == nil || r.Requests != 1 || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %d requests, error %v", tc.ref, r.Requests, err)
		}
	}
}

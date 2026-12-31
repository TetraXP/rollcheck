package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"
)

const version = "0.1.0"

type Config struct {
	Sites []Site `json:"sites"`
}

type Site struct {
	Name         string   `json:"name"`
	Origin       string   `json:"origin"`
	Paths        []string `json:"paths"`
	BuildPattern string   `json:"build_pattern,omitempty"`
	BuildField   string   `json:"build_field,omitempty"`
	Imports      string   `json:"imports,omitempty"`
	Content      string   `json:"content_type,omitempty"`
}

type Release struct {
	Origin string            `json:"origin"`
	Build  string            `json:"build,omitempty"`
	Assets map[string]string `json:"assets"`
}

type Snapshot struct {
	Version int                `json:"version"`
	Sites   map[string]Release `json:"sites"`
}

type Result struct {
	Site     string `json:"site"`
	Build    string `json:"build,omitempty"`
	Assets   int    `json:"assets"`
	Previous int    `json:"previous_checked"`
	Requests int    `json:"requests"`
	Attempts int    `json:"attempts"`
	Millis   int64  `json:"duration_ms"`
	Error    string `json:"error,omitempty"`
}

type expectations map[string]string

func (e expectations) String() string { return "" }

func (e expectations) Set(v string) error {
	k, b, ok := strings.Cut(v, "=")
	if !ok || k == "" || strings.TrimSpace(b) == "" || e[k] != "" {
		return fmt.Errorf("specify site=build once per site")
	}
	e[k] = b
	return nil
}

func decode(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := decodeJSON(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func decodeJSON(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected trailing data")
	}
	// encoding/json can silently replace a build ID or an old asset digest.
	keys := json.NewDecoder(bytes.NewReader(data))
	keys.UseNumber()
	return checkKeys(keys)
}

// Walk one already validated value, tracking decoded keys separately in each object.
func checkKeys(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return nil
	}
	seen := make(map[string]bool)
	for d.More() {
		if token == json.Delim('{') {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name := key.(string)
			if seen[name] {
				return fmt.Errorf("duplicate JSON key %q", name)
			}
			seen[name] = true
		}
		if err := checkKeys(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func save(path string, s Snapshot) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	closeErr := f.Close()
	if err = errors.Join(err, closeErr); err != nil {
		os.Remove(path)
	}
	return err
}

func (p plan) checkWithRetries(ctx context.Context, client *http.Client, r *Result, attempts int, delay time.Duration) (Release, error) {
	var state Release
	var err error
	for i := 1; i <= attempts; i++ {
		if i > 1 {
			select {
			case <-ctx.Done():
				return state, ctx.Err()
			case <-time.After(delay):
			}
		}
		if err := ctx.Err(); err != nil {
			return state, err
		}
		r.Attempts = i
		r.Previous = 0
		state, err = p.check(ctx, client, r)
		if err == nil {
			return state, ctx.Err()
		}
	}
	return state, err
}

type report struct {
	OK      bool     `json:"ok"`
	Results []Result `json:"results"`
}

func (rep report) write(out io.Writer, machine bool) error {
	if machine {
		return json.NewEncoder(out).Encode(rep)
	}
	for _, r := range rep.Results {
		status, detail := "PASS", ""
		if r.Error != "" {
			status, detail = "FAIL", "  "+r.Error
		}
		_, err := fmt.Fprintf(out, "%-4s  %-15s build=%s  assets=%d  previous=%d  requests=%d  %dms%s\n",
			status, r.Site, r.Build, r.Assets, r.Previous, r.Requests, r.Millis, detail)
		if err != nil {
			return err
		}
	}
	return nil
}

func run(ctx context.Context, args []string, out, stderr io.Writer, client *http.Client) int {
	flags := flag.NewFlagSet("rollcheck", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, "Usage: rollcheck -config sites.json [options]"); flags.PrintDefaults() }
	file := flags.String("config", "rollcheck.json", "site configuration")
	before := flags.String("before", "", "check files from a previous snapshot")
	snapshot := flags.String("save", "", "write a new snapshot after success (never overwrites)")
	only := flags.String("site", "", "select one named site")
	machine := flags.Bool("json", false, "write a JSON report")
	limit := flags.Duration("timeout", 30*time.Second, "total time budget per site, including retries")
	attempts := flags.Int("attempts", 1, "maximum attempts per site (1-5)")
	wait := flags.Duration("delay", 2*time.Second, "pause between attempts")
	show := flags.Bool("version", false, "print version")
	expected := expectations{}
	flags.Var(expected, "expect", "require an exact site=build match (repeatable)")
	fail := func(e any) int { fmt.Fprintln(stderr, "rollcheck:", e); return 2 }
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if *show {
		if _, err := fmt.Fprintln(out, version); err != nil {
			return fail(err)
		}
		return 0
	}
	var empty string
	flags.Visit(func(f *flag.Flag) {
		if (f.Name == "before" || f.Name == "save" || f.Name == "site") && f.Value.String() == "" {
			empty = f.Name
		}
	})
	if empty != "" {
		return fail(fmt.Errorf("-%s requires a nonempty value", empty))
	}
	if flags.NArg() != 0 || *limit <= 0 || *attempts < 1 || *attempts > 5 || *wait < 0 {
		return fail("invalid arguments, see -help")
	}
	var c Config
	if err := decode(*file, &c); err != nil {
		return fail(err)
	}
	var prior Snapshot
	if *before != "" {
		if err := decode(*before, &prior); err != nil {
			return fail(err)
		}
		if prior.Version != 1 || len(prior.Sites) == 0 {
			return fail("invalid or unsupported snapshot")
		}
	}
	plans, err := prepare(c, *only, expected, prior)
	if err != nil {
		return fail(err)
	}
	summary := report{OK: true, Results: make([]Result, 0, len(plans))}
	next := Snapshot{Version: 1, Sites: make(map[string]Release)}
	for _, p := range plans {
		start := time.Now()
		local, cancel := context.WithTimeout(ctx, *limit)
		r := Result{Site: p.Name}
		state, err := p.checkWithRetries(local, client, &r, *attempts, *wait)
		cancel()
		r.Millis = time.Since(start).Milliseconds()
		r.Build = state.Build
		r.Assets = len(state.Assets)
		if err != nil {
			r.Error = err.Error()
			summary.OK = false
		} else {
			next.Sites[p.Name] = state
		}
		summary.Results = append(summary.Results, r)
		if ctx.Err() != nil {
			summary.OK = false
			break
		}
	}
	if err := summary.write(out, *machine); err != nil {
		return fail(err)
	}
	if !summary.OK || ctx.Err() != nil {
		return 1
	}
	if *snapshot != "" {
		if err := save(*snapshot, next); err != nil {
			return fail(err)
		}
	}
	return 0
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, client)
	cancel()
	os.Exit(code)
}

package main

import (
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
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%s: unexpected trailing data", path)
	}
	return nil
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
		fmt.Fprintln(out, version)
		return 0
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
	report := make([]Result, 0, len(plans))
	next := Snapshot{Version: 1, Sites: make(map[string]Release)}
	code := 0
	for _, p := range plans {
		start := time.Now()
		local, cancel := context.WithTimeout(ctx, *limit)
		r := Result{Site: p.Name}
		var state Release
		for i := 1; i <= *attempts; i++ {
			if i > 1 {
				select {
				case <-local.Done():
				case <-time.After(*wait):
				}
			}
			if local.Err() != nil {
				err = local.Err()
				break
			}
			r.Attempts = i
			r.Previous = 0
			state, err = p.check(local, client, &r)
			if err == nil {
				err = local.Err()
				break
			}
		}
		cancel()
		r.Millis = time.Since(start).Milliseconds()
		r.Build = state.Build
		r.Assets = len(state.Assets)
		if err != nil {
			r.Error = err.Error()
			code = 1
		} else {
			next.Sites[p.Name] = state
		}
		report = append(report, r)
		if ctx.Err() != nil {
			code = 1
			break
		}
	}
	if *machine {
		if err := json.NewEncoder(out).Encode(struct {
			OK      bool     `json:"ok"`
			Results []Result `json:"results"`
		}{code == 0, report}); err != nil {
			return fail(err)
		}
	} else {
		for _, r := range report {
			status, detail := "PASS", ""
			if r.Error != "" {
				status, detail = "FAIL", "  "+r.Error
			}
			_, err := fmt.Fprintf(out, "%-4s  %-15s build=%s  assets=%d  previous=%d  requests=%d  %dms%s\n",
				status, r.Site, r.Build, r.Assets, r.Previous, r.Requests, r.Millis, detail)
			if err != nil {
				return fail(err)
			}
		}
	}
	if code == 0 && *snapshot != "" {
		if err := save(*snapshot, next); err != nil {
			return fail(err)
		}
	}
	return code
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, client)
	cancel()
	os.Exit(code)
}

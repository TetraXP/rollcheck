package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	maxAssets = 256
	maxBody   = 4 << 20
)

type plan struct {
	Site
	base            *url.URL
	marker, imports *regexp.Regexp
	expected        string
	previous        Release
}

var nameRE = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
var buildRE = regexp.MustCompile(`^[a-zA-Z0-9._:+-]{1,160}$`)

func capture(s string) (*regexp.Regexp, error) {
	if s == "" {
		return nil, nil
	}
	re, e := regexp.Compile(s)
	if e != nil {
		return nil, e
	}
	if re.NumSubexp() != 1 {
		return nil, fmt.Errorf("pattern needs exactly one capture group")
	}
	return re, nil
}

func (p plan) resolve(from, raw string) (string, error) {
	rel, err := url.Parse(raw)
	if err != nil || raw == "" || rel.Opaque != "" || rel.User != nil || rel.Fragment != "" || strings.Contains(raw, "\\") || strings.HasPrefix(raw, "//") {
		return "", fmt.Errorf("invalid path or asset reference")
	}
	u := p.base.ResolveReference(&url.URL{Path: "/"})
	if from != "" {
		u, err = p.base.Parse(from)
		if err != nil {
			return "", err
		}
	}
	u = u.ResolveReference(rel)
	if u.Host != p.base.Host || u.Scheme != p.base.Scheme || u.User != nil {
		return "", fmt.Errorf("off-origin reference rejected")
	}
	// A path starting with // would be read as an authority in a saved snapshot.
	path := u.RequestURI()
	if strings.HasPrefix(path, "//") {
		return "", fmt.Errorf("invalid path or asset reference")
	}
	return path, nil
}

func prepare(c Config, only string, want expectations, old Snapshot) ([]plan, error) {
	if len(c.Sites) > 32 {
		return nil, fmt.Errorf("more than 32 sites")
	}
	seen := map[string]bool{}
	var plans []plan
	for _, s := range c.Sites {
		if !nameRE.MatchString(s.Name) || seen[s.Name] {
			return nil, fmt.Errorf("invalid or duplicate site %q", s.Name)
		}
		seen[s.Name] = true
		if only != "" && s.Name != only {
			continue
		}
		u, e := url.Parse(s.Origin)
		if e != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || s.Origin != u.Scheme+"://"+u.Host || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("%s: origin must be http(s)://host without a path", s.Name)
		}
		if len(s.Paths) < 1 || len(s.Paths) > 32 {
			return nil, fmt.Errorf("%s: set 1-32 paths", s.Name)
		}
		if s.BuildPattern != "" && s.BuildField != "" {
			return nil, fmt.Errorf("%s: choose build_field or build_pattern", s.Name)
		}
		p := plan{Site: s, base: u, expected: want[s.Name]}
		p.marker, e = capture(s.BuildPattern)
		if e != nil {
			return nil, fmt.Errorf("%s build_pattern: %w", s.Name, e)
		}
		p.imports, e = capture(s.Imports)
		if e != nil {
			return nil, fmt.Errorf("%s imports: %w", s.Name, e)
		}
		if s.Content != "" {
			if kind, _, e := mime.ParseMediaType(s.Content); e != nil || kind != s.Content {
				return nil, fmt.Errorf("%s: invalid content_type", s.Name)
			}
		}
		for _, raw := range s.Paths {
			if ref, e := p.resolve("", raw); e != nil || ref != raw {
				return nil, fmt.Errorf("%s: use canonical paths beginning with /", s.Name)
			}
		}
		if old.Version != 0 {
			v, ok := old.Sites[s.Name]
			if !ok || v.Origin != s.Origin || len(v.Assets) > maxAssets || v.Assets == nil || !buildRE.MatchString(v.Build) {
				return nil, fmt.Errorf("%s: missing or incompatible baseline", s.Name)
			}
			for raw, hash := range v.Assets {
				ref, e := p.resolve("", raw)
				_, he := hex.DecodeString(hash)
				if e != nil || ref != raw || len(hash) != 64 || he != nil {
					return nil, fmt.Errorf("%s: invalid baseline asset", s.Name)
				}
			}
			p.previous = v
		}
		plans = append(plans, p)
	}
	if len(plans) == 0 {
		return nil, fmt.Errorf("no matching sites")
	}
	for n := range want {
		if !seen[n] || (only != "" && only != n) {
			return nil, fmt.Errorf("unexpected -expect target %q", n)
		}
	}
	return plans, nil
}

func (p plan) fetch(ctx context.Context, c *http.Client, r *Result, path, kind string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Origin+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "rollcheck/"+version)
	r.Requests++
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	typ, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if kind == "javascript" {
		if typ != "application/javascript" && typ != "text/javascript" && typ != "application/x-javascript" {
			return nil, fmt.Errorf("expected JavaScript, got %q", typ)
		}
	} else if kind != "" && typ != kind {
		return nil, fmt.Errorf("expected %s, got %q", kind, typ)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBody {
		return nil, fmt.Errorf("response exceeds 4 MiB")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("empty response")
	}
	return data, nil
}

func (p plan) extract(data []byte) (string, error) {
	if p.BuildField != "" {
		var v any
		if err := decodeJSON(data, &v); err != nil {
			return "", fmt.Errorf("invalid JSON: %w", err)
		}
		for _, key := range strings.Split(p.BuildField, ".") {
			obj, _ := v.(map[string]any)
			v = obj[key]
		}
		if s, ok := v.(string); ok && buildRE.MatchString(s) {
			return s, nil
		}
		return "", fmt.Errorf("missing or invalid field %q", p.BuildField)
	}
	if p.marker == nil {
		return "", nil
	}
	id := ""
	markers := p.marker.FindAllSubmatch(data, 8193)
	if len(markers) > 8192 {
		return "", fmt.Errorf("too many build markers")
	}
	for _, m := range markers {
		if !buildRE.Match(m[1]) {
			return "", fmt.Errorf("invalid build marker")
		}
		if id != "" && id != string(m[1]) {
			return "", fmt.Errorf("mixed build markers %s and %s", id, m[1])
		}
		id = string(m[1])
	}
	if id == "" {
		return "", fmt.Errorf("build marker absent")
	}
	return id, nil
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (p plan) check(ctx context.Context, c *http.Client, r *Result) (Release, error) {
	state := Release{Origin: p.Origin, Assets: map[string]string{}}
	queue := append([]string(nil), p.Paths...)
	seen := map[string]bool{}
	for _, v := range queue {
		seen[v] = true
	}
	roots := map[string]string{}
	for i := 0; i < len(queue); i++ {
		path := queue[i]
		asset := i >= len(p.Paths)
		kind := p.Content
		if asset {
			kind = "javascript"
		}
		data, e := p.fetch(ctx, c, r, path, kind)
		if e != nil {
			return state, fmt.Errorf("%s: %w", path, e)
		}
		if asset {
			state.Assets[path] = digest(data)
		} else {
			id, e := p.extract(data)
			if e != nil {
				return state, fmt.Errorf("%s: %w", path, e)
			}
			if state.Build != "" && id != state.Build {
				return state, fmt.Errorf("%s: mixed releases %s and %s", path, state.Build, id)
			}
			state.Build = id
			if id == "" {
				roots[path] = digest(data)
			}
		}
		if p.imports == nil {
			continue
		}
		matches := p.imports.FindAllSubmatch(data, maxAssets*8+1)
		if len(matches) > maxAssets*8 {
			return state, fmt.Errorf("too many references in %s", path)
		}
		for _, m := range matches {
			ref, e := p.resolve(path, string(m[1]))
			if e != nil {
				return state, fmt.Errorf("%s: %w", path, e)
			}
			if seen[ref] {
				continue
			}
			if len(queue)-len(p.Paths) >= maxAssets {
				return state, fmt.Errorf("asset limit exceeded")
			}
			seen[ref] = true
			queue = append(queue, ref)
		}
	}
	if p.imports != nil && len(state.Assets) == 0 {
		return state, fmt.Errorf("no matching imports in entry files")
	}
	if state.Build == "" {
		manifest, _ := json.Marshal([]map[string]string{roots, state.Assets})
		state.Build = digest(manifest)
	}
	if p.expected != "" && p.expected != state.Build {
		return state, fmt.Errorf("expected %s, got %s", p.expected, state.Build)
	}
	// The previous graph can contain files no longer reachable from the new entry point.
	for _, k := range slices.Sorted(maps.Keys(p.previous.Assets)) {
		hash, ok := state.Assets[k]
		if !ok {
			b, err := p.fetch(ctx, c, r, k, "javascript")
			if err != nil {
				return state, fmt.Errorf("previous asset %s: %w", k, err)
			}
			hash = digest(b)
		}
		if !strings.EqualFold(hash, p.previous.Assets[k]) {
			return state, fmt.Errorf("previous asset %s changed in place", k)
		}
		r.Previous++
	}
	return state, nil
}

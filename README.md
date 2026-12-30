# rollcheck

Check a web release from the outside. Catch a stale commit, two pages serving different builds, or a missing JavaScript file that breaks tabs opened before a deploy.

A green status code is only the first check. Suppose a browser loads `app.js` on Monday. On Tuesday the site ships a new bundle. When that browser opens a lazy-loaded panel it still asks for Monday's chunk. A fresh page load can work even when that request fails.

## Install

Go 1.23 or newer. The binary uses only the Go standard library.

```sh
go install github.com/TetraXP/rollcheck@latest
```

From a checkout, run `go build -o rollcheck .` and use `./rollcheck` instead.

## First check

Save this as `rollcheck.json`. Replace the example host and field with your release endpoint.

```json
{
  "sites": [{
    "name": "api",
    "origin": "https://example.com",
    "paths": ["/version.json"],
    "content_type": "application/json",
    "build_field": "release.commit"
  }]
}
```

```sh
rollcheck -expect api=49fc5d2 -attempts 3 -delay 2s -json
```

The endpoint must return HTTP 200 and the exact string `49fc5d2` in `{"release":{"commit":"49fc5d2"}}`. Without `-expect`, a well-formed but old build can pass.

## Three working configurations

[examples/xprmts.json](examples/xprmts.json) targets public, read-only routes. Run a single site with `-site` or omit it to check all three.

| Site | Release signal | Failure example |
| --- | --- | --- |
| tetraxp.com | Compare deployment markers on the home, art and music pages | A cached page references the previous build |
| xprmts.studio | Read the commit from `/api/pulse` | The reported commit differs from the deployment target |
| ui.xprmts.com | Walk versioned JS imports from `/js/app.js` and fingerprint the graph | An old chunk disappears or returns HTML |

```sh
rollcheck -config examples/xprmts.json -site studio
rollcheck -config examples/xprmts.json -site ui -save before.json
# Deploy using your normal release process.
rollcheck -config examples/xprmts.json -site ui -before before.json -save after.json
```

Snapshots record the origin, build and SHA-256 digest of each imported file. Entry paths are allowed to change. Every previous import must still resolve with the same bytes, even when the new entry no longer references it. A new snapshot contains only the current graph. Store snapshots as private CI artifacts if URLs are sensitive. Files are created exclusively after all selected sites pass. Choose a new output path each time.

## Configuration

- `name` is unique. `origin` is an HTTP(S) origin without a trailing slash. `paths` lists 1 to 32 canonical paths starting with `/`.
- `build_field` reads a dot-separated string field from JSON. For HTML use `build_pattern`, a Go regular expression with one capture group. Every match on every entry must agree. IDs allow letters, digits and `._:+-` up to 160 characters.
- Omit both selectors to fingerprint entry and asset bytes. Results change when any included file changes, so choose deterministic inputs.
- `content_type` checks the entry media type without parameters. Use `javascript` for common JavaScript media types.
- `imports` is an optional Go regular expression with one capture for a JS reference. Relative paths resolve from each file. The walker deduplicates cycles and fails if it finds no imports. Match only immutable files. This is a rule for a known bundle format, not a JavaScript parser.

## CI behavior

`-site NAME` limits the run. Repeat `-expect NAME=ID` for exact checks. `-timeout` defaults to 30s per site across all attempts. `-attempts` defaults to 1 and accepts 1–5, with `-delay 2s` between attempts. Checks run sequentially from one network location. Run the binary in more than one region to compare CDN edges.

| Exit | Meaning |
| --- | --- |
| 0 | Every selected check passed |
| 1 | A release check failed or was interrupted |
| 2 | Invalid arguments, configuration, snapshot or file operation |

`-json` emits one report with `ok` and ordered `results`. Each result includes requests, attempts, duration in milliseconds, current asset count, verified previous assets and any failure. Configuration and file errors go to stderr. Use the exit status as the CI gate.

The client accepts only 200 responses, rejects redirects, and limits bodies to 4 MiB and current graphs to 256 imported files per site. Use trusted configs and snapshots. The CLI makes outbound GETs to configured origins, including private ones if requested. It never publishes, purges caches, or rolls back. A passing check covers the configured files from the runner's location. Keep browser tests for execution and interaction.

## Development

```sh
go test -race ./...
go vet ./...
```

The tests run the three example configurations against local HTTP fixtures, including mixed builds, a changed old import, a missing lazy chunk and a 200 HTML fallback. The manual live job in GitHub Actions checks the public sites.

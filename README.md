# gantry-blood

A full experimental port of [Gantry](../gantry) to [Blood](https://blood-lang.org/) (`v0.0.26`).

## Go Gantry -> Blood Gantry Comparison

| Gantry (Go) | Gantry (Blood) | What changes |
| --- | --- | --- |
| `context.Context` + global `time.Now` / `crypto/rand` / `crypt.Use` | Typed effects (`needs { sql.Db, std.sys.Clock, std.sys.Random, gantry.mail.Mailer }`) | Side effects are part of function signatures; tests swap `Clock.Test`, `Random.Fixed`, `MemFs`, `sql.sqlite.Memory`, and `Mailer.DbInbox` via `provide { ... }` |
| `modernc.org/sqlite` + `pgx/v5` + custom cgo wrapper | First-party `sql` service over `sql.sqlite` (pure-Blood `bsqlite`) and `sql.pg` | Same code runs on SQLite or Postgres via `needs { sql.Db }` |
| `templ` codegen (`*_templ.go`) + `templ generate --watch` | First-party context-aware `html.Buffer` / `html.Html` + native `gantry watch` | Zero codegen step; auto-escaping and XSS context checks built in |
| `gen2brain/webp` + `avif` (cgo / wazero) | First-party pure-Blood `pkg/image` (PNG/JPEG/WebP decode, Lanczos resize, WebP/JPEG/PNG encode) | Pure Blood image pipeline with zero cgo or Wasm runtime |
| `reflect.ValueOf` + `runtime.FuncForPC` for `gantry routes` | Declarative `Router` + `RouteInfo` (`@derive(std.Json)`) + exhaustive `match` on route IDs | No reflection; route introspection JSON and handler exhaustiveness are free |
| Separate Java/TLC TLA+ specs (`spec/Jobs.tla`, `spec/PageCache.tla`) | First-party `pkg/verify` state-machine model checking + mutation tests (`verify_spec.blood`) | Exhaustive model checks and mutant checks (`verify.breaks`) run directly inside `blood test` |
| Go runtime GC + `GOMEMLIMIT` tuning | Zero-GC compile-time ownership + linear handles (`IoChild`, `SignalWatcher`, `Fd`) | Predictable memory footprint; leaked fds and orphaned child processes are compile-time errors |
| `go.mod` dependencies (ambient authority) | Capability-gated `package.blood` + `workspace.blood` `Grant`s | Every dependency's host access (`.Fs`, `.Net`, `.Clock`, `.Random`, ...) is explicitly audited |

> **Pre-alpha notice:** Blood `0.0.26` and its cryptography/TLS packages (`std.crypto`, `pkg/tls`) are pre-alpha and unaudited. This port is experimental and not for production use.

## Workspace Layout

- `gantry/` — Core framework library (`gantry.*` namespaces):
  - `gantry.sign` — Purpose-scoped HMAC-SHA256 signer + dev DB signing key persistence
  - `gantry.token` — Prefixed random tokens, SHA-256 digests, constant-time `equal`
  - `gantry.crypt` — AES-256-GCM key-ring encryption (`gantry:v1:<id>:<data>`) + `[FILTERED]` `SecretString`
  - `gantry.text` — Rails English inflections (`pluralize`, `singularize`, `count`), `distance_of_time_in_words`, `byte_size`
  - `gantry.compress` — `Accept-Encoding` negotiation, compressible MIME detection, gzip compression
  - `gantry.cache` — Bounded byte-sized LRU JSON cache with TTL via `std.sys.Clock`
  - `gantry.meta` — Canonical, Open Graph, and Twitter Card `<head>` tags
  - `gantry.turbo` — Turbo Streams (`append`, `prepend`, `replace`, `update`, `before`, `after`, `remove`, `refresh`)
  - `gantry.db` — URL parsing (`sqlite:` / `postgres://`), transactional `-- migrate:up` / `-- migrate:down` (+goose) migrations, rollback, status, data versioning, `sqlite_options()` with one SQLite connection by default (`SqliteOptions { readers: 2u64 }` adds connections for apps with slow reads)
  - `gantry.web` — Scoped `Router`, RESTful `resources`, route JSON introspection, typed `Error`, security headers + HSTS + CSP, cross-origin protection, trusted proxies, `_method` override, signed cookies + flash, data-versioned `PageCache` (ETag/Last-Modified/304/gzip/session-skip), `Server-Timing`, `download_response`, `RateLimiter`, `bearer_token`, `serve_addr`, plus development auto-reload (`/_gantry/reload`, `/_gantry/reload.js`) and Strict browser panel injection
  - `gantry.mail` — Typed `Mailer` service + `Discard` & `DbInbox` layers + RFC-5322 formatting & dev inbox HTML
  - `gantry.auth` — Argon2id passwords, anti-enumeration login, hashed DB sessions (idle/lifetime/binding) with a cookie that lasts as long (`remember_session`), signed password reset tokens, passwordless email codes + sliding-window throttling, first-user setup, verified email change, social login identities + OAuth state, named API tokens
  - `gantry.jobs` — DB-backed job queue, priority/semaphore claiming, worker fencing, polynomial backoff retries, 3-crash process recovery, 5-field cron recurring ticks (`pkg/schedule`)
  - `gantry.live` — Signed Turbo Stream SSE hub (`<turbo-stream-source>`, subscriber buffers, SSE framing)
  - `gantry.assets` — Content-fingerprinted assets, pre-gzipped bytes, immutable 1-year caching, inline-or-linked CSS, CSP SHA-256 hashes, `ImportMap`
  - `gantry.images` — Pure-Blood responsive image pipeline (`pkg/image`: probe, `max_pixels`, never-enlarge resize, WebP/JPEG/PNG encode, inline placeholders, variant cache, `<picture>` tags)
  - `gantry.storage` — Active Storage (`active_storage_blobs` / `active_storage_attachments`, Rails disk layout, `attach`/`store`/`find`/`detach`/`purge`, WebP variant serving, safe `Content-Disposition: attachment` downloads)
  - `gantry.ws` — Room-based WebSocket hub (IP/room limits, single-compile RFC 6455 broadcast via `http.ws_encode_frame`, `drop_oldest`, `broadcast_latest` coalescing)
  - `gantry.devcheck` — Gantry Strict static analyzer (16 rules, `.gantry-check.json` exceptions, `comments` non-exempt rule, JSON/text reporting, collapsed bottom dev browser panel)
  - `gantry.testkit` — Migration up/down/up testing, YAML `test/features.yaml` verification (route coverage, roles, selectors, ETag/304 cache headers), HTML link crawler
  - `gantry.verify_spec` — Exhaustive `pkg/verify` model-checking proofs & mutation tests (`MutStaleFence`, `MutNoVersionCheck`)
- `cli/` — Full `gantry` CLI (`new`, `dev`, `watch`, `check`, `test`, `routes`, `verify`, `db`, `g migration|resource|auth|api-tokens|storage|error-pages|features`, `hooks install`, `secret`, `key`, `console|exec|status|deploy`)
- `examples/blog/` — Complete Houston-ready & locally runnable blog app (`bin/gantry`, `Dockerfile`, `compose.yml`, `test/features.yaml`, `.gantry-check.json`, full E2E + feature verification tests)

## Commands

```sh
export PATH="$HOME/.blood/bin:$PATH"

blood check
blood test

# Build native CLI & example binaries
blood build gantry_cli.main -o ./bin/gantry
blood build blog.main -o ./bin/gantry-blog

# Run the full dev workflow in examples/blog
cd examples/blog
./bin/gantry check --strict
./bin/gantry routes
./bin/gantry test
./bin/gantry dev --port 3000   # uses Houston if installed, else native live-reload + /_gantry/reload
```

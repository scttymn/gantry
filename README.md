# gantry

An opinionated Go web framework: Rails' conventions, as idiomatic Go, built from maintained libraries.

- **A place for everything:** `app/models`, a folder per resource (its controller and views), `app/services`, `app/shared`, `db/migrations`, `config/`.
- **Postgres or SQLite:** each app picks one; everything gantry ships works on both.
- **Fast by default:** pages the same for every visitor are cached in memory until the data changes; photos come in a few fixed widths (never enlarged), in WebP by default; one static binary on a `scratch` image.
- **Sign-in solved once:** email and password, or emailed login codes with optional verified signup. With codes, a signed-in user changes their address by confirming a code sent to the new one, and sends are limited in sliding windows every instance shares (`Auth.Throttle` gives the app's own sends the same kind of limit). Apple and Google sign-in share those users and sessions. TOTP and passkeys are planned. See [authentication](docs/auth.md).

## Guides

- [Building an app: a guide for agents](docs/agents.md): the defaults to use, the
  development workflow, Strict checks and how to verify a change. Useful for
  humans following the same workflow.
- [Social login](docs/social-login.md): Apple/Google identities, verified account linking and shared sessions.
- [Mail](docs/mail.md): app-wide delivery configuration, a persistent development inbox, and `Capturing` to tell when mail goes to it.
- [Authentication](docs/auth.md): passwords, emailed codes, signup, email changes, send limits and delivery.
- [Security](docs/security.md): trusted proxies, server timeouts, HSTS and the Content-Security-Policy.
- [Contributing](CONTRIBUTING.md): working on Gantry itself.
- [llms.txt](llms.txt): the documentation index for AI tools.

## Start an app
gantry runs apps with [Houston](https://github.com/scttymn/houston), in Docker.
```sh
go install github.com/scttymn/gantry/cmd/gantry@latest   # once, to make an app
gantry new myapp               # --db postgres for Postgres; SQLite by default
cd myapp && bin/gantry dev     # http://myapp.localhost, rebuilt as you change it
bin/gantry g migration create_posts title:string:required body:text
bin/gantry db migrate          # db rollback, status, seed, reset, console: in the app's container
bin/gantry test                # the app's tests, in a throwaway copy
bin/gantry routes --json       # the app's routes, from its router: method, path, scope, filters, cached
bin/gantry verify              # every feature in test/features.yaml, visited as each role
```
A new app's `.githooks/pre-push` runs `bin/gantry check --strict` and `bin/gantry test` before every `git push` and stops the push when either fails (`git push --no-verify` skips it). `gantry new` turns it on; an older app, or a fresh clone, runs `bin/gantry hooks install` once.

`bin/gantry` is the app's command from then on. The first run downloads the gantry release in `go.mod` and the Houston release that gantry names, for this machine, into `.gantry/bin`, over https. gantry is checked against its release's `SHA256SUMS` and, with `gh` 2.70 or later installed, its build provenance (`gh attestation verify`: gantry's release workflow built that binary at that tag); Houston is checked against the digests that gantry release pins for it. A download that fails either check is refused. Without `gh` 2.70 or later, or with a gantry that pins no Houston digests, `bin/gantry` says what it couldn't check and goes on; a gantry release up to v0.17.0 has no provenance to check. Set `GANTRY_REQUIRE_PROVENANCE=1` (or `true`; in CI, say) to have it refuse each of those before downloading anything. It applies to downloads: a CLI already in `.gantry/bin` is used as it is, so delete that folder to have them checked again. An app tracks one version, gantry's: bumping it in `go.mod` (as Dependabot does) upgrades Houston too, and gantry keeps `bin/gantry` itself current (commit the update it notes). Cloning the app needs Docker, a shell and curl — not a gantry or Houston install.

`bin/gantry dev` first prints development warnings with file and line numbers, then starts Houston. Open pages reload themselves when you save. `bin/gantry check` runs those checks alone, and fails when templ's or sqlc's Go is stale; `--strict` also makes violations and advisory findings fail CI. See [development checks and the editor example](docs/development.md).

`bin/gantry dev`, `test`, `console` and `deploy` are Houston's commands; `bin/gantry db`, `bin/gantry task` and `bin/gantry routes` run the app's own.

Production needs a `SECRET_KEY` of at least 32 bytes, set as a Houston secret: `bin/gantry secret | houston secrets set SECRET_KEY --project NAME`. `gantry new` puts development's own key in `.env`, which git ignores. See [the signing key](docs/agents.md#the-signing-key).

## Gantry Strict

Strict helps apps adopt Gantry’s built-in performance and development patterns
instead of rebuilding them. Its extensible rules are shared by the CLI and the
development browser panel, injected automatically by the router in dev mode. Run `bin/gantry check --rules` for the installed
catalog. See [the purpose and extension contract](docs/strict.md) and
[contributing guidance](CONTRIBUTING.md).

## Packages
| Package | What it does |
|---|---|
| `db` | Opens SQLite or Postgres from a URL; SQLite gets one writer and a read pool. [Migrations](docs/development.md#migrations) of its own (`-- migrate:up` and `-- migrate:down`, each run in a transaction; migrate, roll back, status; instances starting at once take turns; goose's table stays the record, and `-- +goose` markers still run), the schema as SQL, a SQL console, and a data version that changes on every write. |
| `web` | Handlers that return errors, one place that turns them into pages, the middleware every app wants, and the page cache. |
| `assets` | Fingerprinted, minified, gzipped-once assets; import maps (`Pin`, `PinAll`, `PinVendor`, `PinGantry` for built-in modules such as `@gantry/ws`); stylesheet bundles drawn into the page or linked by size, with the first screen's fonts preloaded by name (`Face{Family: "Oswald", Weight: 600}`). |
| `images` | Resized copies at fixed widths, 160 to 2400 about 1.5× apart, never enlarged: WebP by default, formats as adapters (`images/heic` reads iPhones' photos), made once in a child process. One `Server` serves the copies and writes the `<img>` tags that ask for them, so a page can't ask for one it doesn't serve. |
| `storage` | Active Storage: files attached to records (`Attach`, `Find`, `Detach`, `Purge`) in Rails' tables and disk layout, so a Rails app's files carry over (`gantry g storage` writes the tables). Pictures come as `images`' standard way: AVIF and WebP at every width, made ahead by the polite child, drawn as a `<picture>`. |
| `meta` | A page's description, canonical link, and Open Graph and Twitter card tags, so a shared link shows a proper preview. New apps' layouts draw it; the site's address is `SITE_URL`, and a 1200×630 picture in `assets/images` is its default image. |
| `testkit` | A database with fixtures for each test (SQLite, or one of its own on Postgres), `Migrations` (each one up and down), and `Links`/`Crawl`: every image, font, script and link a page (or a whole section) refers to must load. |
| `ws` | WebSockets in rooms. `Accept` upgrades a request, `Broadcast` sends a room one message compiled once for every client, and `BroadcastLatest` sends a room the latest state at most once an interval. On Linux, macOS and FreeBSD one poller (epoll, kqueue) and a few workers serve every plain socket, so a socket costs no goroutine; a slow client is closed, or loses its oldest frame. `Dial` connects as a client, over `ws://` or `wss://`. Held to the Autobahn test suite. Pairs with the built-in browser client `@gantry/ws` and `turbo.WebSocketSource` for reconnecting Turbo Streams. |
| `sign`, `mail`, `compress` | Signed tokens, email, and gzip. |

## Working on gantry
Everything runs in Docker: `bin/go go test ./...`, and `bin/ci` for what CI runs (`git config core.hooksPath .githooks` runs it before every push; see [CONTRIBUTING.md](CONTRIBUTING.md)). The plan, with what was measured and found: [`docs/plans/gantry.md`](docs/plans/gantry.md). Report a vulnerability privately, as [SECURITY.md](SECURITY.md) says, not in an issue.

## License
MIT: see [LICENSE](LICENSE). The Turbo and Stimulus that new apps vendor are MIT too, each file carrying its own notice.

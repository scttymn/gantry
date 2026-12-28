# Building an app with Gantry: a guide for agents

You're an AI agent building or maintaining a Gantry application. This guide
covers the order of work, the framework patterns to use, and how to verify the
result. It is also a practical starting point for humans. For changes to Gantry
itself, read [CONTRIBUTING.md](../CONTRIBUTING.md).

Gantry is an opinionated Go framework that generates ordinary application code.
Use its existing capabilities before introducing an application-specific
replacement. [Gantry Strict](strict.md) helps detect departures from those
patterns; it covers a growing subset of them, not every performance concern.

## 1. Read the app before changing it

- Read the app's own instructions (`AGENTS.md`, which `gantry new` writes) and
  README, then `go.mod`, `compose.yml`, `Dockerfile`, `app/routes.go`, and
  `app/shared/layout`.
- Check the pinned Gantry version and any `replace` directive or `go.work`.
  Use the APIs and generators that version provides. The documentation on
  `main` may describe features newer than the app's dependency.
- Inspect existing controllers, models, authentication and tests. Extend the
  established implementation rather than generating a second one alongside it.
- Check the working tree and preserve unrelated changes and existing data.

From an existing app's root:

```sh
bin/gantry --help
bin/gantry check --rules
bin/gantry check
bin/gantry routes --json
```

`routes` is the app's routes from its own router, with each one's scope,
filters and whether it's cached. Read it rather than inferring them from
`app/routes.go`. `test/features.yaml` says which feature each route belongs to
and who it's for (see [the feature map](development.md#the-feature-map)).

Use the app's `bin/gantry`, which selects the CLI matching its Gantry dependency
and the pinned Houston CLI. Cloning a generated app requires Docker, a shell
and curl; the launcher downloads the tools it needs. A local framework checkout
uses the checkout's launcher when one is available. Do not silently replace the
app's pinned toolchain with a globally installed version.

For a new app, follow [Start an app](../README.md#start-an-app), choose SQLite or
Postgres, then use its generated `bin/gantry`. Strict is available from v0.13.0;
an older CLI may not have `check`.

## 2. Build on Gantry's defaults

| Need | Use | What to preserve |
| --- | --- | --- |
| Routes and middleware | `web.NewRouter`, scopes and pipelines in `app/routes.go` | Shared error handling, authentication filters and the standard HTTP middleware |
| Views | `.templ` views beside their resource's controller, rendered with `web.Render`, inside `app/shared/layout` | One page shell for navigation, metadata and assets |
| Link previews and search descriptions | `meta.Tags` in `app/shared/layout`, with `layout.Site` (name, `SITE_URL`, default image) and each page's `Title`, `Description`, `Path` | Absolute addresses from the configured site address, not the request's host (pages are cached) |
| Styles and scripts | The app's `assets` package: `Styles.Tag`, `ImportMap.Tag`, `Path`, and `Routes` | Gantry's inline-or-linked styles, content fingerprints, compression and caching |
| Browser interactions | The generated Turbo and Stimulus setup; controllers in `assets/js/controllers` | Normal links and forms first, enhancements scoped to their own elements |
| Public page caching | `web.PageCache` for explicitly selected pages identical for every visitor | Data-version invalidation, bounded cache size and a suitable maximum age |
| Images and uploads | `assets.Images`, Gantry's image pipeline and `storage` as appropriate | Sized image variants, responsive markup and the existing precompile process |
| Data | The app's `db.DB`, migrations, model queries and sqlc configuration | Its selected database, read/write handles and transaction boundaries |
| Sign-in and API access | Existing auth wiring, or the `auth` / `api-tokens` recipes when missing; `auth --email-code [--signup]` for email codes | Framework password/session handling and server-side access checks |
| Email delivery | App-wide `App.Mail`, configured once with `mail.Config`; development inbox at `/dev/inbox` | Shared delivery, safe development capture and reusable testing |
| Background work and live updates | `jobs` and `live`, wired through the app | Existing queues, schedules and authorization for streams |
| WebSockets (games, chat, presence, live streams) | Server: `ws.Hub` (`Accept` on `rt`, rooms, `Broadcast`, `BroadcastLatest`). Browser: `@gantry/ws` (`assets.PinGantry()`) via `turbo.WebSocketSource` for Turbo Streams or `connectWebSocket` for custom protocols | Mount `/ws` on `rt` so `rt.Proxies` runs (`ClientIP: web.ClientIP`, `MaxClientsPerIP`, `Close` on shutdown, `BroadcastLatest` for state pushes). Use `turbo.WebSocketSource` or `@gantry/ws` in the browser instead of hand-rolling reconnect timers or `js-timer` exceptions (see [Reconnecting WebSockets](development.md#reconnecting-websockets)) |
| Proxies, timeouts and security headers | `TRUSTED_PROXIES`, the generated `http.Server` timeouts, and `rt.Security` (HSTS, `web.ContentSecurityPolicy`); see [security](security.md) | Scripts and styles from the app's files, not inline, so the policy can be enforced |

For email-code login, use the [shared Auth implementation](auth.md), configure a
shared [app mail service](mail.md) and an external code secret, and make
self-registration an explicit app choice. Do not copy an OTP implementation
from another app or add a shared development bypass. To let a user change their
email, set `EmailCodes.ChangeEmail` and link the pages Auth mounts at
`/login/email`, or call `RequestEmailChange` and `ConfirmEmailChange`. Never
write `auth_identities` or `sessions` from the app: a user's email and password
are [identities](auth.md#users-identities-and-sessions), which Auth keeps. Close
a session's WebSockets from `Auth.SessionsEnded`. Limit the app's own sends with
`Auth.Throttle`.

For Apple and Google, use `gantry g auth --social` with existing shared Auth,
then follow [social login](social-login.md). Keep one user/session system. Enable
signup deliberately, never treat a matching unverified email as proof, and keep
Apple's cross-origin exception limited to its state-validated callback. Existing
verified email records need an explicit, trustworthy migration; do not backfill
verification from the presence of a password. Live provider testing requires app
credentials and registered callback URLs.

Keep scripts in `assets/js`, styles in `assets/css`, and shared page shells in
`app/shared`. Mount the generated asset routes. Avoid a parallel file server,
manual asset hashes or hand-maintained cache-busting query strings for these
files. An authenticated download route can have a separate purpose; document
that purpose if Strict flags it.

Page caching is an explicit application decision. Do not wrap account pages,
personalized responses or an entire authenticated router in a public page cache.
Its key is the host, path and query, not the user's identity. `Cached` runs
its scope's filters before the cache on every request, so `auth.Required` still
turns away whoever it would, but everyone it lets in shares one copy of the
page: cache a page behind it only when it's the same for every member, never
one that reads `auth.Current`. Requests with an `Authorization` header or a
`session` cookie (auth's default name) bypass the cache, and a response that
sets a cookie or says `Cache-Control: private` or `no-store` is never kept. An
app that renames its session cookie sets
`rt.Cache.Skip = a.Auth.HasSessionCookie`; `Skip` replaces the default check.
Use `db.DB.Version` for database-driven invalidation where appropriate, and
account for other data sources and time-dependent content. Strict fails on a
cached route whose handler reads who's signed in or a cookie (`cached-scope`),
or sets a cookie, the flash or a session (`cache-set-cookie`), as far as it
can follow the handler through the app's code. A clean scan doesn't prove the
page is the same for everyone. Data, time and anything else per-visitor are
still yours to check.

For editors, load the initial data in the GET controller and render it with the
page. Avoid an unnecessary HTML → JavaScript → data-fetch chain before the user
can interact. For initial JSON, use `templ.JSONScript` so user-provided text is
escaped correctly. Keep validation and authorization on the server. Scope
JavaScript with an explicit element ID or Stimulus controller; a page may have
both an editor form and a sign-out form. See the [editor example](development.md#editor-example-render-the-initial-state-and-scope-enhancements).

## 3. Generate, integrate and run locally

```sh
bin/gantry dev
```

Houston serves the app at the address it prints, normally
`http://<app-name>.localhost`, and the development container rebuilds on changes.
Use the existing development server when it is already running.

Use generators for a feature when they fit. Read `bin/gantry --help` and the
generator's printed next steps. Generated code still needs application-specific
wiring, validation and tests. `g resource posts ...` makes a top-level resource
and `g resource admin/posts ...` one under any namespace. Its controllers share
`app/shared/resource`, which the first resource writes and the app owns from
then on. A namespaced resource is routed in its namespace's scope: give that
scope the filter that guards it, such as `a.Auth.Required` from the `auth`
recipe, since the generator can't know it. A resource's edit form sends its
row's `lock_version`, so it doesn't save over a change made while it was open;
[Edit forms and lock_version](development.md#edit-forms-and-lock_version) says
what the user sees then, and how to opt in a resource made before it.

When the change needs migrations or regenerated queries/views, use the relevant
steps in the app's container:

```sh
bin/gantry db migrate
bin/gantry exec sqlc generate
bin/gantry exec templ generate
```

Follow the app's existing generation workflow and do not edit generated Go
instead of its `.sql` or `.templ` source: `bin/gantry check`,
`bin/gantry check --strict`, and `bin/gantry check --generated` (the
generated-file check on its own) run `templ` and `sqlc` inside the app's
container via Houston by default, regenerating in a temporary copy without
touching the working tree and failing on a difference (naming the source to
edit), on a tool version mismatch, or on a generated file whose source is gone
(which no generate deletes). They never use `templ` or `sqlc` from the host
PATH unless you explicitly opt in with `--local` (`bin/gantry check --local`,
`bin/gantry check --strict --local`, or `bin/gantry check --generated --local`),
where host tools should match the versions the app's Dockerfile installs.
Keep the Dockerfile's asset precompile step so tests and production use the
optimized assets. Preserve the app's
SQLite/upload volumes and apply schema changes through migrations. Development
fixtures belong to the app; do not introduce a shared default production login.

## 4. Use Strict throughout the work

```sh
bin/gantry check --rules   # the installed rule catalog and guidance
bin/gantry check           # violations, advisory findings, and stale generated Go (in container via Houston; --local for host tools)
bin/gantry check --strict  # nonzero for violations, advisory findings, stale generated Go, or a failed scan
```

`bin/gantry dev` runs checks before starting Houston; findings do not block the
server. For each finding, inspect the named file and use the recommended Gantry
pattern when it applies. Both violations and advisory findings fail
`check --strict`, so fix them or add a justified exception in
`.gantry-check.json`. Do not hide findings by disabling the panel or moving
code beyond the scanner's reach.

Write no comments: an app has none, tests included, and `comments` fails
`check --strict` on any but a tool's directives (`//go:`, sqlc's `-- name:`,
a migration's `-- migrate:up` and `-- migrate:down`). Put the intent in a
name, a type or a test. If a comment would explain a workaround, fix what
made it necessary instead.

With Gantry's router, `GANTRY_ENV=development` automatically enables the browser
panel and request timing. Do not add a panel component to the app's views or
install duplicate middleware. The panel is full-width at the bottom, starts
collapsed, and makes room above it when opened. Findings are project-wide and
are rescanned on HTML page requests, so reload after a fix. It appears only when
findings exist and the response supports injection.

Pages also reload themselves when code or templates change (see
[reload on save](development.md#reload-on-save)); do not add a live-reload
script or tool of your own.

If the panel interferes with development, set `GANTRY_DEV_WARNINGS=false` in the
app environment and restart. That disables the panel and its scan; CLI checks
remain available. Production and test environments do not enable diagnostics.
A custom HTTP stack outside Gantry's router needs explicit development-only
integration; see [Browser warnings](development.md#browser-warnings).

For a justified alternative, use an exact file/rule exception with a specific
reason in `.gantry-check.json`. Explain why the framework pattern does not apply
and how the intended behavior is preserved, and cite the issue (`#123`) or
decision record where it was agreed. Do not add blanket exceptions just
to get a clean result. The [development guide](development.md) lists the
current checks, their severities and exception syntax. Use `check --rules` to
discover additions after an upgrade. [Strict's current coverage](strict.md#current-coverage)
also identifies patterns that still require human or agent review.

## 5. Verify behavior and performance

While you work on one part, `bin/gantry test --changed` runs the tests of the
packages your change touches and of those that import them, and
`bin/gantry verify --feature posts` visits only that feature. Neither replaces
the full run.

Before handing over or deploying the change:

```sh
bin/gantry check --strict
bin/gantry test
bin/gantry verify
```

`check --strict` covers Strict findings and stale generated Go. An app's
`.github/workflows/ci.yml`, which `gantry new` writes, still also runs
`check --generated` for callers that pass that flag, then the test suite and
`verify` on every pull request, the tests as `test --changed`.
Its `.githooks/pre-push`, which `gantry new` writes and turns on, runs
`check --strict` and the whole of `test` before every `git push`, and stops a
push when either fails. `bin/gantry test` runs the test stage a deploy runs,
with the assets built and minified as production has them, so it catches what
a test of the raw sources misses. Don't push with `--no-verify` to get past a
failure. An app made before it, or a fresh clone (git doesn't clone
`core.hooksPath`), turns it on with `bin/gantry hooks install`, which writes
the hook unless the app has one and sets
`git config core.hooksPath .githooks`.
`check --json` gives the findings
to a tool with stable field names. A route you add needs a feature in
`test/features.yaml`, or the tests fail: `bin/gantry g features` adds one for
each route in none, for you to finish. `verify` visits every feature's pages
as each role the app can sign in as. It checks statuses and selectors, the
page cache's headers, and that no signed-in user's cached page is shown to
anyone else. It is the app's `TestFeatures`, which `bin/gantry test` runs with
the rest. It runs on the test stack, never against a deployed app: see
[after a deploy](development.md#after-a-deploy).
Report justified exceptions rather than equating a zero exit status with no
departures. Use the app's existing tests and Gantry's `testkit`
helpers where relevant: `Links`/`Crawl` for page assets and navigation,
`Migrations` for schema changes, and test databases for persistence.

Exercise the affected browser flows at the relevant desktop/mobile sizes.
`bin/gantry verify --browser --local` renders each feature in `test/features.yaml`
at desktop and mobile viewports in headless Chrome, failing on JavaScript
exceptions, `console.error` calls, failed assets or missing selectors and saving
PNG screenshots and `manifest.json` under `.gantry/verify-artifacts` (or
`--artifacts DIR`) for review.
For navigation or form changes, check sign-out and validation on each affected
page. For asset changes, verify referenced files load and changed content has a
new fingerprinted URL. For performance work, compare a first visit with a warm
navigation and inspect the request waterfall. Development's `Server-Timing`
measures time until response headers; it does not measure browser rendering.

Strict does not currently establish page-cache eligibility, image-pipeline
adoption or the absence of blocking data fetches. A clean scan is useful evidence
of convention adherence, not proof that the app is fast or secure.

## 6. Deploy through Houston

Gantry delegates deployment to Houston. Follow
[Houston's app setup guide for agents](https://github.com/scttymn/houston/blob/main/docs/agents.md)
for server connection, linking, secrets, persistent storage and deployment.
Check the configured server and project with `bin/gantry status`; do not invent
a server address or put credentials in app source or output.

Within the user's deployment authorization, use the existing push-to-deploy
workflow or `bin/gantry deploy --server --follow`. Confirm the intended commit
is serving and check the affected live pages before reporting success. Creating
a local development app does not itself require creating a production project.

### The signing key

`SECRET_KEY` signs password-reset links, flash and return-to cookies, email-code
challenges and live-stream tokens. Outside development and test (`GANTRY_ENV`,
which defaults to production) the app refuses to start without one of at least
32 bytes. `bin/gantry secret` prints a new one (32 random bytes, in hex); pipe it
straight into Houston as a secret env var, so it is never committed or shown:

```sh
bin/gantry secret | houston secrets set SECRET_KEY --project NAME
```

`gantry new` writes development's own key to the app's `.env`, which git
ignores and Houston never deploys. Each new app gets a different one; don't
reuse it in production. Development and test with a blank `SECRET_KEY` keep a
generated key in the database instead.

Upgrading: a production app deployed with a blank or short `SECRET_KEY` must set
one before it upgrades, or it won't start. Changing the key invalidates
outstanding reset links, flash, return-to and email-code cookies, and live-stream
tokens; sessions are unaffected, as their cookies hold a random token rather
than a signature. A `sign.Signer` built with a key under 32 bytes panics, so
tests that construct one need a longer key (`strings.Repeat("test-key", 4)`).

### First-install password accounts

The password generator now uses shared Gantry Auth with a one-time setup wizard
at `/login`. Retrieve the code only through the generated `auth:setup-code`
operator task in a trusted terminal. Never write code output to deployment logs,
URLs, source, or chat. Existing installations must adopt the setup migration
with `completed=true`; zero users does not mean a new installation. See
[Authentication](auth.md#password-login-and-first-install-setup) for hooks,
recovery, and migration from the older app-owned password implementation.

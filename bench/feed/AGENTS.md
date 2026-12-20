# Feed: notes for agents

A [Gantry](https://github.com/scttymn/gantry) app on SQLite. It was made with Gantry v0.19.2; `go.mod` says which version it uses now. Read the docs for that version, not `main`, which may describe newer features:

- [Building an app with Gantry](https://github.com/scttymn/gantry/blob/v0.19.2/docs/agents.md): the order of work and how to verify it
- [Gantry Strict](https://github.com/scttymn/gantry/blob/v0.19.2/docs/strict.md): what `bin/gantry check` enforces, and why

After raising Gantry in `go.mod`, read them at the new version's tag.

Use `bin/gantry`, which runs the CLI that matches `go.mod`. Ask the tools rather than relying on rules written down here:

```sh
bin/gantry --help          # commands and generators
bin/gantry check --rules   # the rules this version checks, with their guidance
bin/gantry check --strict  # nonzero on a violation, advisory finding, or stale generated Go: run it before you finish
bin/gantry check --generated  # the generated-file check alone; check --strict already runs it
bin/gantry test            # the tests, in a throwaway copy (--changed: the packages your change affects)
bin/gantry routes --json   # every route, from the app's router
bin/gantry routes --diagram  # Mermaid flowchart of routes and test/features.yaml
bin/gantry verify          # each feature in test/features.yaml, visited as each role (--json for tools, --feature NAME for one)
```

`.github/workflows/ci.yml` runs `check --strict`, `check --generated`, `golangci-lint`, `test` and `verify` on every pull request; its `test` is `test --changed`, the packages the pull request affects and the ones that import them.

`.githooks/pre-push` runs `check --strict` and `test` before every `git push`, and stops the push when either fails. Don't skip it with `--no-verify` to get a push through: fix what failed. A fresh clone turns it on with `bin/gantry hooks install`.

A route needs a feature in `test/features.yaml`, or `TestFeatures` fails. `bin/gantry g features` adds one for each route in none, for you to finish.

## Where things go
- `app/routes.go`: every route, and the controllers behind them
- `app/<name>/`: a controller and its views (`.templ`), one folder per resource
- `app/models/`: each table's queries (`<table>.sql`, turned into Go by sqlc) and rules (`<table>.go`)
- `app/jobs.go`: background jobs, run by the server (or `feed jobs`, with `JOBS_IN_SERVER=false`)
- `app/tasks.go`: the app's own commands, run with `bin/gantry task NAME`
- `db/migrations/`: schema changes, written by `gantry g migration`; `db/schema.sql` is what they leave
- `db/seeds/`: what a fresh database starts with
- `assets/`: stylesheets, scripts, fonts and images; `assets/public/` is served at the root (robots.txt, the error pages)
- `assets/js/`: JavaScript, through an import map with no build step: Turbo and Stimulus, the app's Stimulus controllers in `js/controllers/`, and packages from `gantry importmap pin NAME` in `js/vendor/`
- `config/config.go`: settings, from the environment
- `test/`: what the tests share

# CLAUDE.md

This repo holds the `ontos` command and its skills. It does not hold the knowledge:
that lives in the store named by `store` in `~/.config/ontos/config.toml`, usually a
cloud-synced folder. [DESIGN.md](DESIGN.md) is the contract; [README.md](README.md) is the
tour.

Commits are single-line conventional-commit titles. Scope is `ontos` for the command, `setup`
for `scripts/setup.sh`, `design` for `DESIGN.md`, or the skill name (`ontos-bootstrap`).
Branch is `master`.

## Setup

`flake.nix` pins the toolchain the checks below need (`just`, Go, `golangci-lint`, `shellcheck`,
`shfmt`) in a dev shell, and `.envrc` loads it on `cd`. `./scripts/setup.sh` (`just install`) is
idempotent: it seeds the config, creates the store, builds `~/.local/bin/ontos`, links
`skills/*/` into `~/.claude/skills/`, and prints the settings to add by hand. **Re-run it after
every edit to the Go sources, and after a `git pull` that brought some**: the hook runs the
installed binary, not this checkout. Edits to an existing skill need no re-run, since the links
point into the checkout; a new skill does.

`.claude/settings.json` runs `ontos context` at session start only when `CLAUDE_CODE_REMOTE=true`,
that is in a cloud session, where the global hook doesn't exist. On a desktop it does nothing, so
the global hook's context isn't loaded twice. Sessions with several repositories skip repo hooks.
`scripts/cloud-setup.sh` is what the cloud environment's setup script runs (or pastes) to install
ontos and write the cloud config; it must never fail the setup, so it reports and carries on.

## The Go code

```
cmd/ontos/main.go          dispatch, usage, run() (main without the exit), flag helpers
cmd/ontos/entries.go       search, get, add, update, delete
cmd/ontos/subjects.go      subject add, update, list, which
cmd/ontos/context.go       context, which never fails
cmd/ontos/dropbox.go       dropbox login, dropbox sync
internal/ontos/config.go   the config, the eight categories, ONTOS_CONFIG
internal/ontos/store.go    Load, schema check, atomic writes, Writable
internal/ontos/entry.go    Entry, validation, ids, delete with related cleanup
internal/ontos/subject.go  Subject, file-name escaping, NormalizeURL
internal/ontos/git.go      Locate: toplevel, path in repo, origin remote
internal/ontos/resolve.go  directory -> subject, recording every step
internal/ontos/search.go   term matching, scoring, filters
internal/ontos/context.go  what a session starts with, and its markdown
internal/ontos/rules.go    the maintenance rules context prints
internal/ontos/conflicts.go sync-conflict file names
internal/ontos/dropbox.go  the Dropbox API: tokens, PKCE login, RPC, download and upload calls
internal/ontos/mirror.go   Sync (a Dropbox copy), Open (sync, then Load), remote (writes to Dropbox)
internal/dropboxfake/      a fake Dropbox API, imported only by tests
```

Rules that hold the design in place:

- **The CLI is the only writer.** The storage format is internal; nothing else reads or writes
  the store's files. Every write goes through `writeAtomic` (temp file in the same directory,
  sync, rename), so a sync client never picks up half a file.
- **Facts in the store are present tense.** No history, no supersede, no digests: a change
  overwrites, and an entry that stops being true is deleted. Do not add fields that only make
  sense with history.
- **`context` always exits 0.** The `SessionStart` hook runs it on every start, resume, `clear`
  and `compact`, so a failure there would get in the way of every session. `run` returns 0 for
  it before any error handling. `BuildContext` has no error return, and anything missing
  becomes one line naming the fix. Keep both properties; `TestContextWithoutConfigExitsZero`
  and `TestContextBadArgumentsExitZero` pin them.
- **Verbs load through `Open`, not `Load`.** With `[dropbox]` in the config, `Open` syncs the
  copy as the mode asks. `context` gives up on Dropbox after 5 s when it has a copy to fall back
  on, so a slow API never holds up a session, and waits up to 20 s for a first copy.
  `TestOpenGivesUp` and `TestContextWithDropbox` pin that.
- **A verb that writes opens the store with `loadForWrite`.** Any other mode leaves a Dropbox copy
  read-only. Store files change only through `writeJSON` and `removeFile`, which go to Dropbox
  first and refuse a file that changed there since the sync. `remote_test.go` pins both.
- **Reads survive a bad file; writes do not.** A file that fails to load becomes a
  `Store.Problems` line, which `context` prints and other verbs send to stderr. Every write
  checks `Writable` first, so nothing is written over a store that isn't fully read.
- **Errors name the command that fixes them.** An agent reads them, and a bare failure gets
  improvised around.
- **Standard library over new dependencies.** The only one is `BurntSushi/toml`.
- **Go's `flag` stops at the first positional argument**, so every verb parses through
  `parseArgs`. A verb calling `fs.Parse` directly silently ignores flags after the id.
- **A flag not given leaves the field alone.** `update` and `subject update` decide that with
  `given(fs)`, never by comparing against a zero value, so an empty value can clear a field.
- Test against a scratch store: `ONTOS_CONFIG=<file> ontos …`, and `scripts/setup.sh`
  honours it too. The CLI tests run `run()` in-process against a temp store.

## The skills

`skills/ontos-bootstrap/SKILL.md` builds or re-verifies a subject's entries from the code and
ports `.claude-docs`. It carries its own copy of the category table from `DESIGN.md`, because it
runs in other repos where `DESIGN.md` is not at hand: change one, change the other. Every
`ontos` verb and flag it names must exist in `ontos help`.

## Commands

Tasks run through the [`justfile`](justfile); `just` lists them.

```bash
just                # list the recipes
just ci             # format-check, lint, check, test: run before committing
just format         # gofmt + shfmt (just format-check to only check)
just check          # go vet
just lint           # golangci-lint, shellcheck on scripts/setup.sh
just test           # go test ./...
just test -run TestContextWithoutConfigExitsZero
just install        # scripts/setup.sh: rebuild ~/.local/bin/ontos
just bump-toolchain # nix flake update, then re-pin go.mod's go line
```

`gofmt -l` lists unformatted files but exits 0, so the emptiness test is what makes it fail.
`shfmt` with no path reads stdin, so it needs the file named. `bump-toolchain` re-pins go.mod
because `flake.nix` sets `GOTOOLCHAIN=local` and go.mod names exactly the Go the flake ships.

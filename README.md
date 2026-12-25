# ontos

> To know wisdom and instruction; to perceive the words of understanding.

Repo knowledge for Claude Code: how code is laid out, how it works, what breaks it, and how to
check. Claude reads it at session start through a `SessionStart` hook, and writes to it during
the session through a Go CLI, which is the store's only writer.

[DESIGN.md](DESIGN.md) is the contract: the categories, the data model, and why the store
looks the way it does. [CLAUDE.md](CLAUDE.md) covers working on this repo.

## Setup

```
./scripts/setup.sh
```

It seeds `~/.config/ontos/config.toml` (never overwriting it), creates the store it names
(`~/ontos` by default; point `store` at a synced folder and re-run), builds
`~/.local/bin/ontos`, links `skills/*/` into `~/.claude/skills/`, and prints the
`Bash(ontos:*)` permission, the `SessionStart` hook and the `CLAUDE.md` lines to add by hand.
The script never edits Claude Code's files itself. Re-run it after pulling Go changes, since
the hook runs the installed binary; inside the dev shell that is `just install`.

### Setting up with an agent

Point an agent at this section. It needs `go` on `PATH` (`nix develop` in this checkout).

1. Run `./scripts/setup.sh` and fix any warning it prints.
2. If the config was `(created)`, ask the user whether `store` should be a synced folder
   instead of `~/ontos`; if so, edit it and re-run the script.
3. Apply the block the script prints at the end. Merge it into the existing files: keep every
   other permission, hook and line, and skip what is already there.
4. Run `ontos subject list` to check the store is readable; it must exit 0. Tell the user the
   hook loads from the next session or `/clear`, and that `/ontos-bootstrap` builds a repo's
   first entries.

## The verbs

| Verb | Does |
| --- | --- |
| `ontos context [path]` | The session-start context: the resolved subject's `full` entries and index lines, its `uses`, the packages below a repo root, and the maintenance rules. Always exits 0 |
| `ontos search [query]` | Id, title, category and trigger of matching entries, never bodies. `--subject`, `--category`, `--tag` filter |
| `ontos get <id>…` | Entries in full |
| `ontos add …` | A new entry; the body through stdin with `--body-file -`. Prints the id |
| `ontos update <id> …` | Changes only the fields given; a list flag replaces the list |
| `ontos delete <id>` | Removes an entry and every `related` pointer to it |
| `ontos subject add/update/list/which` | Manages subjects; `which` shows how a directory resolved |
| `ontos dropbox login/sync` | A copy of the store kept through the Dropbox API, for where the Dropbox app doesn't run |

Every read verb takes `--json`. `ontos help` lists every flag.

### Without the Dropbox app

A cloud session can't see a synced folder, so it works on a copy kept through the Dropbox API
instead. Reads use the copy. Writes sync first, go to Dropbox, and only then change the copy; one
is refused if the file changed in Dropbox in the meantime. The store has to sit in a Dropbox app
folder:

1. At dropbox.com/developers/apps, create a *Scoped access* app with *App folder* access. On its
   Permissions tab tick `files.metadata.read`, `files.content.read` and `files.content.write`,
   then Submit. A token keeps the permissions it was issued with, so after adding one, log in
   again (step 3). Leave out `files.content.write` for machines that should only read.
2. Move the store into `~/Dropbox/Apps/<app name>/` and point `store` there on every machine
   that has the Dropbox app.
3. In your own terminal, so the token never passes through an agent:
   `ontos dropbox login --app-key <key> | kleidos set ONTOS_DROPBOX_REFRESH_TOKEN --stdin`.
4. Where the copy is wanted, set `ONTOS_DROPBOX_REFRESH_TOKEN`, and give the config a local
   `store` plus `[dropbox]` with `app_key`. `ontos dropbox sync` checks it works.

For Claude Code cloud sessions, [`scripts/cloud-setup.sh`](scripts/cloud-setup.sh) does step 4's
config and installs ontos: paste it into the cloud environment's setup script. Its header names
what the environment needs besides: the token as a variable, not a network secret, and the two
Dropbox API domains. This repo's `.claude/settings.json` then loads the context at session start.

## A first subject

```
cd ~/workspace/some-repo
ontos subject add                              # name, url and path from cwd
cd packages/logger && ontos subject add        # a package: some-repo/packages/logger
ontos subject add --name dev-vm --url ''       # something with no repo
ontos subject update some-repo --uses dev-vm
echo 'Levels are read once at startup.' | ontos add --title 'Log level changes need a restart' \
  --category gotcha --subject some-repo/packages/logger --trigger 'before changing a log level' \
  --certainty confirmed --body-file -
ontos context
```

## Bootstrapping a subject

In Claude Code, `/ontos-bootstrap` in a repo researches it, checks each claim against the code,
shows every proposed entry in one table, and writes them after one yes. Run it again later and
it re-verifies what is stored before adding anything. `/ontos-bootstrap <path to .claude-docs>`
ports an old doc set the same way.

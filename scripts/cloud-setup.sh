#!/usr/bin/env bash
#
# Set up ontos in a Claude Code cloud session, where the Dropbox app does not
# run: install the binary, and point its config at a read-only copy of the
# Dropbox app folder. Paste everything below `set` into the cloud environment's
# setup script, before any final `exit 0`, or run this file from there.
#
# The environment also needs ONTOS_DROPBOX_REFRESH_TOKEN as a variable (not a
# network secret: Dropbox wants the token in the request body, and a secret
# for its hosts would overwrite the access token ontos sends), and
# api.dropboxapi.com and content.dropboxapi.com as allowed domains.
#
# Never fails the setup: anything missing is one `setup:` line, and the repo's
# SessionStart hook then says ontos is not installed.

set -uo pipefail

# ontos: repo knowledge, read from the Dropbox app folder through the API.
# The refresh token is the environment variable ONTOS_DROPBOX_REFRESH_TOKEN,
# which this script cannot see (variables are set after it runs); ontos reads
# it at session start. Go comes from PATH if it is there, otherwise from the
# ontos flake's dev shell, which pins the Go that go.mod names.
ontos_pkg=github.com/JulianElda/ontos/cmd/ontos@latest
PATH="$PATH:/nix/var/nix/profiles/default/bin"
if command -v go >/dev/null; then
  GOBIN="$HOME/.local/bin" go install "$ontos_pkg" || echo "setup: ontos install failed"
elif command -v nix >/dev/null; then
  nix develop github:JulianElda/ontos --command env GOBIN="$HOME/.local/bin" go install "$ontos_pkg" ||
    echo "setup: ontos install through the ontos flake failed"
else
  echo "setup: neither go nor nix on PATH, so ontos is not installed"
fi
mkdir -p "$HOME/.config/ontos" "$HOME/.claude"
cat >"$HOME/.config/ontos/config.toml" <<'EOF'
# A cloud session: a local, read-only copy of the Dropbox app folder.
store = "~/.cache/ontos/store"

[dropbox]
app_key = "9pogqadjuupb422"
EOF
grep -qs '## Knowledge (ontos)' "$HOME/.claude/CLAUDE.md" || cat >>"$HOME/.claude/CLAUDE.md" <<'EOF'

## Knowledge (ontos)

- Repo knowledge (how code is laid out, works, and breaks) lives in ontos; `ontos help` lists the verbs.
- If the session started without a `# ontos` section (sessions with several repositories skip
  repo hooks), run `ontos context <repo directory>` for the repo you are working in, first.
- Here the store is a read-only copy, so writes fail. When you'd add, update or delete an entry,
  tell the user what and why instead, so it can be written from a desktop.
- Personal preferences don't go in ontos; plans and open work don't go in ontos.
EOF

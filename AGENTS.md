# AGENTS.md

roomd puts several AI characters, each a bot account, into Matrix group
rooms and decides who speaks when. README.md explains the behaviour and
every config key; its "Development" section maps the packages.

## Working on the code

- `mise run test` (golangci-lint with `.golangci.yml`, `go vet`, race
  tests) is the check. A change is done when it is green.
- roomd builds as pure Go: SQLite is `modernc.org/sqlite`, and new
  dependencies are pure Go too.
- Tests fake the outside world with in-process HTTP servers, as
  `internal/hermes/hermestest` does for Hermes. A new external client gets
  its own fake in the same style.
- Each package opens with a doc comment that states its rules (see
  `internal/turns`). Keep it true when the behaviour changes.
- A change to behaviour or configuration updates, in the same commit,
  README.md and `deploy/roomd.example.yaml` (which documents every key).
- Designs for larger work live in `docs/design/`. Before working on the
  native backend, tasks or workers, read `docs/design/native-backend.md`
  and follow its phases.

## Private data

- `deploy/roomd.yaml`, `deploy/roomd.env`, `deploy/personas/`, per-room
  files in `deploy/rules/`, `roomd.db*`, `deploy/crypto/`, `deploy/data/` and
  `evals/*.jsonl` are the real deployment: real characters, conversations,
  tokens and API keys, all git-ignored. Work from
  `deploy/roomd.example.yaml`, `deploy/roomd.env.example`,
  `deploy/rules/rules.md`, `deploy/rules/dm.md`, `deploy/rules/worker.md`
  and `evals/examples.jsonl`. Leave `deploy/roomd.env` unread.
- Everything committed uses generic names: the user is Alex, the
  characters Ada, Cleo, Bram, Dex and Eve, and hosts and models are
  placeholders.
- Secrets reach roomd only through environment variables named by the
  config's `*_env` keys. The one exception is a provider's `token_file`
  (`auth: chatgpt`): roomd rewrites it when it refreshes the OAuth token,
  so it is a file on the host (`deploy/data/`, git-ignored), never in an
  env var, and never copied by the deploy.
- `mise run deploy` restarts the bots on the homelab. Run it when the user
  asks for a deploy.

## Writing

Docs, comments, prompts and rules files are read by people and by models
without context. Write them declaratively and precisely: say what is true
and what the code does, name the exact key, command or state, and state
the behaviour you want rather than the one you want to avoid.

Commit messages: an imperative title that names the behaviour change
("Stop a chain at once when the user speaks, even after a silent turn"),
then prose saying what was wrong or missing and what is true now. No type
prefixes.

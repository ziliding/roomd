# AGENTS.md

roomd puts several AI characters, each a bot account, into Matrix group
rooms and decides who speaks when. README.md explains the behaviour and
maps the packages; `deploy/roomd.example.yaml` documents every config key.

## Working on the code

- `mise run test` (golangci-lint, `go vet`, race tests) is the check. A
  change is done when it is green.
- `CODING_STANDARDS.md` holds the rules a change is reviewed against.
- `mise run deploy` restarts the bots on the homelab. Run it when the user
  asks for a deploy.

Commit messages: an imperative title that names the behaviour change
("Stop a chain at once when the user speaks, even after a silent turn"),
then prose saying what was wrong or missing and what is true now. No type
prefixes.

## Private data

The repository is public. Everything it holds, and every issue and PR,
uses generic names: the user is Alex, the characters Ada, Cleo, Bram, Dex
and Eve, and hosts and models are placeholders.

- `deploy/roomd.yaml`, `deploy/roomd.env`, `deploy/personas/`, per-room
  files in `deploy/rules/`, `roomd.db*`, `deploy/crypto/`, `deploy/data/`
  and `evals/*.jsonl` are the real deployment: real characters,
  conversations, tokens and API keys, all git-ignored. Work from
  `deploy/roomd.example.yaml`, `deploy/roomd.env.example`, the committed
  rules files in `deploy/rules/` and `evals/examples.jsonl`. Leave
  `deploy/roomd.env` unread.
- Secrets reach roomd only through environment variables named by `*_env`
  keys. The one exception is a provider's `token_file` (`auth: chatgpt`),
  which roomd rewrites on refresh: it lives on the host in `deploy/data/`
  and the deploy never copies it.

## Agent skills

### Issue tracker

GitHub Issues, through `gh`. Specs are parent issues and their tickets are
sub-issues. See `docs/agents/issue-tracker.md`.

### Triage labels

The five default labels: `needs-triage`, `needs-info`, `ready-for-agent`,
`ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `GLOSSARY.md`, `docs/adr/` and the designs in
`docs/design/`. Before exploring an area, read `docs/agents/domain.md`.

# Coding standards

The rules a reviewer checks a change against. Mechanical rules live in
checks instead: `mise run test` runs golangci-lint, whose depguard rules in
`.golangci.yml` keep the package layers apart.

## Code

- **Pure Go.** roomd builds without cgo: SQLite is `modernc.org/sqlite`
  and Olm is mautrix's goolm. Every new dependency is pure Go.
- **Fakes, not mocks.** Tests fake the outside world with in-process HTTP
  servers, as `internal/hermes/hermestest` does for Hermes. A new external
  client comes with its own fake package in the same style.
- **Package doc comments state the rules.** Each package opens with a doc
  comment that states its rules (see `internal/turns`). A change to a
  package's behaviour keeps that comment true.

## Docs move with the code

A change to behaviour or configuration updates, in the same commit:

- `README.md`, which explains the behaviour;
- `deploy/roomd.example.yaml`, which documents every config key;
- the package doc comment, and the design doc in `docs/design/` or ADR in
  `docs/adr/` that describes it, when the change contradicts one.

## Writing

Docs, comments, prompts and rules files are read by people and by models
without context. Write them declaratively and precisely: say what is true
and what the code does, name the exact key, command or state, and state
the behaviour you want rather than the one you want to avoid.

Committed text follows the Private data rules in `AGENTS.md`.

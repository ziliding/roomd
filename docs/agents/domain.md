# Domain Docs

How the engineering skills consume this repo's domain documentation when exploring the codebase.

## Before exploring, read these

- **`GLOSSARY.md`** at the repo root.
- **`docs/adr/`**: the ADRs that touch the area you are about to work in.
- **`docs/design/`**: the designs that touch that area. `native-backend.md` and `agents.md` cover native agents, providers, tools, tasks and delegation; read both before working there. Each design opens with a `Status:` line saying which of its phases are done.
- **Package doc comments**: each package opens with a doc comment that states its rules (see `internal/turns`).

When `GLOSSARY.md` or `docs/adr/` does not exist, **proceed silently**. The `/domain-modeling` skill creates them when terms or decisions actually get resolved.

## What goes where

```
/
├── GLOSSARY.md      domain terms (room, cast, seat, notifier, obligation, busy, hand-off, check-in, …)
├── docs/adr/        one decision per file: 0001-<slug>.md, short, never rewritten (a later ADR supersedes it)
├── docs/design/     long-lived designs: how a subsystem works and why, with its phases
└── internal/        one package per concern, its rules in its doc comment
```

Specs for work not yet built are GitHub issues, not files (see `docs/agents/issue-tracker.md`). A design that a spec changes is updated in the same change that implements it.

## Use the glossary's vocabulary

When your output names a domain concept (in an issue title, a refactor proposal, a hypothesis, a test name), use the term as defined in `GLOSSARY.md`, or, until a term is there, as README.md and the package doc comments use it.

A concept with no term yet is a signal: either you are inventing language the project does not use (reconsider) or there is a real gap (note it for `/domain-modeling`).

## Flag conflicts

When your output contradicts an ADR or a design in `docs/design/`, say so explicitly instead of silently overriding it:

> _Contradicts ADR-00NN (<its title>), but worth reopening because…_

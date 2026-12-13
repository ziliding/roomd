# Agents: one kind of bot, with or without a room seat

Status: phases 1 (`internal/agent`, the depguard rules), 2 (one config
shape), 3 (headless native agents, `internal/tools`), 4 (sessions and
`ask`), 5 (the Responses API, ChatGPT sign-in, `fallback`) and 6
(delegating to seated agents) are done. It builds on
`docs/design/native-backend.md` (phases 1 to 4 done) and replaces its
`workers` block and its v1 non-goal "Replacing Hermes for the workers".

## Goal

roomd runs every model-driven participant as an **agent**: a backend, a
model, a prompt and a set of tools. An agent with a **seat** holds a
Matrix account and talks in rooms (today's bot). An agent without one is
headless and only runs tasks handed to it by another agent (today's
worker). Which tools an agent has, and which agents it may hand work to,
are configuration.

The headless agents run on the native backend, with a small tool set in
the style of pi (`read`, `write`, `edit`, `bash`), so tasks no longer go
through a Hermes profile. roomd becomes a pi-like agent runtime with a
Matrix room layer on top.

## Why

- **Hermes as a worker costs more than it gives.** Its default
  configuration is unusable without many overrides, those overrides need
  maintenance across Hermes updates, and its system prompt pushes the
  model to act without asking and to read every skill when unsure. The
  worker profile's own rules lose against that prompt, as the persona did
  (see "Why" in native-backend.md).
- **A bot and a worker are the same thing.** Both are a model, a prompt,
  tools and a session. roomd keeps two config shapes and two code paths
  for them only because workers were Hermes profiles. With the native
  backend able to run a tool loop, one shape covers both.
- **roomd already holds a minimal runtime.** `internal/native` has the
  model client, the tool loop, session history in SQLite and tracing. A
  headless agent needs a different tool set and prompt on top of it, not
  another system.

## Non-goals

- **Several Go modules.** roomd stays one module. Package boundaries are
  enforced by depguard (see "Packages"). A module is split out only when a
  second program uses that code.
- **pi itself as a backend.** Considered and set aside: it would bring a
  Node runtime, put the delegate tools in a TypeScript extension that
  calls back into roomd, and add an external process to maintain. pi's
  design (tool set, a short replaceable prompt, sessions) is the model for
  the Go code instead. A `backend: pi` can still be added later beside
  `hermes` and `native`.
- **Hermes agents that delegate.** A `backend: hermes` agent has no
  roomd tools; Hermes runs its own.
- **Streaming**, and images in tasks (unchanged from native-backend.md).

## The model

```
agent = backend + model + prompt + tools + delegates_to   [+ seat]

seat  = Matrix account and device, cast in rooms, turn rules / router /
        silence, room rules, group memory, notices
```

| | Seated agent | Headless agent |
|---|---|---|
| Input | the room's new messages, framed by `contextbuild` | a task text and one line naming who asked |
| Output | a Matrix message | a task result |
| Prompt | persona + room rules + harness block | prompt file + instructions file + tool block |
| Session | per bot, room and generation, as today | one per task chain (see "Sessions") |
| Can use `delegate` (async) | yes | no: it has no later turn to receive a notice |
| Can use `ask` (sync) | yes | yes |
| Can be delegated to | yes, with `backend: native`, in its own task session (phase 6) | yes |

Every tool is available to every native agent, seated or not, except
`delegate`, which needs a seat. A seated agent given `bash` or `read`
sees their output in its own context, which is how the persona was lost
under Hermes; roomd allows it and the README says so. The usual seated
set is the delegation tools only.

## Configuration

```yaml
providers:                      # named model endpoints, shared by agents, the router and the summary model
  main:
    api: chat                   # chat: POST {base_url}/chat/completions
    base_url: https://api.example.com/v1
    key_env: ROOMD_MODEL_KEY
  chatgpt:
    api: responses              # the Responses API, as Codex CLI sends it
    auth: chatgpt               # ChatGPT sign-in instead of an API key
    token_file: data/chatgpt-auth.json   # relative to the config file; roomd refreshes it in place

agents:
  eve:
    display: Eve
    blurb: "..."                # what the other seated agents read about her
    seat:                       # present: the agent is in rooms
      mxid: "@eve:example.com"
      access_token_env: ROOMD_EVE_TOKEN
      recovery_key_env: ROOMD_EVE_RECOVERY_KEY
    backend: native
    native:
      provider: main
      model: "<model id>"
      fallback: {provider: main, model: "<model id>"}   # optional; see "Providers"
      prompt_file: personas/eve.md
      temperature: 0.8
      max_tokens: 1024
      vision: false
      history: {max_messages: 60, drop_to: 30}
      max_tool_rounds: 4
    tools: [delegate, get_delegate_result, cancel_delegate]
    delegates_to: [general, homelab]
    max_open_tasks: 3

  general:                      # no seat: headless
    description: "General helper: look things up, read and change files, run commands."
    backend: native
    native:
      provider: chatgpt
      model: "<model id>"
      fallback: {provider: main, model: "<model id>"}
      prompt_file: rules/worker-prompt.md
      max_tool_rounds: 40
    instructions_file: rules/worker.md
    tools: [read, write, edit, bash]
    exec: [docker, exec, -i, roomd-sandbox]   # every workspace tool runs through this
    workdir: /work
    timeout: 30m

  homelab:
    description: "Checks and fixes services on the homelab."
    backend: hermes
    hermes:
      base_url: http://127.0.0.1:8642/p/worker
      key_env: ROOMD_WORKER_API_KEY
    instructions_file: rules/worker.md
    timeout: 30m

delegation:                     # replaces the tasks block
  poll_every: 5s
  result_inline_chars: 4000
  result_max_chars: 8000
  max_depth: 3                  # agents in one ask/delegate chain, the first included
```

Rooms keep `bots:` as the cast; every name in it is a seated agent.

The `native` block holds what the model call needs (provider, model,
fallback, prompt file, sampling, history, `max_tool_rounds`). Everything
that does not depend on the backend sits on the agent: `tools`,
`delegates_to`, `max_open_tasks`, `instructions_file`, `timeout`, `exec`
and `workdir`. A `backend` left out is `hermes`, as for today's bots.

### Validation

At startup, in addition to today's checks:

- Agent names match `[a-z][a-z0-9_]*`, because models write them in tool
  calls.
- `seat` is required for an agent named in any room's `bots`; `display`
  is required with a seat. `description` is required for an agent named
  in any `delegates_to`.
- `tools` lists only known tools, each once. `delegate` needs a seat.
  `get_delegate_result` and `cancel_delegate` need `delegate` or `ask`.
- `delegates_to` is non-empty exactly when the agent has `delegate` or
  `ask`, and names only defined agents, each once.
- A seated agent named in a `delegates_to` has `backend: native` and an
  `instructions_file`; a seated agent no `delegates_to` names has neither
  `instructions_file` nor `timeout`.
- The graph of `delegates_to` edges has no cycle. A cycle names its agents
  in the startup error.
- A `backend: hermes` agent has no `tools`, `delegates_to` or `native`
  block, and a native agent no `hermes` block.
- A workspace tool (`read`, `write`, `edit`, `bash`) needs `exec`.
- `provider` and `fallback.provider` name entries under `providers`.
  `auth: chatgpt` needs `api: responses` and `token_file`; a provider
  with `token_file` has no `key_env`.

### Migration of the current config

For one release, `Load` also accepts the current shape and converts it:
each entry under `bots` becomes an agent with a seat (its `mxid`,
`access_token_env`, `recovery_key_env` move into `seat`; `persona_file`
becomes `prompt_file`; `native.workers` becomes `delegates_to`, with the
three delegation tools), each entry under `workers` a headless Hermes
agent, and `tasks` becomes `delegation`. Each native bot's `base_url` and
`key_env` become an unnamed provider. A config that mixes the two shapes
fails at startup. roomd logs one warning naming the old keys. README.md and
`deploy/roomd.example.yaml` show only the new shape.

The router and the summary model (`memory.retain.summary`) name a
provider with `api: chat` in their own `provider` key. The summary
model's provider and model each default to the router's. Their old inline
`base_url` and `key_env` are accepted for the same release and listed in
the same warning; a block with both a provider and an inline endpoint
fails at startup.

## Packages

```
internal/agent      the contract: Run, Image, Backend, agent config types   → silence, tracing
internal/native     Backend: the model client, the tool loop, sessions      → agent, tracing, transcript
internal/hermes     Backend: the Runs API client                            → agent, tracing
internal/tools      read, write, edit, bash over an exec prefix              → agent
internal/tasks      delegation: tasks, sessions, delegate/ask, notices       → agent, tracing, transcript
internal/room       the room layer; wires everything                        → anything
```

Today the contract lives in `internal/hermes` (`hermes.Run`,
`hermes.Image`, the `Runner` shape), so `native` and `tasks` import the
Hermes client to describe their own runs. Phase 1 moves these types to
`internal/agent`. `Run.Reply`, which uses the leaf package `silence` to
recognise a silent reply, moves with `Run`.

depguard rules in `.golangci.yml`, checked by `mise run test`:

- `agent`, `native`, `hermes`, `tools` and `tasks` do not import
  `matrixio`, `room`, `router`, `turns`, `roster` or `checkin`.
- `native` and `hermes` do not import each other.
- `agent` imports nothing from roomd except `silence` and `tracing`.

## Tools

### Delegation

**`delegate`** (seated agents only) is today's tool with two changes: the
target property is `agent` instead of `worker` (an enum of
`delegates_to`, left out when there is one target), and `follow_up_of` is
replaced by `session` (see "Sessions"). It returns at once with
`{"task_id", "session", "status": "running"}`; the outcome arrives as a
notice, exactly as today.

**`ask`** hands work to another agent and waits for it:

```json
{"name": "ask",
 "description": "Hand work to another agent and wait for its report. Use it for work you need the answer to before you go on.",
 "parameters": {"type": "object", "required": ["task"], "properties": {
   "agent":   {"type": "string", "enum": ["..."], "description": "Which agent does the work: <name>: <description>; …"},
   "task":    {"type": "string", "description": "What to do and what to report, self-contained: the agent sees nothing of your context."},
   "session": {"type": "string", "description": "Optional. A session id from an earlier ask or delegate, to continue that conversation."}}}}
```

- It creates a task row like `delegate`, runs the target, and returns
  when the task ends: `{"task_id", "session", "status", "result",
  "truncated"}`, with `result` cut at `result_max_chars`.
- It never leaves a notice: the result is the tool result.
- The wait is bounded by the target's `timeout` and by the caller's own
  deadline, whichever comes first. When the wait ends first, the target
  run is stopped and the task fails with "timed out".
- A seated agent that calls `ask` keeps its turn open for the whole wait.
  A wait longer than the room's `background_after` hands the run to the
  background like any long run; `Steer` stays refused for native runs.

**`get_delegate_result`** and **`cancel_delegate`** are unchanged and
cover tasks started by either tool.

**Depth.** Each run carries its chain depth on the context. The first
agent in a chain is depth 1. `delegate` and `ask` refuse with an error in
the tool result when the target would exceed `max_depth`. The startup
cycle check makes the chain finite; `max_depth` keeps it short.

### Workspace tools

Modelled on pi's. Every call runs as a command through the agent's `exec`
prefix: roomd appends `sh -c <script>` to the prefix and runs it, so the
command executes wherever the prefix puts it (a container, another user
through `sudo -u`, a `bwrap` sandbox). The prefix is required so that a
tool call never runs with roomd's own user, which can read the
deployment's tokens and keys. Every command starts in `workdir`.

| Tool | Parameters | Does |
|---|---|---|
| `read` | `path`, `offset` (line, from 1), `limit` (lines, default and maximum 2000) | Returns those lines, numbered, and the file's line count. |
| `write` | `path`, `content` | Writes the file, creating parent directories; content goes on stdin. |
| `edit` | `path`, `old`, `new` | roomd reads the file through `exec`, replaces `old`, which must occur exactly once, and writes it back. Errors name the number of matches. |
| `bash` | `command`, `timeout` (default 2m, maximum the agent's `timeout`) | Runs the command; returns exit code, stdout and stderr. |

- Output over `output_max_chars` (default 16000) keeps the first and the
  last part, with a line saying how much was cut.
- A tool result is the only place a command's output enters the model's
  context.
- Prefixes that re-parse their arguments as a shell line (`ssh`) are not
  supported in v1; see "Open questions".
- `fetch` and `search` (below) are in the same package but run in roomd's
  own process, without `exec`.

### Web tools

| Tool | Parameters | Does |
|---|---|---|
| `fetch` | `url`, `offset` (character, from 0) | GETs an http(s) URL and returns its final URL, status, content type and text. HTML becomes text in roomd: scripts, styles and the head are dropped, block elements end lines, and a link keeps its target as `text (url)`. Other `text/*`, JSON and XML bodies are returned as they are; any other content type is an error naming it. |
| `search` | `query`, `count` (default 5, most 10) | Asks the search API configured under `search` and returns the results, numbered, as title, URL and snippet. |

- They need no `exec`: they run no command and read nothing on the host.
  `exec` and `workdir` stay required only with `read`, `write`, `edit`
  and `bash`.
- `fetch` connects only to public addresses. Its dialer refuses loopback,
  private (RFC 1918 and fc00::/7), link-local, CGNAT (100.64.0.0/10),
  unspecified and multicast addresses after DNS resolution, for every
  redirect as well, and it ignores proxy environment variables. This keeps
  a model, or a page that instructs it, away from the services on roomd's
  host and network (Hermes, Hindsight, Phoenix, the homeserver). Work on
  those goes through `bash`, under the `exec` prefix.
- `fetch` reads at most 5 MiB of a body, follows at most 5 redirects and
  gives up after 30 seconds. Text over `output_max_chars` is cut at that
  length, and the result names the `offset` that continues it; a call with
  `offset` fetches the page again.
- `search` asks one of two backends, chosen by the top-level `search`
  block (the key or sign-in is the deployment's, not an agent's):

  ```yaml
  search:
    api: chatgpt                # the default
    provider: chatgpt           # a provider with api: responses
    model: "<model id>"
  # or
  search:
    api: brave
    base_url: https://api.search.brave.com/res/v1   # default
    key_env: ROOMD_SEARCH_KEY
  ```

  - `api: chatgpt` sends one Responses call per search, apart from the
    agent's own model: a developer message asking for a short cited
    answer, the query as the user message, the hosted
    `{"type": "web_search"}` tool with `tool_choice: required`, and
    `include: ["web_search_call.action.sources"]`. The results are the
    answer's `url_citation` annotations (title, URL, the answer text around
    the citation as snippet) followed by the `web_search_call` sources not
    already cited, with OpenAI's `utm_source=openai` removed. The answer
    itself is returned after the results, marked as written by the search
    model. A response without a `web_search_call` is an error. With a
    ChatGPT sign-in this uses the subscription's limits, shared with every
    agent on that provider; it works the same when the calling agent has
    fallen back to another provider.
  - `api: brave` calls the Brave Search API (`GET {base_url}/web/search`,
    key in the `X-Subscription-Token` header) and returns its results.
  - `internal/tools` holds the formatting and the Brave client; it does not
    import `native`, so `cmd/roomd` hands it the ChatGPT searcher through
    the `tools.Searcher` interface.

  An agent that lists `search` needs this block; its provider or key is
  resolved at startup.

## Sessions

A session is one conversation between a caller and a target agent. It
generalises the task's `worker_sid` and `follow_up_of`.

```sql
CREATE TABLE sessions (
  id          TEXT PRIMARY KEY,   -- s_<n>, short so the model copies it reliably
  caller      TEXT NOT NULL,      -- the agent that opened it
  agent       TEXT NOT NULL,      -- the agent that works in it
  backend_sid TEXT NOT NULL,      -- the id the backend keeps history under: s_<n>-<unix time>
  created_at  INTEGER NOT NULL,
  used_at     INTEGER NOT NULL
);
```

The `tasks` table gains `session_id` and `mode` (`delegate` or `ask`) and
loses `follow_up_of` and `worker_sid`.

- `delegate` or `ask` without `session` opens a new session; with it, the
  task runs in that session and the target keeps its earlier context.
- A session belongs to its caller: another agent naming it gets an
  error. Naming a session whose task is still running gets an error.
- `agent`, when given with `session`, must match the session's agent.
- A native target keeps the history in `native_messages` under
  `backend_sid`, with the same truncation rules as a seated session; a
  Hermes target gets `backend_sid` as its Hermes session id. The creation
  time in `backend_sid` keeps a new database from continuing an old
  Hermes session.
- Sessions unused for 30 days are deleted with their history.

A seated agent that is delegated to (phase 6) works in a task session
separate from its room sessions. Its room self does not see that work,
and the task session does not see the room. The two never share a key in
`native_messages`: a task session's history is under its `backend_sid`
(`s_<n>-<unix time>`), a room session's under the room's session id.

## Headless runs

A headless native agent's system message is built once at startup and is
byte-identical on every call:

```
<prompt_file>

<instructions_file>

<tool block: fixed text in the binary>
```

The tool block states:

- The input is a task from another agent. The final message is the
  report that agent receives: what was done, what was found, what is
  left. Tool output stays here; the report says what it showed.
- When the task needs a decision only the requester can make, stop and end
  the report with one line `NEEDS_INPUT: <one concrete question>`.
- Long output is cut; read files in parts with `offset` and `limit`.

The run's input is the task text and the line naming who asked, as for a
Hermes worker today. `max_tool_rounds` bounds the run; a run that reaches
it with text completes with a note that the report is unfinished, as
today. A headless run lives in roomd's process: after a restart its task
becomes `lost` and the caller gets the usual notice (for `delegate`) or
nothing (for `ask`, whose caller's run ended with the restart).

## Providers

- `api: chat` is today's client (`/chat/completions`).
- `api: responses` is a second client for the Responses API, as Codex
  CLI sends it to the ChatGPT backend. Its request shape, headers and
  endpoint follow Codex CLI's source (see phase 5 below).
- `auth: chatgpt` reads the access token, refresh token and account id
  from `token_file`. Before a token expires, roomd refreshes it and writes
  the file back (write to a temporary file, then rename). One provider
  entry owns one token file, so two agents never refresh the same token
  at once. The file is created once with `codex login` on a machine with
  a browser and copied into the deployment; `deploy/data/` is git-ignored.
- `token_file` is the one exception to "secrets reach roomd only through
  `*_env` keys": a refresh token changes when used, so it cannot live in
  an environment variable. AGENTS.md and the README state the exception
  in the same commit.
- `fallback`: when the primary call fails with a rate limit (HTTP 429) or
  an authentication error, the same request goes once to the fallback
  provider and model, and the `llm` span records `roomd.fallback=true`.
  The fallback is used for that one call; the next call tries the primary
  again.

Using a ChatGPT subscription from a harness other than Codex is not
covered by a published OpenAI policy. The deployment has one human user,
on a self-hosted homeserver. `fallback` keeps the bots running if the
subscription stops working.

## Tracing

- A headless native run is a `native.run` span under its `task` span,
  as `hermes.run` is today, so its `llm` and `tool` spans are visible in
  Phoenix without the Hermes plugin.
- An `ask` task is a child of the `ask` tool span: the caller waits for it,
  so it belongs inside the caller's trace.
- A `delegate` task stays a root span with the delegate tool span's ids,
  as today.
- Every `task` span records `roomd.session_id` and `roomd.depth`.

## Phases

Each phase ends with `mise run test` green and a deploy that changes
nothing the user sees, except where the phase says otherwise.

**1. The contract package.** `internal/agent` with `Run`, `Image` and the
`Backend` interface; `hermes`, `native`, `tasks` and `room` use them;
depguard rules on. No behaviour change. Done: `room.Runner` became
`agent.Backend` and `room.Bot.Hermes` became `Bot.Backend`; `tasks.Runner`
stays, as `agent.Backend` without `Steer`. The error sentinels moved too,
so their messages read "no reply" and "steer refused" without the
"hermes:" prefix.

**2. One config shape.** `providers`, `agents`, `seat`, `delegation`;
the conversion from the old shape; README.md and
`deploy/roomd.example.yaml` rewritten. Tests: the old and the new example
configs load to the same agents; each validation rule above has a failing
config. No behaviour change. Done, with these decisions beyond the text
above:

- Key placement: tools, delegation and task settings sit on the agent, not
  in `native` (see "Configuration").
- Every validation rule is checked now, `delegates_to` cycles included.
  A config that uses a feature of a later phase is refused at startup with
  an error naming the phase: a native agent without a seat, a workspace
  tool or `exec`/`workdir` (3), `ask` (4), `api: responses`, `auth`,
  `fallback` (5), a seated agent named in `delegates_to` or given
  `instructions_file`/`timeout` (6).
- A seated agent with `delegate` lists `get_delegate_result` and
  `cancel_delegate` too: the native runner offers the three together.
- A headless agent needs `instructions_file`; `description` is required
  only for an agent some `delegates_to` names, as the rule says (today's
  workers always needed one).
- `max_depth` must be at least 2. With seated agents delegating only to
  headless Hermes agents, every chain is 2 deep, so it has no effect until
  phase 4.
- Agent names follow `[a-z][a-z0-9_]{0,31}`; bot keys could start with a
  digit before.
- The conversion names each native bot's provider after the bot. A worker
  and a bot with the same name fail, since both become one agent. The old
  shape's errors name the converted keys (`agents.<name>.seat.mxid`, not
  `bots.<name>.mxid`).
- The internal names stay until their phases: `tasks.Worker`,
  `native.WorkerInfo`, the `delegate` tool's `worker` and `follow_up_of`
  properties (renamed in phase 4, except `tasks.Worker`).

**3. Headless native agents.** `internal/tools` with `read`, `write`,
`edit`, `bash` over `exec`; the headless prompt; `backend: native`
without a seat as a delegation target. Tests run the tools with `exec: [env]`
(the command runs locally) in a temporary directory, and a full task
against the fake model server. Done when a delegated task runs
end to end on a native `general` beside the Hermes one.

Done, with these decisions beyond the text above:

- `internal/tools` imports only `agent` from roomd (a depguard rule). It
  describes its tools with `agent.ToolSpec`; `native` takes them through
  its own `Workspace` interface, so `native` does not import `tools`.
- Every command is `exec… sh -c <script>`, the script starting with
  `cd -- '<workdir>' || exit 1`. Paths are single-quoted into the script;
  `write` and `edit` send content on stdin. `bash` runs in its own process
  group, killed as a whole when its timeout passes.
- `workdir` is optional and must be absolute (it is a path where `exec`
  runs, not relative to the config file). `output_max_chars` is an agent
  key beside `exec` and `workdir`, default 16000, at least 1000; all three
  are refused without a workspace tool. roomd checks at startup that
  `exec`'s program is on its PATH.
- `read` does not keep head and tail: it returns whole lines up to the
  `output_max_chars` budget and names the `offset` that continues, since
  a cut in the middle of a file is useless for reading. A file with a NUL
  byte in its first 8000 bytes is refused as binary; files over 16 MiB are
  refused by `read` and `edit`.
- `bash`'s `timeout` is in seconds. Its cap is the agent's `timeout` for a
  headless agent and `hermes_timeout` for a seated one. A non-zero exit
  code or a timeout is a result; a tool call that did nothing (bad
  arguments, a missing file, an edit without exactly one match) returns
  `{"error": …}` to the model, as the delegation tools do.
- `max_tool_rounds` defaults to 40 for a headless agent (4 with a seat).
- A seated native agent may list workspace tools; they get no text in its
  system message.
- The task block is one text for every headless agent, whatever tools it
  has. It lives in `internal/native` (`headless`).
- Native run ids carry the runner's start time (`native-<boot>-<n>`), so
  after a restart a task that followed an old run gets "run not found" and
  ends `lost`, and can never follow a new run with the same number.
- `deploy/rules/worker-prompt.md` is a committed generic `prompt_file` for
  a headless worker; `deploy/rules/worker.md` serves as its
  `instructions_file`, as for the Hermes worker.
- No pi code or text was copied, so no licence notice is needed.

**4. Sessions and `ask`.** The `sessions` table, `session` on both tools,
`ask`, `max_depth`, the cycle check. Tests: a continued session keeps its
history; a foreign or running session is refused; `ask` returns the
result as the tool result and leaves no notice; a chain deeper than
`max_depth` is refused; a cyclic config fails to load.

Done, with these decisions beyond the text above:

- `sessions` has an `n INTEGER PRIMARY KEY AUTOINCREMENT` beside `id`
  (`UNIQUE`), as `tasks` has, so a pruned session's number is never
  reused and an old id in a model's context cannot reach a newer session.
- `tasks` also renames `worker` to `agent` and gains `depth` (the working
  agent's place in the chain), so a task span followed again after a
  restart still records `roomd.depth`. The `bot` column keeps its name and
  holds the caller, which may be a headless agent.
- The migration runs once, in one transaction, when `tasks` still has
  `worker_sid`: each distinct `worker_sid` becomes a session of that
  task's bot and worker, numbered in the order of its first task, with
  `worker_sid` kept as `backend_sid` (so a continued session still reaches
  its native history or Hermes session), `created_at` and `used_at` from
  its first and last task. Every task keeps its id, status, result, run
  and notice state, with mode `delegate` and depth 2.
- The running-session check is inside `CreateTask`'s transaction, so two
  concurrent calls on one session cannot both start.
- The Manager puts a `RunMeta` on every run it starts, with the working
  agent as `BotKey` and the chain's room and request, and the depth
  (`tasks.WithDepth`). A headless agent's `ask` tasks are filed under it,
  in the chain's room, and its target's input line reads "Requested by
  the agent <name>, working on a task for <first agent>."
- `delegate` and `ask` share one request shape; `agent` is never
  required in the schema (it may be left out with `session`), and leaving
  it out with several targets and no session is refused in the tool
  result.
- An `ask` polls its task at `poll_every`, like a delegated task, so it
  returns up to one poll interval after the task ends. The caller's
  deadline reaches it as cancellation: the room stops a seated run at
  `hermes_timeout`, the Manager stops a headless run at its `timeout`,
  and either ends the run's context. A cancelled ask task returns status
  `cancelled` to the waiting call.
- After a restart, an `ask` task still running is stopped (best effort)
  and ends `lost` with no notice.
- `max_open_tasks` counts tasks from both tools, per caller.
- The seated harness block has a `delegate` part and an `ask` part, each
  present when the agent has that tool. The headless task block is
  unchanged except that it says the requester's answer arrives as the
  next task in the same conversation. A `<task-notice>` names its task's
  session, so the model can continue it.
- Sessions unused for 30 days are pruned at startup beside the native
  histories (`PruneSessions`), with the native history kept under their
  `backend_sid`, unless a task of the session is still running.
- The internal name `tasks.Worker` stays for an agent tasks run on; the
  tool properties, `transcript.Task.Agent`, `native.AgentInfo` and
  `ResultView.Agent` use "agent".

**5. Responses API and ChatGPT sign-in.** The second client, token
refresh, `fallback`. Tests against a fake Responses server and a fake
token endpoint: refresh before expiry rewrites the file; a 429 goes to
the fallback once.

Done, with these decisions beyond the text above:

- The OAuth details come from the open-source Codex CLI (`codex-rs/login`,
  `codex-rs/codex-api`), read in December 2026: refresh at
  `https://auth.openai.com/oauth/token` with a JSON body `{client_id,
  grant_type: refresh_token, refresh_token}` and client id
  `app_EMoamEEZ73f0CkXaXp7hrann`; requests to
  `https://chatgpt.com/backend-api/codex/responses` (the default
  `base_url` with `auth: chatgpt`) with `Authorization: Bearer`,
  `ChatGPT-Account-ID`, `OpenAI-Beta: responses=experimental` and
  `originator: roomd`. pi's implementation was read as a second reference.
  No code or text was copied from either, so no licence notice is needed.
- `token_file` is Codex CLI's `auth.json` as it is, so `codex login` makes
  it with no conversion. The access token's expiry and the account id
  come from its JWT claims (`exp`, `https://api.openai.com/auth` →
  `chatgpt_account_id`) when `tokens.account_id` is absent. roomd refreshes
  5 minutes before expiry (Codex's window) and after a 401, then sends the
  call once more. When a refresh fails while the old token is still valid,
  the old token is used. The file is rewritten with every key it had, plus
  `last_refresh`; a file replaced on disk is read again on the next call.
  Refresh errors name the endpoint's error code, never its body, which may
  echo a token.
- One `ChatGPTAuth` per provider, shared by every agent on it; two
  providers naming the same `token_file` fail at startup. A missing token
  file or one without a refresh token fails at startup (not in `-check`,
  which runs where the file does not live). The deploy never copies the
  file: the host's copy is the live one.
- One Responses client serves both `auth: chatgpt` and an API key
  (`key_env`, `base_url` required). It always streams and sends `store:
  false`, because the ChatGPT backend requires both, and reads the final
  `response.completed` event, with the output of the
  `response.output_item.done` events. The system message is a developer
  message at the start of `input`, not `instructions`, as Codex CLI and pi
  send it, so the prefix stays cacheable. The run's session id is
  `prompt_cache_key`. Reasoning items are not requested or kept between
  calls: the stored history stays in the chat shape, so a session moves
  between `api: chat` and `api: responses` (and to a fallback on another
  API) unchanged.
- `fallback` stays on the agent's `native` block as `{provider, model}`, as
  the configuration above has it, since a model id belongs to one provider.
  It is one hop: the fallback has no fallback, so the only cycle possible
  is a fallback to the agent's own provider and model, which validation
  refuses. A fallback to the same provider with another model is allowed
  (it helps with a per-model rate limit, not with an auth error).
- Fallback triggers: HTTP 429, 401 and 403; an error code
  `rate_limit_exceeded`, `usage_limit_reached`, `usage_not_included` or
  `insufficient_quota` with any status or inside the event stream
  (`response.failed`); and a token that cannot be refreshed (`ErrAuth`).
  A call cancelled by Stop is not retried. The fallback call's `llm` span
  has `roomd.fallback=true`; both spans are recorded.
- `native.Model` is the interface a run calls: `Client` (chat),
  `ResponsesClient` and `Fallback`. The fakes are
  `internal/native/responsestest`: the Responses API as an event stream,
  and the token endpoint.

**6. Delegating to seated agents.** A seated agent as a `delegates_to`
target, working in a task session with its persona and a task harness
block instead of the room rules.

Done, with these decisions beyond the text above:

- **Native only.** A seated agent named in a `delegates_to` needs
  `backend: native`. A Hermes profile keeps one memory (and skills) for all
  its sessions, so its room self would read the task work; roomd cannot
  keep the two apart there.
- **A second runner.** roomd builds two `native.Runner`s for such an agent
  from the same config: the room runner, as before, and a task runner
  registered with the Manager as its `tasks.Worker` (`native.Options`
  `SeatedTask`). Both share the provider, model, sampling, `history` and
  `max_tool_rounds` (no separate key for task runs; the 4-round seated
  default applies to both).
- **Prompt.** The task run's system message is the persona
  (`prompt_file`), its `instructions_file` in place of the room's rules
  (required for a seated target; `deploy/rules/task.md` is a committed
  generic one), the headless task block unchanged, and a seated part
  (`seatedTask` in `internal/native`) saying that the conversation is apart
  from its rooms and the report goes to the asking agent. Nothing in it is
  templated: `{{name}}` and `{{user}}` are filled only in room rules. The
  input is the task text and the usual "Requested by" line, as for a
  headless agent.
- **Invisible in the room.** A task run is a run in the Manager like any
  other task: no Matrix post, no typing, no turn and no turn lock, so the
  agent may speak in its rooms while one of its task runs goes on.
- **Tools.** The task runner offers the agent's `tools` without
  `delegate` (a task run has no later turn to receive a notice), with
  `get_delegate_result` and `cancel_delegate` only beside `ask`. The room
  runner keeps all of them. A `bash` call in a task run is capped by the
  agent's `timeout` (default 30m once some `delegates_to` names it); in a
  room run by `hermes_timeout`.
- **Memory and notices.** A task run has no Hindsight recall, and nothing
  of it is retained: recall and retain belong to the room layer, which a
  task run never passes through. Its own `ask` tasks never leave notices,
  so its room self receives nothing from task work. The delegated task's
  notice goes to its caller as for any task.
- **Identity, depth and cycles.** Tasks a seated agent's task run starts
  are filed under the agent's name (one `bot` value for both selves), so
  they count against one `max_open_tasks`, and `get_delegate_result` and
  sessions belong to the agent, not to one self. Its asks name it by its
  display name in the target's input line (`tasks.Worker.Display`).
  `max_depth` and the cycle check treat seated agents exactly as headless
  ones: a delegation edge is per agent, so Eve → Ada → Eve is a cycle even
  though the second Eve would be a task run.
- `instructions_file` and `timeout` on a seated agent that no
  `delegates_to` names are refused at startup.

**7. Hermes workers retired.** The remaining Hermes workers move to native
agents, one at a time, each kept switchable by one line until the native
one has run for a while. The Hermes worker `general` ran its terminal on
the host as the deployment's own user, and its tasks were host checks
(`df`, `lsblk`), files and web lookups. Its native replacement:

- adds the web tools (`fetch`, `search`) above, so a lookup needs no
  `curl` from `bash`;
- runs `read`, `write`, `edit` and `bash` as a dedicated unprivileged host
  user through `exec: [sudo, -n, -u, <user>, --]`, with a sudoers rule that
  lets roomd's user run commands as that user only. The user sees the host
  as any local account does (disk usage, block devices, system units,
  world-readable files, `/tmp`) and cannot read roomd's config, its env
  file or its database, or use Docker.

When no Hermes agent is left in the config, a later change removes
`internal/hermes` and the `hermes` blocks and gives `hermes_timeout`, which
also bounds native runs, a name that does not mention Hermes.

Phase 5 of native-backend.md (persona tuning) touches only the seated
agents' prompts and can run before, between or after these.

## Open questions

- **`ssh` as `exec`.** It joins its arguments into one shell line on the
  remote side, so the appended script needs quoting there and nowhere
  else. Either a `remote: ssh` mode that quotes, or a small agent on the
  remote host that reads the script from stdin.
- **Skills.** A directory of Markdown files whose names and one-line
  descriptions go into the tool block, read with `read` when the task
  needs one. Nothing in the prompt asks the agent to read them all.
- **Compaction.** Headless sessions with many tool rounds grow faster than
  room sessions. Truncation at a user message may cut a task's whole
  history; a summary of the dropped part may be needed for long sessions.
- **Telling the room self about task-session work.** Phase 6 keeps the
  two fully apart: the room self is told nothing. A later change could
  add a line to its next turn, or retain task reports into its memory.

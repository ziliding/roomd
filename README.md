# roomd

roomd puts several AI characters, each a Matrix bot account, into group
rooms and decides who speaks when. Deterministic code, not the models,
decides who speaks and what each bot sees. A bot runs only on its turn, on
one of two backends:

- **`hermes`**: a Hermes Agent profile, called through the Hermes Runs API.
  Hermes keeps the session history.
- **`native`**: a model endpoint roomd calls itself (Chat Completions or the
  Responses API), with history, tools and delegation kept by roomd.

```
Alex (Element X) ──► Matrix room ◄── roomd ── 1. decide who speaks (or nobody)
                                       │      2. build that bot's attributed delta (+ recalled memory)
                                       ▼
                    hermes: POST /p/<profile>/v1/runs    or    native: provider + roomd's tool loop
                                       │
                    roomd posts the reply as that bot (roomd's own device for it)
```

`deploy/roomd.example.yaml` documents every config key. This README explains
the behaviour behind them.

## Who speaks

Only messages from the configured `user` start a turn chain. A user message
is **owed** a reply by a set of bots; whenever nobody is generating, the
decider (router or turn rules) picks the next one from that set.

| The user's message | Who owes a reply |
|---|---|
| names bots ("Cleo and Ada, thoughts?") | each named bot |
| addresses the group (a `group_words` entry: "everyone", "大家", …) | every bot |
| names nobody | router on: whoever it plans (nobody for "ok", "thanks"); router off: one random bot |

- **Owed replies are always delivered.** A bot that stays silent, fails or
  hands its run to the background has met its obligation.
- **Then the bots may talk among themselves**, at most `max_bot_turns`
  times until the user speaks again. A silent bot ends the exchange.
- **Mentions** (display names, `@handles`, Matrix ids, pills,
  `m.mentions`) are hints, not triggers.
- **The user interrupts.** A new user message resets the counters; a reply
  already being generated still posts.
- **Silence.** A reply that is only a silence marker (`[SILENT]`,
  `NO_REPLY`, `(silent)`, `🔇`, `.`, `…`) posts nothing.

### The router (optional)

With `router.enabled`, a cheap model on a provider with `api: chat` answers
with a plan:

```json
{"addressed_to": ["Ada"] | "all" | "user" | "none",
 "user_question_pending": false, "plan": ["Cleo", "Ada"], "reason": "a few words"}
```

It sees the last `router.window` messages, each character's `blurb`, who
still owes a reply, who is busy, and who has spoken recently. Code keeps the
rules: named bots answer without a call; a group address makes every bot
owe a reply; the model can order owed bots but never drop one; unknown and
busy names are dropped; a failed call falls back to the turn rules.
`user_question_pending` only stops bot-to-bot talk. Write real blurbs: they
are all the router knows about each character.

With `router.log_file`, every call is appended as one JSON line, and
`cmd/routereval` replays labelled lines against candidate models (see
[evals/README.md](evals/README.md)).

## What a bot sees

- **Instructions:** the room's rules file with `{{name}}`, `{{user}}` and
  `{{others}}` filled in. They are byte-identical on every call, so the
  prompt cache stays warm.
- **Input:** only what that bot has not seen yet, one
  `<msg from="Cleo">…</msg>` per message. Speakers come from the Matrix
  `sender`, mentions become `(to Ada)`, text is escaped, and the bot's own
  messages are left out. Recalled memory, task notices and a status line
  (who is busy with what) follow the messages.
- **Reply cleanup:** roomd unwraps a reply wrapped in `<msg>`, drops lines
  written for other speakers and echoed `Name:` labels, and posts with an
  empty `m.mentions`, so replies ping nobody.

State lives in SQLite (`state_db`): the transcript, a per-bot cursor and
the session generations. After a failed call the cursor stays put, so the
same delta is offered again. A Hermes bot's session id is
`grp-<roomhash>-<bot>-g<N>`.

## Images

- **Images you post** reach the bots as real images: on a bot's next turn
  roomd downloads each one (encrypted ones too) and attaches it to the
  input. At most 4 images per run, scaled to 1568 px and re-encoded as JPEG
  when large. If the model refuses them, the turn is retried with a note in
  their place. The transcript records `[image: name] caption`, never the
  data.
- **Images a bot posts** go out as `m.image` events. roomd recognises
  inline `![image](data:image/…)`, `MEDIA:/path` tags and bare absolute
  image paths. It reads a file only inside `media_dirs` (a regular image
  file of at most 10 MB); with no `media_dirs` it reads no files. A path
  that cannot be sent becomes "(image could not be sent)".
- Long text is split below Matrix's 64 KB event limit.

## Long runs

- **Hand-off.** A run still going after the room's `background_after`
  (default 20s) continues in the background: the notifier posts "Ada is
  working on it…", the bot is **busy** in that room, and the chain goes on.
- **Busy bots are skipped** by the router and the turn rules, and the other
  bots see a status line saying who is working on what.
- **The result** posts as a Matrix reply to the request once the floor is
  free. The others may react to it, under `max_bot_turns`.
- **Failure.** A run that fails or exceeds `hermes_timeout` gets a short
  notice; the request stays in the bot's next delta.
- **Steering (Hermes only).** A message naming a busy Hermes bot is steered
  into its running task; the bot acknowledges it with ✓. A message the run
  never read reaches the bot in its next delta instead.
- After a restart, a Hermes run left in the background is not posted.

## Native agents

An **agent** is any entry under `agents:`. One with a `seat` is a bot in
rooms; one without a seat is **headless** and only runs tasks delegated to
it. Agent names match `[a-z][a-z0-9_]*`.

A seated native bot works like a Hermes bot (same turns, delta, memory and
commands), with these differences:

- **System message:** `native.prompt_file` (the persona), then the room's
  rules, then, with delegation tools, a fixed block explaining them.
- **History:** roomd stores each completed turn (input, tool calls,
  results, reply). At `history.max_messages` the oldest are dropped down to
  `history.drop_to`. A failed turn stores nothing. Sessions idle for 30
  days are deleted at startup.
- **Images:** sent to the model with `vision: true`, otherwise replaced by
  notes.
- **No steering:** a message sent during a turn arrives on the next turn.

### Providers

`native.provider` names an entry under `providers:`:

- `api: chat` (default): `{base_url}/chat/completions`, any
  OpenAI-compatible endpoint, key in `key_env`.
- `api: responses`: `{base_url}/responses`, streamed with `store: false`,
  with `key_env` or with `auth: chatgpt` (a ChatGPT subscription).

History is stored in one shape, so an agent can switch providers and keep
its sessions. The router and the summary model need `api: chat`.

**Fallback:** `native.fallback: {provider, model}` gets the same call once
after a rate limit (429, quota errors) or an authentication error
(401/403, failed refresh). The next call tries the primary again.

**ChatGPT sign-in** (`auth: chatgpt`): `token_file` holds the `auth.json`
that `codex login` writes. roomd refreshes the access token before it
expires and after a 401, and writes the file back in place, so it is the
one secret roomd reads from a file. One provider owns one file, and the
deploy never copies it (an older copy holds a spent refresh token). Make it
once, with a login of its own:

```bash
export CODEX_HOME=$(mktemp -d)
codex login -c cli_auth_credentials_store=file   # --device-auth without a browser
ssh homelab 'mkdir -p ~/.config/roomd/data'
scp "$CODEX_HOME/auth.json" homelab:.config/roomd/data/chatgpt-auth.json
rm -rf "$CODEX_HOME"
```

then set `token_file: data/chatgpt-auth.json`. When the refresh token is
rejected, calls fail with an error saying to sign in again. Running bots on
a ChatGPT subscription is not covered by a published OpenAI policy;
`fallback` keeps them running if it stops working.

### Delegation

An agent's `tools` list grants roomd's tools. The delegation tools hand
work to the agents in its `delegates_to`:

| Tool | Does |
|---|---|
| `delegate` | Starts a task and returns `{task_id, session, status}` at once; the bot answers and the room goes on. Seated agents only, listed with `get_delegate_result` and `cancel_delegate`. |
| `ask` | Starts a task and waits for the report (cut to `delegation.result_max_chars`). Any native agent. |
| `get_delegate_result` | A task's status and full report. |
| `cancel_delegate` | Stops a running task. |

- **Workers** get the task text, one line naming who asked, and their
  `instructions_file` (`deploy/rules/worker.md` is a starting point). With
  several workers the model picks one by its `description`.
- **Sessions.** Every task runs in a session (`s_4`). Passing `session`
  continues it with the earlier tasks in context. A session belongs to the
  agent that opened it. Sessions unused for 30 days are deleted.
- **Notices.** When a delegated task ends, a `<task-notice>` with the report
  (cut to `delegation.result_inline_chars`) goes into the bot's next turn;
  if the room is idle, the bot gets a turn of its own to report.
- **Questions back.** A worker that needs a decision ends its report with
  `NEEDS_INPUT: <question>`; the bot asks the user and continues the same
  session with the answer.
- **Chains.** A worker with `ask` can delegate further.
  `delegation.max_depth` (default 3) caps the chain, and `delegates_to` may
  not form a cycle.
- **Restarts.** roomd polls running Hermes tasks again after a restart; a
  task it can no longer follow, including every running native task, ends
  as `lost`.
- **Seated workers.** A seated native agent can also be a worker (give it a
  `description` and an `instructions_file`; `deploy/rules/task.md` is a
  starting point). Its tasks run on a separate runner with sessions apart
  from its rooms: they post nothing, recall and retain no memory, and its
  room self never sees them. Hermes agents cannot be seated workers, because
  a profile keeps one memory for all its sessions.

### Workspace tools

Any native agent can list these, usually a headless one:

| Tool | Does |
|---|---|
| `read` | Numbered lines `offset` to `offset+limit-1` (at most 2000). |
| `write` | Writes a whole file, creating parent directories. |
| `edit` | Replaces `old` with `new`; `old` must occur exactly once. |
| `bash` | Runs `sh -c`; returns exit code, stdout and stderr. `timeout` defaults to 120 s. |
| `fetch` | GETs a public http(s) URL and returns its text (HTML converted to text). |
| `search` | Web search through the top-level `search` block (`api: chatgpt` or `api: brave`). |

- **`read`, `write`, `edit` and `bash` run through `exec`**, an argv prefix
  that is required with any of them, because roomd's own user can read the
  deployment's secrets: for example `[sudo, -n, -u, roomd-worker, --]` or
  `[docker, exec, -i, roomd-sandbox]`. Each script starts with `cd` to
  `workdir`. Prefixes that re-parse their arguments as a shell line (`ssh`)
  are not supported.
- **`fetch` and `search` run inside roomd.** `fetch` refuses loopback,
  private, link-local, CGNAT (including Tailscale) and multicast addresses,
  also on redirects, and ignores proxy variables.
- Tool output over `output_max_chars` (default 16000) keeps its head and
  tail. A run makes at most `native.max_tool_rounds` model calls (default 4
  seated, 40 headless).
- A seated agent's workspace tool output enters its persona's context; keep
  seated agents to the delegation tools unless you want that.

A headless helper in a container:

```yaml
agents:
  general:
    description: "General helper: look things up, read and change files, run commands."
    backend: native
    native: {provider: main, model: "<model id>", prompt_file: rules/worker-prompt.md}
    instructions_file: rules/worker.md
    tools: [read, write, edit, bash, fetch, search]
    exec: [docker, exec, -i, roomd-sandbox]
    workdir: /work
search: {provider: chatgpt, model: "<model id>"}
```

Or, to let it see the host as an ordinary local account, run it as a
dedicated user with `exec: [sudo, -n, -u, roomd-worker, --]`:

```sh
sudo useradd --create-home --shell /bin/bash roomd-worker
echo '<roomd user> ALL=(roomd-worker) NOPASSWD: ALL' | sudo tee /etc/sudoers.d/roomd-worker
sudo chmod 440 /etc/sudoers.d/roomd-worker
chmod 700 ~/.config/roomd   # keep roomd's config unreadable to it
```

sudo does not run under systemd's `NoNewPrivileges=yes`, so
`deploy/roomd.service` leaves that and `PrivateTmp=yes` off; turn them back
on when no agent's `exec` uses sudo.

Designs: [docs/design/native-backend.md](docs/design/native-backend.md),
[docs/design/agents.md](docs/design/agents.md).

## Commands

Only the user can run commands, and the bots never see them. Use `!`
(Element blocks unknown `/` commands); `/reset`, `/explain` and `/continue`
also work.

- **`!reset`:** every bot in the room starts a fresh session.
- **`!explain [name]`:** the named bot, or the last speaker, explains in
  plain words what is going on and what it wants from the user.
- **`!continue [n]`:** after the bots stopped at `max_bot_turns`, up to `n`
  more bot-to-bot replies (default `max_bot_turns`, at most 20). When the
  bots hit the cap, the notifier adds a ⏩ reaction to the last bot
  message; adding ⏩ yourself runs `!continue`.

## Optional features

### Check-ins

With `check_in.enabled`, a room quiet for `after` (default 3h, ± `jitter`)
gets a message from a random free bot, never the last speaker, outside
`quiet_hours` (read in `timezone`). The bot may reply `[SILENT]`. The
others may react under `max_bot_turns`. After `max_unanswered` check-ins in
a row (default 2) without a word from the user, roomd waits for the user.

### Group memory

With `memory.enabled`, roomd keeps a Hindsight bank of past group chats
(default `roomd-group`). Only roomd reads and writes it.

- **Recall:** at most once per user message, results above
  `recall.min_score` go into the input as a
  `<memory source="past group chats">` block. Errors mean no memory, never
  a failed turn.
- **Retain:** after `retain.idle_minutes` of quiet or a `!reset`, roomd
  writes one document per conversation: a summary by the summary model
  (`retain.summary`, defaulting to the router's provider and model) or the
  transcript. Short conversations and ones without a user message are
  skipped.
- A Hermes profile's own memory provider still saves group turns. They are
  tagged `platform: api_server` with session ids starting `grp-`.

```bash
ssh homelab 'curl -s localhost:8888/v1/default/banks/roomd-group/documents | jq'
ssh homelab journalctl --user -u roomd | grep 'memory:'
```

Delete a wrong memory with
`DELETE /v1/default/banks/<bank>/documents/<document_id>`.

### Tracing

With `tracing.enabled`, roomd exports OpenTelemetry spans over OTLP/HTTP to
`<tracing.endpoint>/v1/traces` with OpenInference attributes, for Phoenix
or any OTLP collector:

```
roomd.turn        one bot turn: room, bot, trigger, input, reply, outcome
├─ native.run     ├─ llm (one model call)   └─ tool (one tool call)
└─ hermes.run

task              a delegated task: a root span linked to the delegate call
                  (a child of the ask tool span for ask); session, depth
├─ worker.poll
└─ native.run / hermes.run
```

Spans hold the full conversation text. Phoenix drops span links, so a
`task` span also carries `roomd.delegate.trace_id` and
`roomd.delegate.span_id`.

### Encrypted rooms

With `encryption.enabled`, every bot holds an encryption device (the
device of its access token) and works in end-to-end encrypted rooms. Keys
live in `<store_dir>/<bot>.db`, encrypted with the secret in
`pickle_key_env`. See [docs/design/e2ee.md](docs/design/e2ee.md).

- **The device must be roomd's alone.** If the server holds keys for it
  that the store lacks, roomd stops and names the bot; make a fresh token
  with `deploy/new-token.sh <homeserver> <bot>`.
- **Cross-signing:** with `seat.recovery_key_env`, roomd signs the device
  once so Element trusts it; then the variable can be removed. roomd never
  creates cross-signing keys.
- A message whose key never arrives (25 s) is logged and dropped.
  Reactions and typing notifications go unencrypted.

## Configuration

```
deploy/roomd.example.yaml   config template, documents every key (committed)
deploy/roomd.yaml           your config (git-ignored)
deploy/roomd.env.example    secrets template (committed)
deploy/roomd.env            your secrets (git-ignored)
deploy/rules/               rules files: rules.md (groups), dm.md (one-to-one),
                            worker.md, worker-prompt.md, task.md; per-room files are git-ignored
deploy/personas/            native prompt files (git-ignored)
deploy/deploy.sh            builds and installs on the homelab (mise run deploy)
deploy/roomd.service        systemd user unit
compose.yaml                the Docker Compose alternative
```

Secrets reach roomd only through environment variables named by `*_env`
keys, except a ChatGPT `token_file`. Relative paths resolve against the
config file's folder.

Top-level blocks: `providers`, `agents`, `rooms`, `delegation`, `search`,
`router`, `memory`, `check_in`, `tracing`, `encryption`, `stage`, plus
`homeserver`, `user`, `group_words`, `state_db`, `hermes_timeout`,
`media_dirs` and a few more.

### Rooms

A room is a plain id (every default) or a mapping:

```yaml
rooms:
  - "!abc:example.com"
  - id: "!def:example.com"
    name: lounge                   # label for logs
    bots: [ada, cleo]              # the cast (default: every seated agent)
    notifier: cleo                 # posts roomd's notices (default: first cast bot)
    max_bot_turns: 3               # bot-to-bot replies after the owed ones (default 2)
    background_after: 0s           # 0 = always wait (default 20s)
    rules_file: rules/lounge.md    # default: rules/rules.md
    memory: { bank_id: roomd-lounge, retain: { idle_minutes: 10 } }
    check_in: { enabled: true, after: 90m }
  - id: "!ghi:example.com"
    name: eve-dm
    bots: [eve]
    rules_file: rules/dm.md        # one-to-one rules
    router: false                  # turn rules here even with router.enabled
```

Turns, commands, the router and memory cover only the room's cast. Each bot
runs its own `/sync` loop over its Matrix rooms and accepts the user's
invites to them. A room's `check_in` and parts of its `memory` override the
top level.

### Desk rooms and the stage API

A room with `transport: stage` (default `matrix`) is a **desk room**: a
client such as a desktop companion talks to it over HTTP instead of Matrix.
The orchestrator handles it like a Matrix room, so its cast, turn rules or
router, rules file, notices, background hand-off, commands, check-ins and
memory work the same. Its conversation lives in roomd's transcript and in
no Matrix room; it has no sync loop and needs no invite. Its `id` is used in
URLs: lowercase letters, digits and `-`.

```yaml
rooms:
  - { id: desk-eve, transport: stage, bots: [eve], rules_file: rules/dm.md, router: false }
stage:
  listen: 127.0.0.1:8650           # host:port, never 0.0.0.0 or ::
  token_env: ROOMD_STAGE_TOKEN     # the bearer token
```

```sh
T=$ROOMD_STAGE_TOKEN
curl -N -H "Authorization: Bearer $T" http://127.0.0.1:8650/stage/rooms/desk-eve/events
curl -H "Authorization: Bearer $T" -d '{"text": "hi Eve"}' http://127.0.0.1:8650/stage/rooms/desk-eve/messages
```

- `POST /stage/rooms/{room}/messages` with `{"text": ...}` (at most 64 KiB)
  returns 202 and `{"id": "$stage_..."}` once roomd has recorded and queued
  the message. Its sender is `user`, so commands work as in Matrix.
- `GET /stage/rooms/{room}/events` streams Server-Sent Events: `user` (the
  posted message: `id`, `text`, `ts`), `message` (`id`, `agent`, `text`,
  `reply_to`, `ts`), `notice` (`id`, `agent`, `text`, `ts`), `reaction`
  (`agent`, `target`, `key`) and `typing` (`agent`, `on`). Each carries
  `room`; `agent` is the agent key. A client that falls behind is
  disconnected, and events sent while no client is connected are not
  replayed.
- `GET /stage/rooms/{room}/messages?limit=N` returns the latest N
  transcript entries, oldest first, as a JSON array of `{"id", "sender",
  "text", "ts"}`; `sender` is `user` or the agent key. N defaults to 50 and
  is capped at 200. A check-in or background reply posted while no client
  was connected is here.
- A missing or wrong token gets 401, a room that is not a desk room 404,
  and empty or oversized text 400. Images are not carried either way: an
  image in a reply is posted as the note "(image could not be sent)", as
  in a Matrix room where an upload fails.

On the stream, a desk room behaves like a Matrix room with the same
settings: `typing` turns on when a bot's run starts and off when it ends;
a reply longer than one event arrives as several `message` events; a run
past `background_after` posts the notifier's hand-off `notice`, then its
result as a `message` whose `reply_to` is the message that asked; a bot
reports an ended delegated task as a reply to the message that asked for
it; `!reset`, `!continue` and `!explain` work when posted as text; a
message steered into a busy bot's run gets that bot's ✓ `reaction`; when
the bots stop at `max_bot_turns`, the notifier puts the ⏩ `reaction` on
the last bot message (answer it by posting `!continue`); and a group cast
takes turns by the same rules or router.

`roomd chat` talks to a desk room from a terminal. It reads the stage URL
from `ROOMD_STAGE_URL` and the token from `ROOMD_STAGE_TOKEN` (never from
an argument), prints the room's last 50 entries, then posts each line you
type and prints what arrives: replies as `[Eve] text`, your own messages as
`[you] text`, and notices, reactions and `Eve is typing…` on lines that
start with `--`. It ends on Ctrl-C, or at the end of its input once every
line has come back, a character has answered the last one (with a reply, a
notice, a reaction or by typing), no one is typing and the room has been
quiet for 3 seconds, so `echo hi | roomd chat --room desk-eve` waits for the
reply even when the run starts late (Hermes retrying a 429, a router call,
another bot's run ahead of it). A line that gets no answer at all (a silent
turn) ends the wait after 3 minutes.

```sh
export ROOMD_STAGE_URL=http://127.0.0.1:8650 ROOMD_STAGE_TOKEN=...
roomd chat --room desk-eve
```

A posted message starts agent runs with the cast's tools, so the stage
token is as sensitive as the bots' access tokens. The API speaks plain
HTTP: listen on loopback, or on a tailnet address where the tailnet
encrypts the traffic. roomd refuses to start when a desk room has no
`stage` block, when `stage.listen` names no host or `0.0.0.0`/`::`, or
when the token variable is empty.

### Startup checks

roomd refuses to start on unknown keys; missing env vars or files; a
broken agent rule or a `delegates_to` cycle; duplicate names or room ids;
a token that belongs to another user; an encrypted room with encryption
off; a device whose keys the store does not hold; and a missing `exec`
program, `token_file` or `media_dirs` entry. A bot that has not joined a
room is only a warning.

`roomd -check -config <file>` runs the config validation and exits. It
does not contact Matrix or check `token_file`, `exec` programs or
`media_dirs`, so it runs anywhere.

Configs in the old shape (`bots:`, `workers:`, `tasks:`) still load for
one release, with a warning naming the old keys; move them under `agents:`,
`providers:` and `delegation:` as the example config shows.

## Homelab setup

Once, before the first message in a group room:

1. **Hermes API per character** (`hermes` bots only). Each profile needs
   the API server on and an `API_SERVER_KEY`. Smoke test with a throwaway
   session id, never a `grp-…` one:
   ```bash
   curl -s http://127.0.0.1:8642/p/ada/v1/runs \
     -H "Authorization: Bearer $ROOMD_ADA_API_KEY" -H 'Content-Type: application/json' \
     -d '{"input":"say hi in one line","session_id":"roomd-smoke-ada-1","instructions":"Be brief."}'
   ```
2. **Keep the Hermes Matrix gateways out of group rooms**, or every message
   gets two replies: give each profile a non-empty `MATRIX_ALLOWED_ROOMS`
   that excludes them (empty means all rooms). Invite every bot before
   anyone speaks: a room with two members or fewer counts as a DM and
   bypasses the allowlist.
3. **A roomd device per bot**, never the gateway's token:
   `deploy/new-token.sh <homeserver> <bot>`, then put the token in the
   bot's `seat.access_token_env` variable. Invite the bots from the `user`
   account.
4. **Rooms.** With encryption off, rooms must be unencrypted (create them
   with encryption off in Element Web/Desktop).

## Deploy and operate

```bash
mise run test                    # golangci-lint, go vet, race tests
mise run deploy                  # test, cross-build, diff config, upload, restart
mise run deploy -- --no-restart  # upload only
mise run logs                    # follow the service log
```

`deploy/deploy.sh` diffs `roomd.yaml` against the homelab's copy, compares
`roomd.env` variable names (never values), uploads the binary to
`~/.local/bin/roomd` and the config, rules and personas to
`~/.config/roomd/`, restarts the unit and prints the log if it does not
come up. `ROOMD_HOST` overrides the SSH host (default `homelab`). Always
edit in `deploy/`: the next deploy overwrites the homelab's copies.

Without mise: `CGO_ENABLED=0 go build -tags goolm -o roomd ./cmd/roomd`,
installed as above with `loginctl enable-linger`. With Docker:
`docker compose up -d --build` (host networking; config and database in
`deploy/data/`; mount each `media_dirs` entry read-only at the same path).

roomd opens no ports; it only connects out.

## Development

Go ≥ 1.26, pure Go (no cgo). Olm is mautrix's goolm, selected by the
`goolm` build tag that `mise.toml` sets in `GOFLAGS`; a `go` command run
outside mise needs `-tags goolm`.

```
cmd/roomd             wiring, config load, sync loops, signals
cmd/routereval        replays labelled router calls against candidate models (evals/)
internal/config       YAML → validated config; secrets from env; the old shape's conversion
internal/matrixio     per-bot senders, media, /sync loops, encryption devices
internal/transcript   SQLite: messages, cursors, generations, native history, sessions, tasks
internal/roster       who is who; addressee and pill detection
internal/contextbuild delta → <msg from="Name"> elements
internal/silence      silence markers
internal/turns        the Decider interface and the plain turn rules
internal/router       the LLM router (a Decider that falls back to the rules)
internal/commands     !reset, !explain, !continue
internal/checkin      check-in schedule
internal/media        images in and out of replies; long-text splitting
internal/agent        the backend contract shared by hermes and native
internal/hermes       Runs API client; hermestest fakes it
internal/native       chat and Responses clients, ChatGPT sign-in, fallback, history, tool loop;
                      nativetest and responsestest fake the endpoints
internal/tools        workspace tools; bravetest fakes Brave search
internal/tasks        delegated tasks: sessions, delegate and ask, polling, notices
internal/hindsight    Hindsight client
internal/memory       recall and retain
internal/room         the orchestrator: one worker per room, turn chains, background runs, check-ins
internal/stage        the stage API: desk rooms over HTTP and Server-Sent Events
internal/stage/chat   roomd chat, the stage API's command-line client (standard library only)
internal/tracing      OTLP export; tracingtest fakes a collector
```

depguard in `.golangci.yml` keeps the layers apart: `agent`, `native`,
`hermes`, `tools` and `tasks` import nothing from the room layer, and
`native` and `hermes` do not import each other.

## License

MIT. See [LICENSE](LICENSE).

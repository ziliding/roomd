# roomd

roomd runs multi-bot **Matrix group rooms** whose characters are **Hermes
Agent** profiles. Deterministic code, not the models, decides who speaks and
what each bot sees. A bot is called through the Hermes Runs API only when it
is its turn, and roomd posts the reply as that bot.

```
Alex (Element X) ──► Matrix group room ◄── roomd ── 1. decide who speaks (or nobody)
                                              │     2. build the bot's attributed delta (+ recalled memory)
                                              ▼
                     Hermes: POST /p/<profile>/v1/runs
                             session_id: grp-<roomhash>-<bot>-g<N>
                                              │
                     roomd posts the reply as that bot (roomd's own device for it)
```

## How it works

### Who speaks

Only messages from the configured `user` start a turn chain. Bot messages are
recorded but never trigger anything on their own.

A user message is **owed** a reply by a set of bots. That set has no fixed
order: whenever nobody is generating a reply, the decider (router or turn
rules) picks the next one from the bots that still owe a reply.

| The user's message | Who owes a reply |
|---|---|
| names bots ("Cleo and Ada, thoughts?") | each bot it names |
| addresses the group (a `group_words` entry: "你们", "大家", "everyone", …) | every bot |
| names nobody | router on: whoever the router plans (every bot when it says the message is for everyone; nobody for "ok", "thanks"); router off: one random bot |

- **Owed replies are always delivered.** A bot that stays silent, fails or
  hands its run to the background has met its obligation, and the next one
  goes on. A question a bot asks the user in passing doesn't cancel the
  others' replies. `max_bot_turns` doesn't count owed replies.
- **Then the bots may talk among themselves**, at most `max_bot_turns` times
  until the user speaks again (`!continue` grants another round). With the
  router on, a bot speaks only if it is addressed or has something new to
  add, and the exchange stops when the conversation is waiting on the user's answer. With the
  router off, a bot the last message names goes next, otherwise a random
  bot (never the one that just spoke). A bot that stays silent ends the
  exchange.
- **Mentions are hints, not triggers.** Display names, `@handles`, Matrix
  ids, pills and `m.mentions` all count.
- **The user interrupts.** A new user message resets the counters. A reply
  already being generated still posts, and the new message starts a fresh
  chain.
- **Silence.** A reply that is only a silence marker (`[SILENT]`, `NO_REPLY`,
  `(silent)`, `🔇`, `.`, `…`) posts nothing.

### Images

**Images you post** reach the bots as real images, so a vision model can
look at them:

- roomd reads `m.image` messages, in encrypted rooms too when
  [encryption](#encrypted-rooms-optional) is on. The transcript records
  `[image: name] caption`, the image's `mxc://` URL and, for an encrypted
  image, its decryption key; never its data.
- On a bot's next turn, roomd downloads each image in its delta as that bot
  and attaches it to the run input as an `image_url` part (a data URL),
  after a label such as `Image from Alex (cat.png):`. Each image reaches
  each bot once, like the text around it.
- Images are scaled down to at most 1568 px on the longest side. Anything
  other than a small PNG or JPEG is re-encoded as JPEG, because Hermes
  refuses request bodies over 10 MB.
- A run takes at most 4 images (the newest), each downloaded at most 10 MB
  and 5 MB in all after scaling. Older images, and ones that can't be
  downloaded or decoded, become a one-line note in the input instead.
- If Hermes refuses a run with images, or the run fails while carrying
  them, roomd sends that turn again without the images, with a note in
  their place.
- An image is never steered into a busy bot's run (steer input is text
  only); it waits for that bot's next turn.
- The bots' model must accept images. A text-only model rejects the run
  or ignores them, depending on the provider.

**Images a bot posts** go out as real Matrix images: roomd uploads each
one to the homeserver as that bot and sends an `m.image`. roomd
recognises three shapes in a reply:

- **`MEDIA:/path/to/file.png` tags** and **bare absolute paths** ending in
  `.png`, `.jpg`, `.jpeg`, `.gif`, `.webp` or `.bmp`. Hermes' Runs API
  passes these through untouched, so roomd reads the file itself. It does
  this only when the file, after resolving symlinks, lies inside one of
  `media_dirs`. The file must also be a regular file of at most 10 MB
  whose bytes are an image. With no `media_dirs`, roomd reads no files.
- **Inline `![image](data:image/…;base64,…)`**, which Hermes' other
  endpoints produce.

How the reply is posted:

- **Order:** text and images go out in their original order, one event
  each. A background result's reply relation goes on the first event.
- **No host paths:** a tag or path that became an image is removed from the
  text. One that can't be sent (outside `media_dirs`, missing, too big, not
  an image) becomes "(image could not be sent)" and is logged. A `MEDIA:`
  tag for a non-image file is removed.
- **Transcript:** each image is recorded as `[image]`, never its data, so
  deltas and memory stay small.
- **Long text** is split into several messages, below Matrix's 64 KB event
  limit.

### Long tasks

While a bot's run is going, the bot shows as typing. A bot doing real tool
work doesn't hold up the room:

- **Hand-off.** A run still going after `background_after` (default 20s)
  continues in the background. The room's notifier posts one notice ("Ada is
  working on it…"), the bot is **busy** in that room, and the room goes on.
  The hand-off meets the bot's obligation, and the chain continues with the
  other bots. Quicker replies work as before.
- **Busy bots are skipped.** Neither the turn rules nor the router pick a
  busy bot. Busy is per room, so the bot still answers in other rooms.
- **The others know.** While a bot is busy, every other bot's run input
  gets a status line after the messages: who is working in the background
  and on whose message, so they don't do that task or answer for it. The
  line isn't recorded in the transcript, so it disappears when the bot is
  done.
- **The result** is posted by the bot as a Matrix reply to the message that
  asked for it, but only when the floor is free. If another bot is mid-reply,
  the result waits in the room's queue until that turn ends, then posts
  before the next turn. The bot stays busy until its result is in the room.
- **The result is a new event.** The router (or the turn rules) may let the
  others react to it. That is bot-to-bot continuation: it shares
  `max_bot_turns` with any other bot-to-bot replies since the user last
  wrote (the result itself isn't counted), and it never creates new
  obligations to the user. If the user has written since the run ended,
  nobody reacts; their message is answered instead.
- **Failure.** If the run fails, is cancelled or exceeds `hermes_timeout`
  (roomd then stops it), the notifier posts a short notice. The request
  stays in the bot's next delta.  A turn that ends unfinished (for example out of
  iterations) still posts the text it has.
- **Steering.** A message that names a busy bot is steered into its running
  task (Hermes `/v1/runs/{id}/steer`), attributed like any delta line. The
  bot acknowledges it with a ✓ reaction. No chain starts unless the message
  also names a free bot or addresses the group; those still answer. A steered
  message counts as seen only if the run consumed it. One the run never
  read, or that Hermes refused, reaches the bot in its next delta, never
  twice. Messages to others aren't steered; the busy bot sees them on its
  next turn.
- **`!reset` while busy:** the result is still posted, and the bot's next
  run uses the new session. **`!explain` on a busy bot:** a short notice
  that it is busy.
- **Restarting roomd** while a run is in the background leaves the run to
  Hermes; its result isn't posted.

### The router (optional)

With `router.enabled`, a separate cheap model (any OpenAI-compatible
endpoint) answers with a response plan:

```json
{"addressed_to": ["Ada"] | "all" | "user" | "none",
 "user_question_pending": false,
 "plan": ["Cleo", "Ada"],
 "reason": "a few words"}
```

The analysis fields come first, so the model classifies the message before
it picks anyone. It sees the last `router.window` messages, each character's
`blurb`, who still owes the user a reply, who is busy, and how often each
one has spoken recently. Few-shot examples in its prompt cover a group
question and a question asked in passing.

Code, not the model, keeps the rules:

- **The user names bots:** they answer, with no call.
- **The user addresses the group** (`group_words`, or the model says
  `"all"`): every bot owes a reply, even if the model's `plan` lists fewer.
- **Bots still owe the user:** the model only orders them and can't drop
  any. With one left, there is no call.
- **`user_question_pending`** only stops bots from talking among
  themselves. The prompt counts it only when the message's main point is a
  direct question to the user, not a question in passing or a rhetorical
  one.
- **Names are validated:** unknown names, busy bots and (between bots) the
  bot that just spoke are dropped.
- **Failures:** a failed or timed-out call lets the plain turn rules decide
  that turn. So does an unusable answer, except between bots with nobody
  owed a reply, where nobody speaks.
- **Call log:** with `router.log_file`, every call is appended as one JSON
  line (system prompt, input, raw output, parsed plan, model, latency and
  the token usage the endpoint reports, including reasoning tokens), to
  build an eval set from.
- **Eval replay:** `cmd/routereval` re-runs labelled call-log lines against
  candidate models and reports accuracy per field, latency, tokens and cost.
  See [evals/README.md](evals/README.md).
- **Write real blurbs.** The router tells characters apart only by them, and
  roomd warns at startup when one is missing.

### What a bot sees

Each bot has one Hermes session per room. Hermes keeps the history, so each
run carries only two things:

- **Instructions** (the system prompt): the room's group rules, filled in
  for that bot. They are byte-identical on every call, so the prompt cache
  stays warm.
- **Input:** what that bot hasn't seen yet, one element per message:
  ```
  <msg from="Cleo">…</msg>
  ```
  - Speakers come from the Matrix `sender`, never from the text.
  - Mentions are rewritten to `(to Ada)`.
  - Message text is escaped, so it can't fake another speaker.
  - The bot's own messages are left out, because Hermes already holds them.
  - Images posted in those messages are attached after the text (see
    [Images](#images)).

Before posting, roomd cleans the reply. It unwraps a reply the model wrapped
in its own `<msg>` element, drops text written for other speakers and echoed
`Name:` labels, and posts nothing if what's left is empty. Replies go out as
`msgtype` with an empty `m.mentions`, so they ping nobody.

State lives in SQLite (`state_db`): the transcript, a per-bot cursor (the
last message already delivered to that bot) and the session generations.
After a failed call the cursor stays put, so the same delta is offered again.

### Native bots

A bot with `backend: native` has no Hermes profile. roomd calls its model
through a provider (an endpoint under `providers:`; see
[Providers](#providers-and-chatgpt-sign-in)) and keeps its session history itself, in `state_db`. The orchestrator drives it like any other bot: same turns,
delta, memory block and commands.

- **System message:** the prompt file (`native.prompt_file`, the persona),
  a blank line, then the room's rules for that bot, then (for a bot with the
  delegation tools) a fixed block explaining them. It is the same on every call, so the endpoint's prompt cache stays
  warm.
- **History:** each completed turn stores the bot's input, its tool calls
  and their results, and its reply. A failed or stopped turn stores
  nothing, and its input is sent again next time. At `history.max_messages` the oldest messages are dropped down to
  `history.drop_to` in one step, starting at an input. `!reset` starts a new,
  empty session. Sessions idle for 30 days are deleted at startup.
- **Images:** with `vision: true` they go to the model and are stored as a
  one-line note each; with `vision: false` the turn is retried with the
  images as notes, as when a Hermes profile refuses them.
- **No steering:** a turn takes seconds, so a message sent during it
  reaches the bot on its next turn.

#### Delegating work to headless agents

A bot with `tools: [delegate, get_delegate_result, cancel_delegate]` hands
work to the agents named in its `delegates_to`. Each of those is a
**worker**: an agent without a seat. A worker is either a Hermes profile
with tools and skills and no persona (`backend: hermes`), or a headless
native agent that roomd runs itself (see
[Headless native agents](#headless-native-agents)):

- `delegate` starts a task and returns `{"task_id", "session", "status"}`
  at once; the bot answers and the room goes on while the worker runs. The
  worker gets the task text and one line naming who asked, nothing else
  from the chat, and the worker's `instructions_file` as its rules
  (`deploy/rules/worker.md` is a starting point). With several workers the
  bot chooses one with the tool's `agent` property, by each worker's
  `description`; with one, the property is left out of the tool.
- `ask` (listed in `tools` beside or instead of `delegate`) hands work to a
  worker and waits for it: the tool result is `{"task_id", "session",
  "status", "result", "truncated"}`, the report cut to
  `delegation.result_max_chars`, and no notice follows. The wait ends at the
  worker's `timeout` or when the asking run is stopped, whichever comes
  first; the worker's run is then stopped and the task fails as timed out.
  A bot that calls `ask` keeps its turn open for the whole wait: a wait
  longer than the room's `background_after` hands the turn to the
  background like any long turn (native runs take no steering), and
  `hermes_timeout` still ends it.
- `get_delegate_result` reads a task's status and full report;
  `cancel_delegate` stops a running task. Both cover tasks from `delegate`
  and `ask`.
- **Sessions.** Every task runs in a session: one conversation between the
  agent that asked and the worker, with an id like `s_4`. A call without
  `session` opens a new one; a call with `session` runs the task in it, and
  the worker keeps the earlier tasks' context (a native worker's history,
  a Hermes worker's session). A session belongs to the agent that opened
  it: naming another agent's session, a session whose task is still
  running, or an `agent` other than the session's is refused in the tool
  result. Sessions unused for 30 days are deleted at startup, with their
  history.
- When a delegated task ends, its notice (`<task-notice>`, naming the task's
  session, with the request, the task and the worker's report, cut to
  `delegation.result_inline_chars`) goes into
  the bot's next turn, under its own heading after the chat messages. If no
  turn of that bot carried it by the time the room is free, the bot gets a
  turn of its own to report, posted as a reply to the message that asked.
  The others may react to it, under `max_bot_turns`. A turn that fails
  offers the notice again; a cancelled task has none.
- A worker that needs a decision ends its report with
  `NEEDS_INPUT: <question>`; the bot asks the user and passes the answer on
  with `delegate(session: <the task's session>)`, which continues in the
  same worker session.
- **Chains.** A headless native agent with `ask` can hand part of its task
  to the agents in its own `delegates_to`; their tasks are filed
  under it, not under the bot. A bot can be a worker too; see
  [Delegating to a seated agent](#delegating-to-a-seated-agent). `delegation.max_depth` (default 3) is the
  most agents in one chain, the first included: a `delegate` or `ask` whose
  worker would be deeper is refused in the tool result. `delegates_to` may
  not form a cycle (checked at startup).
- Every bot sees the tasks running in its room in its status, so it doesn't
  delegate a task twice or take on another bot's.
- Tasks live in `state_db`. After a restart roomd polls the running ones
  again; a task whose run the worker no longer knows, or whose worker was
  removed from the config, ends as `lost`, with a notice. A headless native
  agent's run lives in roomd's process, so its running tasks always end
  `lost` after a restart. A task from `ask` that was running ends `lost`
  without a notice: the run that waited for it ended with roomd.

#### Headless native agents

A native agent without a seat runs tasks in roomd's own tool loop, with a
prompt you write in full. Its tools are the **workspace tools**, modelled on
pi's:

| Tool | Does |
|---|---|
| `read` | Returns lines `offset` to `offset+limit-1` of a file (default and most: 2000 lines), numbered, with the file's line count; it stops early at `output_max_chars` and names the offset that continues. |
| `write` | Writes a whole file, creating its parent directories. |
| `edit` | Replaces `old` with `new` in a file; `old` must occur exactly once, otherwise the error names the number of matches. |
| `bash` | Runs a command with `sh -c`; returns the exit code, stdout and stderr. `timeout` in seconds defaults to 120 and is capped by the agent's `timeout`. |
| `fetch` | GETs an http(s) URL and returns its final URL, status, content type and text. HTML becomes text: scripts, styles and the head are dropped, blocks start new lines, and links keep their target as `text (url)`. Other text, JSON and XML come back as they are; other content types are refused. Text over `output_max_chars` is paged with `offset`. |
| `search` | Searches the web through the backend in the top-level `search` block and returns up to 10 results (default 5), numbered, as title, URL and snippet; with `api: chatgpt`, the search model's short answer follows, marked as written by it. |

- **Every command tool call runs through `exec`.** For `read`, `write`,
  `edit` and `bash`, roomd appends `sh -c <script>` to the
  agent's `exec` argv prefix and runs that, so the command runs wherever the
  prefix puts it: `[sudo, -n, -u, roomd-worker, --]` (a dedicated user),
  `[docker, exec, -i, roomd-sandbox]` (a container), a `bwrap` line. `exec`
  is required with any of these four, because roomd's own user can read the deployment's
  tokens and keys. `[env]` runs commands as roomd itself, for tests only.
  Prefixes that re-parse their arguments as one shell line (`ssh`) are not
  supported. roomd checks at startup that the prefix's program exists.
- **`fetch` and `search` run in roomd** and need no `exec`. `fetch`
  connects only to public internet addresses: after DNS resolution, and on
  every redirect, it refuses loopback, private, link-local, CGNAT
  (100.64.0.0/10, which includes Tailscale), unspecified and multicast
  addresses, and it ignores proxy variables, so a page cannot steer the
  model to roomd's own services or the LAN. It reads at most 5 MiB, follows
  at most 5 redirects and gives up after 30 seconds. Checks of local
  services go through `bash` under `exec`.
- **`search` has two backends.** `api: chatgpt` (the default) sends one
  Responses call per search to the provider and model the `search` block
  names, with the hosted `web_search` tool: the results are the sources the
  answer cites, then the other sources it found. It does not depend on the
  agent's own model, so it works after a fallback too. With `auth: chatgpt`
  each search counts against the ChatGPT subscription's limits, shared
  with every agent on that provider; when they run out, the tool says so
  and the agent can still `fetch` known URLs. `api: brave` calls the Brave
  Search API with a key from its dashboard and uses no model.
- Every script starts with `cd` to `workdir` (an absolute path where `exec`
  runs the command); relative paths in tool calls are relative to it.
- Output over `output_max_chars` (default 16000) keeps its first and last
  part, with a line saying how many characters were cut. A tool result is
  the only place a command's output reaches the model.
- The system message is `native.prompt_file`, a blank line,
  `instructions_file`, a blank line, and a fixed block in roomd that says
  how a task works: the final message is the report the delegating agent
  receives; a decision only the requester can make ends the report with
  one `NEEDS_INPUT: <question>` line; long output is cut, so files are read
  in parts. It is the same bytes on every call.
- A run makes at most `native.max_tool_rounds` model calls (default 40 for
  a headless agent). A run that reaches the limit with text completes with
  a note that the report is unfinished.
- The session history is kept in `state_db` under the task's session, so a
  task that names that `session` continues with the earlier task, tool
  calls and report in context. It is cut like a seated session's history
  (`native.history`), always keeping the newest task whole.
- A seated native agent may list workspace tools too. Their output then
  enters its own context, which is how a persona drowns in tool output;
  keep seated agents to the delegation tools unless that is what you want.

To try one, give the agent a sandbox and a prompt (paths relative to the
config file):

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
search: {provider: chatgpt, model: "<model id>"}   # the search tool's backend (api: chatgpt)
```

with a long-running container, for example `docker run -d --name
roomd-sandbox -v /srv/roomd-work:/work <image with sh and your tools> sleep
infinity`. The user that runs roomd needs to be able to run `docker exec`.

For a helper that should see the host as an ordinary local account (disk
usage, block devices, system units, world-readable files) without reading
roomd's config, env file or database, run it as a dedicated user instead:

```sh
sudo useradd --create-home --shell /bin/bash roomd-worker
echo '<roomd user> ALL=(roomd-worker) NOPASSWD: ALL' | sudo tee /etc/sudoers.d/roomd-worker
sudo chmod 440 /etc/sudoers.d/roomd-worker
```

with `exec: [sudo, -n, -u, roomd-worker, --]` and `workdir:
/home/roomd-worker`. Keep roomd's config directory unreadable to other
users (`chmod 700 ~/.config/roomd`), and leave `roomd-worker` out of the
`docker` and `wheel` groups. sudo refuses to run under systemd's `NoNewPrivileges=yes`,
and `PrivateTmp=yes` would give the commands roomd's private `/tmp`, so
`deploy/roomd.service` leaves both off; turn them back on when no agent's
`exec` uses `sudo`.

#### Delegating to a seated agent

A seated native agent can be a worker as well: name it in another agent's
`delegates_to`, give it a `description` and an `instructions_file`
(`timeout` is optional, default 30m). Tasks delegated to it run on a second
runner of its own, beside the one that writes its room replies:

- **Its persona, not the room.** The system message is its
  `native.prompt_file`, a blank line, its `instructions_file` in place of
  the room's rules, the fixed task block of a headless agent (report,
  `NEEDS_INPUT`, cut output), and a part saying that this conversation is
  apart from its rooms and that the report goes to the agent that asked.
  `deploy/rules/task.md` is a starting point for the instructions.
- **Invisible in the room.** A task run posts nothing, shows no typing and
  takes no turn: it is a headless run in roomd's process, like any task.
  The agent may talk in its rooms while one of its task runs is going.
- **Sessions apart.** Its task sessions are the task's sessions (`s_<n>`),
  stored under their own ids, and its room sessions are untouched: its room
  self does not see the task work, and the task run sees nothing of the
  room. Nothing tells the room self that a task ran.
- **Memory and notices.** A task run has no group memory: nothing is
  recalled into it and nothing of it is retained. Its tools in a task run
  are its `tools` without `delegate`, which needs a later turn to receive
  the notice; `get_delegate_result` and `cancel_delegate` stay only beside
  `ask`. So a task run leaves no notice for the agent's room self; the
  notice of the delegated task itself goes to the agent that delegated.
- **Limits.** Its own `ask` calls are filed under it, one level deeper in
  the chain, and count against its `max_open_tasks` together with its room
  self's tasks. `delegation.max_depth` and the cycle check cover seated
  agents exactly as headless ones: an agent that delegates to Ada cannot be
  in Ada's `delegates_to`, directly or through others. `native.history` and
  `native.max_tool_rounds` are shared by both runners; raise
  `max_tool_rounds` for an agent with workspace tools that runs tasks. A
  `bash` call in a task run is capped by its `timeout`.
- Only `backend: native` seated agents can be delegated to: a Hermes
  profile keeps one memory for all its sessions, so its room self would
  read the task work.

```yaml
agents:
  ada:
    display: Ada
    description: "Ada, who keeps the garden: plants, seasons, what to sow when."
    seat: {mxid: "@ada:example.com", access_token_env: ROOMD_ADA_TOKEN}
    backend: native
    native: {provider: main, model: "<model id>", prompt_file: personas/ada.md}
    instructions_file: rules/task.md
  eve:
    # ...
    tools: [delegate, get_delegate_result, cancel_delegate]
    delegates_to: [general, ada]
```

The design, the probe results behind the tool prompt, and what comes next
are in [docs/design/native-backend.md](docs/design/native-backend.md) and
[docs/design/agents.md](docs/design/agents.md).

#### Providers and ChatGPT sign-in

A native agent's `native.provider` names an entry under `providers:`. Each
provider speaks one API:

- `api: chat` (the default) posts to `{base_url}/chat/completions`, any
  OpenAI-compatible endpoint, with the key in `key_env`.
- `api: responses` posts to `{base_url}/responses`, the OpenAI Responses
  API, streamed and with `store: false`, as Codex CLI sends it. Use it with
  `key_env` for an API key, or with `auth: chatgpt` to run on a ChatGPT
  subscription.

Seated and headless agents work the same on either API: the same tools,
images, history, tracing and stop behaviour. The session history is kept
in one shape, so an agent can move between providers and keep its
sessions. The Responses client sends the system message as a developer
message, keys the endpoint's prompt cache by the session, and keeps no
reasoning items between calls. The router and the summary model take a
provider with `api: chat` only.

**ChatGPT sign-in** (`auth: chatgpt`): the provider's `token_file` holds
the OAuth tokens of a ChatGPT login, the `auth.json` that Codex CLI's
`codex login` writes. Requests go to `base_url` (default
`https://chatgpt.com/backend-api/codex`) with the access token and the
account id. roomd refreshes the access token at OpenAI's token endpoint
when it expires within 5 minutes, and after a 401, and writes the file
back in place (a temporary file, mode 0600, then a rename), keeping its
other keys. A file replaced on disk is read again on the next call. Tokens
are never logged.

`token_file` is the one secret roomd reads from a file instead of an
environment variable: the refresh token changes every time it is used, so
roomd must be able to write it back. Make the file once, with a login of
its own:

```bash
export CODEX_HOME=$(mktemp -d)   # a login separate from your own Codex CLI
codex login -c cli_auth_credentials_store=file   # add --device-auth on a machine without a browser
ssh homelab 'mkdir -p ~/.config/roomd/data'
scp "$CODEX_HOME/auth.json" homelab:.config/roomd/data/chatgpt-auth.json
rm -rf "$CODEX_HOME"
```

Then `token_file: data/chatgpt-auth.json` (relative to the config file).
The deploy never copies this file: the copy on the host is the live one,
and an older copy holds a spent refresh token. Two logins never share a
file, and one provider owns one file (roomd refuses two providers on the
same file), so no two refreshes spend the same token. When the refresh
token is rejected (it expired, or was used elsewhere), calls fail with an
error that says to sign in again; make a new file the same way.

Running the bots on a ChatGPT subscription is not covered by a published
OpenAI policy. roomd uses it for one person's self-hosted deployment;
`fallback` keeps the agents running when it stops working.

**Fallback:** `native.fallback: {provider, model}` names a second provider
and model. When a call fails with a rate limit (HTTP 429, or a quota error
code such as `usage_limit_reached`) or an authentication error (HTTP 401 or
403, or a token that cannot be refreshed), roomd sends the same call once to
the fallback. The next call tries the primary again. The fallback has no
fallback of its own, and it may be the same provider with another model,
but not the agent's own provider and model. Other errors fail the call as
before. In traces, the fallback call's `llm` span has `roomd.fallback=true`.

### Commands

Only the user can run commands. They are never shown to the bots. `!` is
the documented form, because Element blocks unknown `/` commands;
the `/` forms (`/reset`, `/explain`, `/continue`) also work when a client
sends them.

- **`!reset`:** every bot in the room starts a fresh Hermes session
  (generation `N+1`; ids are never reused, because Hermes retires deleted
  ids). The new sessions start after the reset point. The room's notifier
  posts a short notice.
- **`!explain [name]`:** the named bot, or the last speaker, explains in
  plain language what is going on and what it wants from the user. It is one
  turn, with no chain after it.
- **`!continue [n]`:** the bots carry on talking among themselves after they
  stopped at `max_bot_turns`: up to `n` more replies (default: the room's
  `max_bot_turns`; at most 20). It picks up from the latest message, which
  must be a bot's. A bot other than the last speaker always gets the first
  turn, even if the router thinks the exchange is over (it can still stay
  silent); after that the usual rules apply, so the round can end early.
  The extra allowance lasts until you next speak, and your message stops
  the round like any chain. If that first bot stays silent, a notice says
  so.
- **The ⏩ button:** when the bots stop because they reached the cap, the
  room's notifier puts a ⏩ reaction on the last bot message. Click it
  (add ⏩ yourself) to run `!continue`. Any bot message works, and an old
  button still continues from the latest message. Other reactions, and
  reactions from anyone but you, do nothing. No ⏩ appears when the bots
  wound down on their own before the cap.

### Check-ins (optional)

With `check_in.enabled`, a room that has been quiet for a while comes back
to life on its own: one bot is asked to start something, the way a friend
would text a group chat.

- **When:** once nobody (you or a bot) has written for `after` (default
  3h). Quiet counts from the newest message, your last message or command,
  the last check-in, or roomd's start, whichever is latest. A restart
  therefore never sets the bots off at once.
- **Randomness:** `jitter` moves each check-in up to that much earlier or
  later, drawn once per quiet spell.
- **Quiet hours:** no check-in starts inside `quiet_hours` (e.g.
  `"23:00-07:00"`, read in `timezone`). One that falls due inside them waits
  for their end, plus a random delay of at most `jitter`.
- **Who:** a random free bot, not the one that spoke last. Its run input says
  how long the chat has been quiet and the local time, and lets it reply
  `[SILENT]` if nothing comes to mind. The instruction goes in the user
  message, never the system prompt.
- **Then:** the others may react, as bot-to-bot continuation under
  `max_bot_turns` (the opener isn't counted). Your message stops it like any
  chain, and a check-in queued before your message is dropped.
- **Unanswered:** after `max_unanswered` check-ins in a row (default 2; `0`
  means no limit) with no message or command from you in between, roomd
  waits for you. The count lives in memory, so a restart clears it.

### Group memory (optional)

With `memory.enabled`, roomd keeps a Hindsight bank of past group chats
(default `roomd-group`; a room can have its own). **Only roomd reads and
writes it.** The bots never write to it, and it is separate from each
profile's own memory.

- **Recall:** at most once per user message, roomd queries the bank with the
  recent messages. Results above `recall.min_score` go into the bot's user
  message, never the system prompt, as a
  `<memory source="past group chats">` block that the rules tell the bots to
  treat as possibly wrong. Each memory reaches a session at most once. Any
  error or timeout means the turn goes ahead without memory.
- **Retain:** after `retain.idle_minutes` of quiet, or a `!reset`, roomd
  writes **one** document for that conversation.
  - **Summary mode (default):** the summary model (by default the router's
    model; see `retain.summary`) writes notes that record
    what the user said and decided. Character statements are kept as
    opinions, and coined terms are dropped or marked.
  - **Transcript mode:** the attributed messages as they are.
  - **Skipped:** conversations shorter than `retain.min_messages`, or without
    a user message.
  - **Retries:** a failed write is retried with backoff, and a retry
    replaces the document rather than duplicating it.
  - **Bank:** created on the first write, with a retain mission saying the
    same thing. An existing bank is never modified.
  - **No backfill:** enabling memory doesn't write older history.
- **Profiles' own memory is unaffected.** A character whose profile has a
  memory provider (such as the Hindsight plugin) still auto-saves group
  turns into that profile's bank, and Hermes offers no per-request switch to
  stop it.
  Those entries are tagged `platform: api_server` with session ids starting
  `grp-`, so they are easy to find and delete.

### Tracing (optional)

With `tracing.enabled`, roomd exports OpenTelemetry spans over OTLP/HTTP to
`<tracing.endpoint>/v1/traces`, for Phoenix or any OTLP collector. Span
attributes use the OpenInference names, so Phoenix shows each prompt,
reply, model call, tool call and token count. Every span carries the
resource attribute `openinference.project.name` = `tracing.project`.

```
roomd.turn            one bot turn: room, bot, trigger (user, bot, check-in, notice, explain),
│                     session id, the framed input, the posted reply, outcome
├─ native.run         a native bot's run: rounds, output
│  ├─ llm             one model call: model, input and output messages, token counts
│  └─ tool            one tool call: name, arguments, result
└─ hermes.run         a Hermes bot's run: profile, run id, output

task                  a delegated task: its own root span, linked to the delegate tool span
│                     (a task from ask: a child of the ask tool span); session, depth
├─ worker.poll        events: one per run status seen
├─ hermes.run         a Hermes worker's run (its tool calls stay in Hermes; join them by session.id)
└─ native.run         a headless native agent's run, or a seated agent's task run
   ├─ llm             one model call
   └─ tool            one workspace tool call: name, arguments, result
```

- **Spans hold conversations.** Inputs and outputs are the full text the
  bots and workers saw and wrote; images appear as one-line notes.
- **A delegated task outlives its turn,** so it is a root span with a
  link, not a child. Phoenix drops span links, so the task span also
  carries the delegate tool span's ids as `roomd.delegate.trace_id` and
  `roomd.delegate.span_id`; filter Phoenix on the trace id to find the turn
  that started a task. After a restart, a task that is still running gets a
  new `task` span with `roomd.resumed` set and neither.
- **A task from `ask` is waited for,** so its span is a child of the `ask`
  tool span, inside the caller's trace; a chain of asks nests task spans.
- Every `task` span records `roomd.session_id` (the session, `s_<n>`),
  `session.id` (the id the worker keeps its history under), `roomd.mode`
  (`delegate` or `ask`) and `roomd.depth` (the worker's place in the chain;
  the bot is 1).
- **Unfinished spans:** when roomd stops, a turn whose run is in flight
  ends with an error status, and a running task's span ends with
  `roomd.task_status` = `running`. A Hermes run that roomd never polls to
  its end leaves no `hermes.run` span.
- **Without tracing** no exporter starts and every span is a no-op.

### Encrypted rooms (optional)

With `encryption.enabled`, every bot holds a Matrix encryption device and
works in end-to-end encrypted rooms as in plain ones, such as a direct chat
that Element encrypts by default. The design is in
[docs/design/e2ee.md](docs/design/e2ee.md).

- **Device:** the bot's access token's device. At the first start roomd
  creates its keys and uploads them; they live only in roomd's store,
  `<store_dir>/<bot>.db` on the host, encrypted with the secret in
  `pickle_key_env`. The deploy leaves the store alone.
- **A device must be roomd's alone.** If the server already holds keys for
  the token's device that the store does not (Element or another client used
  that device, or the store was lost), roomd stops at startup and names the
  bot. Make a fresh token with `deploy/new-token.sh <homeserver> <bot>`,
  which logs in and creates a new device, and put it in the bot's
  `access_token_env` variable.
- **Receiving:** each bot decrypts the room's messages, images and reactions.
  A message whose key has not arrived waits up to 25 seconds for it; one that
  still can't be decrypted is logged (`could not decrypt a message`) and
  dropped.
- **Sending:** text, notices and images to an encrypted room are encrypted
  for every device of every member. Reactions and typing notifications go
  unencrypted, as Matrix sends them.
- **Cross-signing:** with `agents.<name>.seat.recovery_key_env` set, roomd signs the
  bot's device with the account's self-signing key, read from secret storage
  with that recovery key, so Element trusts the device like the account's
  others. The log says `device cross-signed`, and at later starts `device is
  cross-signed`; from then on the recovery key is no longer used and its env
  var can be removed. Without it, an unsigned device is logged as a warning,
  and Element marks the bot's messages as sent from an unverified device
  (and hides them when its setting that excludes insecure devices is on).
  roomd never creates or resets cross-signing keys: the account needs them
  already, as an account that Element or a Hermes gateway logged in to has.

## Configuration

Everything you deploy lives in `deploy/`, which is the source of truth:

```
deploy/roomd.example.yaml   config template (committed)
deploy/roomd.yaml           your config (git-ignored)
deploy/roomd.env.example    secrets template (committed)
deploy/roomd.env            your secrets (git-ignored)
deploy/rules/               group rules; {{name}} {{user}} {{others}} are filled in per bot
                            (rules.md, the default, and worker.md, the worker rules, are committed;
                            per-room rules files are git-ignored)
deploy/personas/            prompt files (personas) of native bots (git-ignored)
deploy/deploy.sh            builds and installs roomd on the homelab (mise run deploy)
deploy/roomd.service        systemd user unit
```

`compose.yaml` at the repository root is the Docker Compose alternative.

`deploy/roomd.example.yaml` documents every key. The main ones:

- **Top level:**
  - `homeserver`, `user`, `user_display`;
  - `rooms` (each room's own settings: see "Per-room settings");
  - `max_delta_lines`;
  - `group_words`: words that address every bot at once (default: everyone,
    everybody, all of you, you all, y'all, you guys; `[]` turns it off);
  - `msgtype` (`m.text` or `m.notice`);
  - `state_db`;
  - `hermes_timeout` (the most a run may take);
  - `media_dirs`: absolute directories whose images bots may post by path
    (for example an image generator's output folder);
  - `encryption`: `enabled`, `pickle_key_env`, `store_dir` (default
    `crypto`); see [Encrypted rooms](#encrypted-rooms-optional).
- **`providers.<name>`:** a model endpoint that native agents name in
  `native.provider` and `native.fallback.provider`, and the router and the
  summary model in their `provider`: `api` (`chat`, the default: `POST
  {base_url}/chat/completions`; or `responses`: `POST
  {base_url}/responses`), `base_url` (including `/v1`), `key_env`; or,
  instead of `key_env`, `auth: chatgpt` with `token_file` (needs `api:
  responses`; `base_url` defaults to `https://chatgpt.com/backend-api/codex`;
  each provider its own file). See
  [Providers and ChatGPT sign-in](#providers-and-chatgpt-sign-in).
- **`agents.<name>`:** every bot and worker. Names match `[a-z][a-z0-9_]*`,
  because models write them in tool calls.
  - `seat` makes the agent a bot in rooms: `seat.mxid`,
    `seat.access_token_env` (roomd's own device token, not the gateway's),
    `seat.recovery_key_env` (optional, with encryption on: the account's
    recovery key, to cross-sign roomd's device). Every name in a room's
    `bots` needs a seat. An agent without a seat is headless: it only runs
    tasks delegated to it.
  - `display` (required with a seat), `blurb` (what the router and the
    other bots read about this one), `description` (one line a delegating
    bot's model reads to choose this agent; required for an agent named in
    any `delegates_to`).
  - `backend`: `hermes` (default) or `native` (see
    [Native bots](#native-bots)).
  - `hermes.*` for backend `hermes`: `base_url` (e.g.
    `http://127.0.0.1:8642/p/ada`; the URL, not `model`, selects the
    profile), `key_env` (that profile's `API_SERVER_KEY`), `model`
    (optional).
  - `native.*` for backend `native`: `provider`, `model`, `prompt_file`
    (the persona), `temperature`, `max_tokens`, `vision`,
    `history.max_messages`, `history.drop_to`, `max_tool_rounds` (model
    calls per run, default 4 for a seated agent and 40 for a headless one).
    For a headless agent `prompt_file` is the start of its system message
    (see [Headless native agents](#headless-native-agents)). `fallback`
    (optional): `provider` and `model` that a call goes to once after a rate
    limit or an authentication error.
  - `tools`: the roomd tools a native agent gets. `delegate`,
    `get_delegate_result` and `cancel_delegate`, listed together, on a
    seated agent; `ask` on any native agent, seated or headless (with
    `get_delegate_result` and `cancel_delegate` optional beside it); the
    workspace tools `read`, `write`, `edit`, `bash`, `fetch` and `search` on
    any native agent.
    Leave `tools` out for a bot that only chats. A hermes agent has no
    `tools`: Hermes runs its own.
  - `exec`, `workdir` with `read`, `write`, `edit` or `bash`: the argv
    prefix every command runs through (required), and the absolute path
    each command starts in (optional). `output_max_chars` with any
    workspace tool: the most characters of output a tool result carries
    (default 16000, at least 1000). See
    [Headless native agents](#headless-native-agents).
  - `delegates_to`: the agents `delegate` and `ask` may name, required
    exactly when the agent has one of them. Each one is a headless agent,
    Hermes or native, or a seated native agent (see
    [Delegating to a seated agent](#delegating-to-a-seated-agent)). The
    `delegates_to` edges may not form a cycle.
  - `max_open_tasks`: running tasks per agent, from `delegate` and `ask`,
    all targets together (default 3 with `delegate` or `ask`).
  - `instructions_file` and `timeout` for an agent tasks run on: the file
    sent as each task's instructions (required), and the most a task's run
    may take (default 30m; then it is stopped and the task fails). Every
    headless agent runs tasks; a seated agent only when some `delegates_to`
    names it, and only with `backend: native`.
- **`delegation`:** `poll_every` (default 5s), `result_inline_chars` (the
  most report text a notice carries, default 4000), `result_max_chars` (the
  most `get_delegate_result` and `ask` return, default 8000), `max_depth`
  (the most agents in one chain of delegate and ask calls, the first
  included; a call past it is refused in the tool result; default 3, at
  least 2).
- **`search`:** the search tool's backend, required when an agent lists
  `search` and ignored otherwise. `api: chatgpt` (default) with `provider`
  (a provider with `api: responses`) and `model`; or `api: brave` with
  `key_env` and `base_url` (default `https://api.search.brave.com/res/v1`).
- **`router`:** `enabled`, `provider` (a provider with `api: chat`),
  `model`, `timeout`, `window`, `json_mode`, `log_file`.
- **`tracing`:** `enabled`, `endpoint` (the collector's base URL; roomd
  appends `/v1/traces`), `project` (default `roomd`), `api_key_env`
  (optional; sent as `Authorization: Bearer <key>`). See
  [Tracing](#tracing-optional).
- **`check_in`:** `enabled`, `after`, `jitter`, `quiet_hours`, `timezone`,
  `max_unanswered` (see [Check-ins](#check-ins-optional)). `timezone`
  defaults to the host's local time, which is UTC in Docker.
- **`memory`:**
  - `enabled`;
  - `api_url`: Hindsight, without `/v1`;
  - `bank_id`;
  - `recall.*`: `max_tokens`, `budget`, `timeout`, `min_score`;
  - `retain.*`: `mode`, `idle_minutes`, `min_messages`, `timeout`,
    `summary`.
  - `retain.summary`: the model that writes summary-mode notes, as
    `provider` (with `api: chat`) and `model`. Each one you leave out takes
    the router's, even when the router is off, so without the block summary
    mode uses the router's model. Use it to run the infrequent summary on a
    stronger model than the per-turn router.

Secrets never go in the YAML: every `*_env` key names an environment
variable. The one exception is a ChatGPT sign-in's `token_file`, which roomd
rewrites when it refreshes the token. Relative paths resolve against the
config file's folder.

### Per-room settings

A room is either a plain id, which takes every default, or a mapping with
its own settings. These settings exist only on rooms:

```yaml
rooms:
  - "!abc:example.com"
  - id: "!def:example.com"
    name: lounge                   # label for logs
    bots: [ada, cleo]              # the cast: seated agents (default: every seated agent)
    notifier: cleo                 # posts roomd's notices; in the cast (default: first cast bot)
    max_bot_turns: 3               # bot-to-bot replies after the owed ones (default 2)
    background_after: 0s           # when a run moves to the background; 0 = always wait (default 20s)
    rules_file: rules/lounge.md    # group rules (default: rules/rules.md)
    memory: { bank_id: roomd-lounge, retain: { idle_minutes: 10 } }
    check_in: { enabled: true, after: 90m }
  - id: "!ghi:example.com"
    name: eve-dm                   # a one-to-one chat
    bots: [eve]
    rules_file: rules/dm.md        # the shipped one-to-one rules
    router: false                  # turn rules here even with router.enabled (default: router.enabled)
```

- **Cast:** turns, the router, `!explain`, `!reset`, `!continue`, memory
  participants and each bot's list of others cover only the room's cast.
- **Sync:** every bot runs its own `/sync` loop over the rooms whose cast it
  is in, so each event arrives once per bot in the room; roomd handles its
  first delivery. A loop that fails retries on its own (10 s, doubling to
  5 min) while the other loops carry on.
- **Notifier:** the bot that posts the room's notices: the busy and failure
  notices, `!explain` and the ⏩ button.
- **Rules:** `rules_file` is the system prompt; `{{name}}`, `{{user}}` and
  `{{others}}` are filled per bot. `rules/rules.md` is written for a group;
  `rules/dm.md` is written for a one-to-one chat (one bot in the cast): it
  names no other characters and tells the bot to answer every message.
- **Router:** with `router.enabled`, `router: false` makes the turn rules
  decide in that room. In a one-bot room the turn rules give every user
  message to that bot, while the router can plan nobody for "ok" or
  "thanks". `router: true` is the default and needs `router.enabled`.
- **Check-ins:** a room's `check_in` can override any of its keys; the rest
  come from the top level. A room can turn check-ins on while the top level
  leaves them off, or the other way round.
- **Memory:** rooms that name the same bank share it.
  - A room can override `recall.enabled`, `retain.enabled`,
    `retain.idle_minutes` and `retain.min_messages`.
  - The rest of the memory settings are global, and `memory.enabled` stays
    the global switch.

### Startup checks

roomd refuses to start on:

- unknown keys, missing env vars, rules files, prompt files or
  instructions files;
- a `token_file` that is missing or holds no refresh token (checked when
  roomd starts, not by `--check`), or one file named by two providers;
- an agent with command tools whose `exec` program is not on roomd's
  PATH (checked when roomd starts, not by `--check`);
- an agent config that breaks a rule under `agents.<name>` above, a
  `delegates_to` cycle (the error names its agents), or a feature of a later
  phase of docs/design/agents.md (the error names the phase);
- a config that mixes the old shape (below) with `providers`, `agents` or
  `delegation`;
- duplicate display names or room ids, or a room alias instead of a room id;
- a notifier outside its room's cast;
- a room with `router: true` while `router.enabled` is off;
- with `tracing.enabled`, a `tracing.endpoint` that is not an http(s) URL;
- a room setting (`listener`, `group_rules_file`, `max_bot_turns`,
  `background_after`) at the top level, or `listener` on a room (now
  `notifier`);
- a token that belongs to another user (`whoami`);
- a joined encrypted room while `encryption.enabled` is off;
- with encryption on, a bot device whose keys on the server roomd's store
  does not hold, or an unreadable store (a changed `pickle_key_env` secret);
- with `recovery_key_env` set and the device unsigned: a recovery key that
  does not open the account's secret storage, cross-signing keys there that
  differ from the published ones, or an account without cross-signing keys;
- a `media_dirs` entry that doesn't exist on the host it runs on.

A bot that hasn't joined one of its rooms is logged as a warning: its sync
loop joins the room as soon as `user` invites it.

`roomd -check -config <file>` runs the same config validation and exits.
It doesn't contact Matrix or look for `media_dirs`, so it runs anywhere.

### The old config shape

Configs written before the agents shape have `bots:` (seated agents, with
`mxid`, `access_token_env` and `recovery_key_env` beside `display`, and
`native.base_url`, `native.key_env`, `native.persona_file`,
`native.workers` and `native.max_open_tasks`), `workers:` (headless Hermes
agents, with `base_url`, `key_env` and `model` at the top of each) and
`tasks:` (now `delegation`). roomd still loads such a config for one
release: it converts it at startup and logs one warning naming the old keys
it found (`roomd -check` prints it too). To migrate:

- move each `bots.<name>` to `agents.<name>` and its `mxid`,
  `access_token_env` and `recovery_key_env` into `seat:`;
- give each native bot's `base_url` and `key_env` a `providers` entry and
  name it in `native.provider`; rename `persona_file` to `prompt_file`;
- turn `native.workers: [general]` into `tools: [delegate,
  get_delegate_result, cancel_delegate]` and `delegates_to: [general]` on
  the agent, and move `native.max_open_tasks` up to the agent;
- move each `workers.<name>` to `agents.<name>` with `backend: hermes`, its
  `base_url`, `key_env` and `model` under `hermes:`, and drop `type`;
- rename `tasks` to `delegation`;
- give `router.base_url` and `router.key_env` a `providers` entry and name
  it in `router.provider`; do the same for `memory.retain.summary.base_url`
  and `key_env`, or drop them to use the router's provider.

The inline `base_url` and `key_env` on the router and the summary model are
also still loaded for one release, and listed in the same warning. A
provider and an inline endpoint on the same block are refused.

## Homelab setup

Do this once, before the first message in a group room.

1. **Hermes API per character.** Each profile needs the API server on and an
   `API_SERVER_KEY`; session continuation is refused without one. roomd
   calls the character profiles directly, so their own memory and tool
   settings apply to group turns. Smoke test with a throwaway session id,
   never a `grp-…` one:
   ```bash
   curl -s http://127.0.0.1:8642/p/ada/v1/runs \
     -H "Authorization: Bearer $ROOMD_ADA_API_KEY" -H 'Content-Type: application/json' \
     -d '{"input":"say hi in one line","session_id":"roomd-smoke-ada-1","instructions":"Be brief."}'
   # → {"run_id": "run_…", "status": "started"}; then:
   curl -s http://127.0.0.1:8642/p/ada/v1/runs/<run_id> -H "Authorization: Bearer $ROOMD_ADA_API_KEY"
   ```
2. **Keep the Hermes Matrix gateways out of group rooms,** or every message
   gets two replies.
   - Give each character profile a **non-empty** `MATRIX_ALLOWED_ROOMS` that
     excludes the group rooms; a placeholder room id is fine. Empty means
     "all rooms". DMs are exempt, so they keep working.
   - Invite every bot and name the room before anyone speaks. A room with
     two members or fewer counts as a DM and bypasses the allowlist.
3. **A roomd device per bot.** Don't reuse the gateway's token. With
   encryption on, use `deploy/new-token.sh`, which makes a new device each
   time; without it, a login like this one works:
   ```bash
   curl -s -X POST http://127.0.0.1:6167/_matrix/client/v3/login -H 'Content-Type: application/json' \
     -d '{"type":"m.login.password","identifier":{"type":"m.id.user","user":"ada"},
          "password":"<password>","device_id":"ROOMD","initial_device_display_name":"roomd"}'
   ```
   Put each `access_token` in `ROOMD_<BOT>_TOKEN`. Invite each bot to its
   rooms from your own account (`user`), before or after roomd starts: each
   bot's sync loop accepts those invites for the rooms in its config as soon
   as they arrive. It leaves invites from anyone else, and to rooms not in
   its config, alone.
4. **Rooms.** With `encryption.enabled`, any room works. With it off, the
   rooms must be unencrypted, and encryption can't be turned off later.
   Create such a room with encryption off in Element Web/Desktop, or through
   the API (the result is unencrypted):
   ```bash
   curl -s -X POST http://127.0.0.1:6167/_matrix/client/v3/createRoom \
     -H "Authorization: Bearer $ROOMD_ADA_TOKEN" -H 'Content-Type: application/json' \
     -d '{"name":"Group","preset":"private_chat","invite":["@alex:example.com","@cleo:example.com"]}'
   ```

## Deploy and operate

From the Mac, with [mise](https://mise.jdx.dev):

```bash
mise run test                    # golangci-lint + go vet + race tests
mise run deploy                  # test, validate deploy/roomd.yaml, cross-build, upload, restart
mise run deploy -- --no-restart  # upload only
mise run logs                    # follow the service log
```

What `deploy/deploy.sh` does:

- **Builds:** cross-builds for the homelab's CPU.
- **Shows changes:** diffs `roomd.yaml` against the homelab's copy, and
  compares the variable names (never the values) in `roomd.env`.
- **Uploads:**
  - the binary to `~/.local/bin/roomd`, swapped in atomically;
  - `roomd.yaml`, `roomd.env`, `rules/` and `personas/` to
    `~/.config/roomd/`;
  - the unit to `~/.config/systemd/user/`.
- **Restarts:** restarts roomd. If roomd doesn't come back up, it prints the
  last log lines and exits non-zero.
- **Host:** `ROOMD_HOST` overrides the SSH host (default `homelab`).

Always edit in `deploy/`, never on the homelab, because the next deploy
overwrites the homelab's copies.

- **Rules changes:** editing a rules file changes every bot's system prompt,
  so each group session misses the prompt cache once. Run `!reset` if you
  want the bots to start clean.
- **Without mise:** build with
  `CGO_ENABLED=0 go build -tags goolm -o roomd ./cmd/roomd`
  and install the files as above. The unit expects the binary in
  `~/.local/bin`, the config in `~/.config/roomd`, and
  `loginctl enable-linger`.
- **`226/NAMESPACE` error:** if the unit fails with it, remove
  `PrivateTmp=yes`.
- **Docker:** `docker compose up -d --build` from the repository root. The
  container uses host networking, so it publishes no ports. It reads its
  secrets from `deploy/roomd.env`, and its config, rules and database live
  in `deploy/data/`. Bind-mount each `media_dirs` entry read-only at the
  same path as on the host (see `compose.yaml`).

roomd opens no ports. It only connects out to the homeserver, Hermes and,
optionally, Hindsight, the router endpoint and the tracing collector, and
everything stays on the tailnet.

### Inspecting group memory

```bash
ssh homelab 'curl -s localhost:8888/v1/default/banks/roomd-group/documents | jq'                    # what roomd wrote
ssh homelab 'curl -s "localhost:8888/v1/default/banks/roomd-group/memories/list?limit=50" | jq'     # extracted facts
ssh homelab journalctl --user -u roomd | grep 'memory:'                                            # recalls, writes, skips
```

To delete a wrong memory, delete its document:
`DELETE /v1/default/banks/<bank>/documents/<document_id>`. That also removes
the facts extracted from it.

## Development

```bash
mise run test   # golangci-lint run && go vet ./... && go test -race ./...
```

Requires Go ≥ 1.26 and builds as pure Go (no cgo, no libolm). Olm is
mautrix's goolm, selected by the `goolm` build tag: `mise.toml` sets
`GOFLAGS=-tags=goolm`, and `deploy/deploy.sh` and `.golangci.yml` name it
too. A `go` command run outside mise needs `-tags goolm`.

```
cmd/roomd             wiring, config load, sync loops, signals
cmd/routereval        replays labelled router calls against candidate models (evals/)
internal/config       YAML → validated config; secrets from env
internal/matrixio     per-bot senders, media download, per-bot /sync loops, encryption devices
internal/transcript   SQLite: messages, cursors, generations, steered messages, retain cursors, native history, sessions, tasks
internal/roster       who is who; addressee and pill detection
internal/contextbuild delta → <msg from="Name"> elements, mention rewriting
internal/silence      silence-marker detection
internal/turns        Decider interface and the plain turn rules
internal/router       LLM router (a turns.Decider that falls back to the rules)
internal/commands     !reset, !explain and !continue parsing
internal/checkin      check-in schedule: quiet hours, jitter, the opener's instruction
internal/media        inline images and MEDIA: tags out of replies; long-text splitting
internal/agent        the backend contract: Run, Reply, Image, Backend, the error sentinels
internal/hermes       backend hermes: Runs API client (start, poll, steer, stop); hermestest is a fake server
internal/native       backend native: chat and Responses clients, ChatGPT token refresh, fallback, system message, session history, the tool loop,
                      the ChatGPT web search behind the search tool;
                      nativetest fakes /chat/completions, responsestest the Responses API and the token endpoint
internal/tools        workspace tools: read, write, edit, bash (each run through an exec prefix), fetch and search
                      (behind tools.Searcher: Brave here, the ChatGPT web search in native); bravetest fakes Brave
internal/tasks        delegated tasks: sessions, delegate and ask, worker runs, polling, recovery after a restart, notices
internal/hindsight    Hindsight HTTP client (recall, retain, banks)
internal/memory       recall block and once-per-conversation retain
internal/room         the orchestrator: one worker per room, the turn chain, background runs, check-ins
internal/tracing      OTLP export and OpenInference attribute names; tracingtest is a fake collector
```

depguard in `.golangci.yml` keeps the layers apart: `agent`, `native`,
`hermes`, `tools` and `tasks` import nothing from the room layer
(`matrixio`, `room`, `router`, `turns`, `roster`, `checkin`), `native` and
`hermes` do not import each other, `agent` imports nothing from roomd
but `silence` and `tracing`, and `tools` nothing but `agent`.

## License

MIT. See [LICENSE](LICENSE).

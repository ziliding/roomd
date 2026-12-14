# Stage API: desk rooms over HTTP

Status: phase 1 is built: desk rooms, posting and the event stream (#8),
history and the command-line client `roomd chat` (#9), typing/notice/reaction
parity with Matrix rooms (#10) and the multi-client guarantees (#11).

## Problem Statement

Alex talks to the characters only through a Matrix client. A desktop
companion (a small always-on-top window that shows one character) is
planned, and Alex wants to type to the character in that window, without
opening Element or any other Matrix client.

Today roomd has no way in or out except Matrix. Every room is a Matrix
room; every message reaches the orchestrator from a bot's `/sync` loop;
every reply, notice, reaction and typing notification leaves through a
bot's Matrix account. A client that is not a Matrix client can neither send
a message to a character nor see the reply, the typing state or roomd's
notices. The only workaround is to make the companion a full Matrix client
logged in as Alex, which means an encryption device, device verification
and Alex's access token stored in the companion app.

## Solution

roomd gains a second transport next to Matrix: the **stage API**, an HTTP
server inside roomd. A room configured with `transport: stage` is a **desk
room**. It is a room like any other to the orchestrator (cast, turn rules
or router, rules file, notifier, group memory, check-ins, background
hand-off, commands), but its messages arrive by HTTP and its bots' output
leaves as Server-Sent Events.

A client (the desktop companion, or a small command-line client shipped
with roomd) does three things:

- posts Alex's message to the desk room;
- subscribes to the desk room's event stream and receives every bot reply,
  notice, reaction and typing change as it happens;
- reads the desk room's recent history when it opens.

Everything a bot does in a Matrix room it does in a desk room: the same
backends, tools, tasks and memory. The conversation lives in roomd's
transcript; it does not appear in any Matrix room.

The stage API is reachable only from the address it is told to listen on,
and every request carries a bearer token. Because a message to a desk room
starts a run of an agent that can fetch URLs and run commands, the API is
treated as a remote-execution entry point: no wildcard listen address, no
token-less mode.

## User Stories

1. As Alex, I want to type to a character in the desktop companion and get
   her reply there, so that I can talk to her without a Matrix client.
2. As Alex, I want her to be the same character as in my Matrix rooms (same
   persona, backend and tools), so that she is not a different person on my
   desk.
3. As Alex, I want a desk room to behave exactly like a Matrix room with the
   same settings (turn-taking in a group cast, one-to-one rules, background
   hand-off and its later reply, task notices, commands, the steer ✓, the ⏩
   continue offer, check-ins), so that there is one set of rules to know.
4. As Alex, I want a desk room to be able to share a group-memory bank with
   a Matrix room, so that she remembers on my desk what we said on my phone,
   and the other way round.
5. As Alex, I want to see when she is typing and to get each reply the
   moment roomd posts it, so that the conversation feels live.
6. As Alex, I want the companion to show the recent conversation when it
   opens, including what arrived while it was closed (a check-in, a
   background result), so that I miss nothing.
7. As Alex, I want two clients on the same desk room to show the same
   conversation, my own messages included, so that neither falls out of
   step.
8. As Alex, I want a client that loses the network to reconnect, reload the
   history and carry on, and a stuck client never to slow roomd, so that my
   Matrix rooms never wait for a desk client.
9. As Alex, I want a command-line client for desk rooms, so that I can try
   personas and rules from a terminal without the companion.
10. As the operator, I want the stage API reachable only at the address I
    choose and only with a token, so that an endpoint that starts agent runs
    with tools is never open to anyone else.

## Implementation Decisions

### Rooms and configuration

- A room entry gains `transport`: `matrix` (default) or `stage`. A room
  with `transport: stage` is a desk room.
- A desk room's `id` is a short name used in URLs: lowercase letters,
  digits and `-`, and it must not start with `!`. It is unique among rooms.
- Every other per-room setting means the same in a desk room: `name`,
  `bots`, `notifier`, `max_bot_turns`, `background_after`, `rules_file`,
  `router`, `memory`, `check_in`.
- A desk room's cast are seated agents, as in a Matrix room. An agent with
  no seat cannot be in a desk room.
- A new top-level `stage` block:
  - `listen`: `host:port`. Required when any desk room exists. The host is
    required and must not be unspecified (`0.0.0.0`, `::`, empty).
  - `token_env`: the environment variable that holds the bearer token.
    Required; the variable must be non-empty at startup.
- A `stage` block with no desk room is valid; the server then serves no
  room (useful for a later phase that streams Matrix rooms).
- Bot sync loops and the Matrix membership check cover Matrix rooms only,
  so a desk room needs no Matrix room, invite or sync loop.
- Desk-room runs are traced and logged like Matrix runs, labelled with the
  room's `name`.
- README.md and the example config document `transport` and the `stage`
  block in the same commit as the code.

### The stage transport (new module)

One new module owns the stage API. It has three parts:

- **Server**: the HTTP handler, token check, request limits and the event
  hub. It starts after the orchestrator runs and shuts down with roomd's
  context, closing every stream.
- **Inbound**: turns a posted message into the orchestrator's inbound
  message and calls the orchestrator's existing handler. The sender is the
  configured `user`, so the message is a trigger and commands parse as in
  Matrix. The event id is generated by the transport: `$stage_` followed by
  128 random bits in base32, unique across restarts. The handler's existing
  duplicate check and transcript recording apply unchanged.
- **Poster**: one implementation of the orchestrator's poster interface per
  bot in a desk room. It publishes events to the hub and returns the
  generated event id. It never blocks on a client. Mapping:

  | Poster call | Stage behaviour |
  | --- | --- |
  | send, send reply | `message` event (`reply_to` set for a reply) |
  | send notice | `notice` event |
  | react | `reaction` event |
  | typing on/off | `typing` event |
  | send image | returns an error (images are out of scope); the orchestrator's existing failure handling applies |
  | download | returns an error (clients cannot post images) |

- The orchestrator already records a bot's own replies in the transcript
  when it posts them, so the stage transport sends no echo back in.
- The inbound message type currently lives in the Matrix adapter. The stage
  transport constructs that type as it is. Moving it into a
  transport-neutral place is a separate, later refactor.

### Event hub

- Subscribers are per desk room. Each has a bounded buffer. A publish that
  finds a buffer full disconnects that subscriber; publishing never waits.
- Events published while nobody is subscribed are dropped. The transcript
  is the record; clients read history after connecting.
- No replay on reconnect and no `Last-Event-ID` support.
- The stream sends an SSE comment as a heartbeat every 25 seconds.

### API contract

All endpoints require `Authorization: Bearer <token>`; a missing or wrong
token gets 401 with an empty body (token compared in constant time). A room
that is not a desk room gets 404.

- `POST /stage/rooms/{room}/messages` with JSON `{"text": "..."}`. Text must
  be non-empty and at most 64 KiB; otherwise 400. The response is 202 with
  `{"id": "$stage_..."}` once the orchestrator has handled the message; the
  `user` event and the history carry the same id.
- `GET /stage/rooms/{room}/events`: `text/event-stream`. Each SSE `event:`
  line names the type; `data:` is one JSON object.
- `GET /stage/rooms/{room}/messages?limit=N`: the latest N transcript
  entries, oldest first. Default 50, at most 200.

Event payloads (every one also carries `"room"`):

```text
user      {"id", "text", "ts"}                       Alex's message, as handled
message   {"id", "agent", "text", "reply_to", "ts"}  reply_to: an id or null
notice    {"id", "agent", "text", "ts"}
reaction  {"agent", "target", "key"}
typing    {"agent", "on"}                            repeats while a run lasts
```

History entries: `{"id", "sender", "text", "ts"}`, where `sender` is
`"user"` or the agent key.

`agent` is the agent key from the config, never a Matrix id. `ts` is Unix
milliseconds. Clients ignore event types and fields they do not know.

### Command-line client

- A small client ships with roomd: it reads the stage URL, room and token
  (from an environment variable), prints the recent history, then sends each
  line read from stdin and prints the events from the stream as
  `[Ada] text`, with typing and notices shown on their own lines.
- It uses only the standard library.

### Security

- The stage API carries decrypted conversation text in plain HTTP. The
  supported deployments are loopback, or a tailnet address where the
  tailnet encrypts the traffic. README.md states this.
- Posting to a desk room starts agent runs with the cast's tools (fetch,
  search, delegation, a helper's commands). The token is therefore as
  sensitive as the bots' access tokens.
- A request names only a desk room; the cast comes from the config. No
  request can bring another agent into a room or reach a Matrix room.

## Testing Decisions

- A good test drives the stage API the way a client does (HTTP requests and
  the event stream) and asserts on what a client sees: events, their order,
  their payloads, status codes. It does not inspect the hub, the poster or
  the orchestrator's internals.
- **One new seam: the stage API over HTTP, in process.** Tests start the
  stage server with `httptest` on top of a real orchestrator whose bots run
  on the fake Hermes Runs server (`hermestest`), the same way the room
  tests wire an orchestrator today.
- Through that seam, the tests cover:
  - a message, typing on and off around the run, and the reply;
  - parity with Matrix rooms (user story 3): a long reply split into
    several `message` events; a background hand-off notice, then the later
    reply with `reply_to` set to the message that asked; a task notice;
    `!reset`, `!continue` and `!explain`; the steer ✓ as a `reaction`; the ⏩
    offer at the bot-to-bot cap; turn-taking in a two-bot cast; a check-in
    posted with no subscriber, then found in the history;
  - two subscribers receiving the same events, the `user` event included,
    with the id that `POST` returned;
  - a stuck subscriber dropped while another keeps receiving;
  - 401, 404 and 400 responses, and shutdown closing the stream.
- The command-line client is tested through the same seam: it runs against
  that in-process server, with stdin and stdout as buffers.
- Configuration rules (`transport`, desk-room ids, `stage.listen`,
  `stage.token_env`, desk rooms skipped by sync and membership checks) are
  tested with the existing config tests' style: a config in, the error or
  the derived settings out.
- Prior art: the room package's harness (orchestrator, `hermestest` server,
  fake posters that record posts, notices, reactions and typing), and
  `hermestest` itself as the model for an in-process HTTP fake.
- `mise run test` (golangci-lint, `go vet`, race tests) is green before the
  change is done.

## Alternatives considered

| Option | Why not chosen | When it is the better choice |
| --- | --- | --- |
| The companion is a Matrix client logged in as Alex | It needs an encryption device, verification and Alex's access token in the companion, and it still gets no run state or emotions from roomd. | When a conversation must continue across the desk and the phone in one Matrix room. |
| Custom fields on Matrix events | The companion would still have to be a decrypting Matrix client. | When roomd should open no port of its own. |
| WebSocket instead of SSE | Messages go in by `POST`; the stream is one-way. SSE needs no library and reconnects simply. | When the companion sends a steady flow back (input while speaking, pointer events). |
| An OpenAI-compatible endpoint | It is one stateless request per reply: no typing, notices, background results, check-ins or group casts. | When an external front end should use a roomd character as its model. |

## Out of Scope

- Emotion and motion markers in replies (the `<|ACT ...|>` protocol) and
  their fields on `message` events. The event vocabulary leaves room for
  them as additive fields.
- A run-phase event beyond typing (`thinking`, `busy`, `idle` as explicit
  states).
- Streaming Matrix rooms' events to the companion (a poster decorator on
  Matrix rooms). The `stage` block is shaped so this can be added.
- Images in either direction, reactions posted by clients (the ⏩ button is
  answered with `!continue`), edits and redactions.
- Mirroring a desk room into a Matrix room.
- TLS inside roomd; multiple tokens or per-client permissions.
- The desktop companion itself (window, rendering, animation).
- Moving the inbound message type out of the Matrix adapter.

## Further Notes

- This is phase 1 of four: (1) desk rooms and the stage API; (2) emotion and
  motion markers carried on `message` events and stripped from Matrix
  posts; (3) the desktop companion as a stage API client; (4) optional
  streaming of Matrix rooms, after which the browser extension that reads
  Element Web can retire.
- The orchestrator already separates turn-taking from transport through its
  poster interface and its inbound handler; desk rooms use those two seams
  and add no new abstraction to the core. A transport-neutral core (for a
  CLI room type, other chat platforms) is deferred until a third transport
  needs it.
- Whether a desk room and a Matrix room should share group memory is the
  operator's choice: name the same bank in both.

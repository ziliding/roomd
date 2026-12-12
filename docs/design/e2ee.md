# End-to-end encrypted rooms

Status: phases 1 and 2 are implemented (`internal/matrixio/crypto.go`).

## Goal

roomd's bots read and post in end-to-end encrypted rooms. Rooms whose
encryption is on, such as a direct chat that Element encrypts by default,
then need no workaround.

## Phase 1: encrypted rooms work

`encryption.enabled` turns it on for every bot:

```yaml
encryption:
  enabled: true
  pickle_key_env: ROOMD_PICKLE_KEY # secret that encrypts the stored keys
  store_dir: crypto                # default; one SQLite file per bot
```

With it off (or the block absent), roomd works as it did before: a joined
encrypted room stops startup.

### Devices

Each bot's access token belongs to one Matrix device. With encryption on,
that device's identity and one-time keys are created by roomd and live only
in roomd's store, `<store_dir>/<bot>.db`, which belongs to the deployment.

- At the first start with an empty store, roomd creates the device's keys
  and uploads them.
- At later starts it loads them and checks that the server holds the same
  identity key.
- If the server already holds keys for the device and the store is empty
  (another client, such as Element, used this token's device, or the
  store was lost), roomd stops at startup and names the bot. The fix is a
  fresh access token for that bot, made by a login that creates a new
  device: `deploy/new-token.sh`.
- The store keeps one account per device id, so a fresh token starts a new
  account in the same file.

Device keys are never replaced on the server, because Matrix clients pin
them: a device whose identity key changes is treated as an attack.

The pickle key encrypts the stored Olm account and Megolm sessions. It comes
from the env var named by `pickle_key_env`, like every other secret.
Changing it makes the store unreadable, and then every bot needs a fresh
token.

### Sync

mautrix's `cryptohelper` attaches to each bot's own sync loop.

- To-device messages bring the room keys. The loop decrypts each
  `m.room.encrypted` timeline event and passes the result to the same
  handlers as a plain event, so messages and reactions read the same in
  both kinds of room. An event whose key has not arrived yet waits up to
  25 seconds and requests the key. An event that still fails is logged
  as a warning (`could not decrypt a message`) and dropped.
- The since-token is kept in the store across restarts. The to-device
  queue and device-list changes then carry over, so keys sent while roomd
  was down are received. The sync filter is uploaded again at every start,
  so a changed room list takes effect.
- Because the loop's syncs then carry only invites sent after the last run,
  each start also runs one sync without a since-token, filtered down to the
  invites of the bot's rooms, and accepts the user's pending invites. A room
  added to the config after its invite arrived is then joined at the next
  start.
- The startAt filter still drops everything sent before startup.
- The timeline filter adds `m.room.member`, `m.room.encryption` and
  `m.room.history_visibility`, which the state store needs to know who
  should receive room keys. At startup each bot loads the member list and
  encryption state of every joined room, so a room added to the config
  later has them as well.

### Sending

- Text, replies, notices and images go through `SendMessageEvent`, which
  encrypts for a room the state store marks encrypted. Room keys go to every
  device of every joined or invited member, verified or not.
- An image for an encrypted room is encrypted (AES-CTR, `attachment`)
  before upload and posted with `file` instead of `url`.
- Reactions and typing notifications stay unencrypted, as the Matrix spec
  and mautrix send them.

### Images received

An image in an encrypted room carries `file` (mxc URI, key, IV, hash). The
transcript stores the decryption info as JSON in the `media_key` column
next to `media_url`, and `Download` decrypts with it. roomd.db already
holds the conversation in plain text, so the key adds nothing it did not
already expose.

### Build

goolm, mautrix's pure-Go Olm, is selected with the `goolm` build tag:
`mise.toml` sets `GOFLAGS=-tags=goolm`, and `deploy/deploy.sh` and
`.golangci.yml` name the tag too. The crypto store uses `modernc.org/sqlite`
through `dbutil`. The deployed binary is built with `CGO_ENABLED=0`; a cgo
build (the race tests) also compiles `mattn/go-sqlite3`, which
`cryptohelper` imports and roomd leaves unused.

### What Element shows

Without phase 2, the bots' devices are not cross-signed. Element marks their
messages as sent from an unverified device. With Element's setting that
excludes insecure devices turned on, it neither shows those messages nor
sends keys to those devices. Phase 2 removes the marker.

## Phase 2: cross-signed bot devices

Element trusts a device that its owner's self-signing key has signed, and
marks every other device of a user with cross-signing as unverified. The
bot accounts already have cross-signing keys and secret storage, set up by
the Hermes Matrix gateways, whose devices are signed. Phase 2 signs roomd's
device the same way.

- `bots.<key>.recovery_key_env` (optional, needs `encryption.enabled`)
  names the env var holding the account's recovery key, the same key the
  Hermes profile uses as `MATRIX_RECOVERY_KEY`.
- At each start, after the device keys are ready, roomd reads the device's
  signatures from the server (`CrossSignDevice`):
  - signed by the account's published self-signing key: nothing to do, and
    the recovery key is not used;
  - unsigned with a recovery key: roomd opens secret storage with it, reads
    the cross-signing private keys, checks that the self-signing key matches
    the published one, signs the device and uploads the signature, then
    drops the private keys from memory;
  - unsigned without a recovery key: a warning names the missing key, and
    roomd runs unverified as in phase 1.
- A recovery key that does not open secret storage, secret storage whose
  self-signing key differs from the published one (the keys were reset),
  or an account without cross-signing keys stops startup with that reason.
- The signature lives on the server, so the recovery key is needed only for
  an unsigned device: once each bot's device shows `device is cross-signed`,
  `recovery_key_env` can be removed. A fresh token's new device needs it
  again once.
- roomd never creates or resets cross-signing keys, and it does not verify
  other users. Alex sees the bots' messages without the unverified-device
  marker; verifying a bot's identity from Element remains Alex's choice.

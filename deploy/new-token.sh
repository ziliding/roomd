#!/usr/bin/env bash
# Prints a fresh access token for one bot: a password login that creates a
# new device, so roomd's encryption owns that device's keys
# (docs/design/e2ee.md). The password is read from the terminal and goes to
# the homeserver only. Put the printed token in the bot's access_token_env
# variable in deploy/roomd.env.
#
#   deploy/new-token.sh <homeserver-url> <bot user, e.g. ada>
set -euo pipefail

usage="usage: deploy/new-token.sh <homeserver-url> <bot user>"
hs=${1:?$usage}
user=${2:?$usage}
command -v jq >/dev/null || { echo "new-token.sh needs jq" >&2; exit 1; }

read -rsp "Password for $user: " password
echo >&2
device="ROOMD$(date +%Y%m%d%H%M%S)"
body=$(jq -n --arg u "$user" --arg p "$password" --arg d "$device" \
  '{type: "m.login.password", identifier: {type: "m.id.user", user: $u}, password: $p,
    device_id: $d, initial_device_display_name: "roomd"}')
unset password
resp=$(curl -sS -X POST "${hs%/}/_matrix/client/v3/login" \
  -H 'Content-Type: application/json' --data-binary @- <<<"$body")
token=$(jq -r '.access_token // empty' <<<"$resp")
if [[ -z $token ]]; then
  echo "login failed: $(jq -r '.error // .' <<<"$resp")" >&2
  exit 1
fi
echo "created device $(jq -r .device_id <<<"$resp") for $(jq -r .user_id <<<"$resp"); its token:" >&2
echo "$token"

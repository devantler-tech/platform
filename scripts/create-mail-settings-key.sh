#!/usr/bin/env bash
# Creates the key with which Crossplane changes the mail server's settings
# (monorepo#5328). It can read and change settings, delete nothing and change no
# account. The permissions are in create-mail-settings-key.permissions.json.
#
# Only an administrator can run it. First create an API key in the mail server's
# web interface: description "temporary", permissions "Inherit", expiring today.
# Copy it and run this script. It takes that key from the clipboard, puts the new
# one there instead, and deletes the temporary one. It prints neither.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

readonly server="${MAIL_SERVER_URL:-https://stalwart.platform.devantler.tech}"

fail() {
  echo "$1" >&2
  exit 1
}

temporary="$(pbpaste)"
# A wrong key counts as a failed sign-in, so refuse what cannot be one.
[[ "${temporary}" =~ ^[A-Za-z0-9._~+/=-]{20,255}$ ]] || fail "The clipboard holds no key."

# Runs the JMAP calls on stdin. The key goes through a file descriptor, so it is
# not in the process list.
jmap() {
  jq -c '{using: ["urn:ietf:params:jmap:core", "urn:stalwart:jmap"], methodCalls: .}' |
    curl --disable --silent --show-error --fail --max-time 20 \
      --config <(printf 'header = "Authorization: Bearer %s"\n' "${temporary}") \
      --header 'Content-Type: application/json' --data-binary @- "${server}/jmap"
}

ids="$(jq -n '[["x:ApiKey/get", {properties: ["id", "description"]}, "0"]]' | jmap |
  jq -r '.methodResponses[0][1].list[] | select(.description == "temporary") | .id')" ||
  fail "The mail server did not accept the key."
[[ "${ids}" =~ ^[a-z0-9]+$ ]] || fail 'There must be exactly one key with the description "temporary".'

secret="$(jq '[["x:ApiKey/set", {create: {key: {
  description: "Crossplane mail settings",
  permissions: {"@type": "Replace", permissions: .}
}}}, "0"]]' create-mail-settings-key.permissions.json | jmap |
  jq -er '.methodResponses[0][1].created.key.secret')" || fail "The mail server did not create the key."

printf '%s' "${secret}" | pbcopy
echo "The new key is on the clipboard."

jq -n --arg id "${ids}" '[["x:ApiKey/set", {destroy: [$id]}, "0"]]' | jmap |
  jq -e '.methodResponses[0][1].destroyed | length == 1' >/dev/null ||
  fail "The temporary key is still there: delete it in the web interface."
echo "The temporary key is deleted."

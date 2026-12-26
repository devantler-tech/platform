#!/usr/bin/env bash
# Creates the key with which Crossplane changes the mail server's settings
# (monorepo#5328). It can read and change settings, delete nothing and change no
# account. The permissions are in create-mail-settings-key.permissions.json.
#
# Only an administrator can run it. First create an API key in the mail server's
# web interface: description "temporary", permissions "Inherit", expiring tomorrow.
# Copy it and run this script. It takes that key from the clipboard, puts the new
# one there instead, and deletes the temporary one. It prints neither. To replace
# the key later, delete the old one in the web interface first.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

readonly server="${MAIL_SERVER_URL:-https://stalwart.platform.devantler.tech}"
readonly description="Crossplane mail settings"
readonly restart="Delete \"temporary\" and \"${description}\" in the web interface, then start again."

fail() {
  echo "$1" >&2
  exit 1
}

# The keys travel in the request. Only a test server on this Mac may use HTTP.
[[ "${server}" == https://* || "${server}" =~ ^http://127\.0\.0\.1:[0-9]+$ ]] || fail "The server's address must use HTTPS."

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

keys="$(jq -n '[["x:ApiKey/get", {properties: ["id", "description", "permissions"]}, "0"]]' | jmap |
  jq -ce '.methodResponses[0][1].list')" || fail "The mail server did not accept the key."
jq -e --arg description "${description}" 'all(.description != $description)' <<<"${keys}" >/dev/null ||
  fail "A key with the description \"${description}\" exists already. Delete it in the web interface first."
# The key in use must be the one deleted below, so it must be the only one here
# that can create keys.
id="$(jq -er '[.[] | select(.permissions | ."@type" != "Replace" or .permissions.sysApiKeyCreate)] |
  select(length == 1 and .[0].description == "temporary") | .[0].id' <<<"${keys}")" ||
  fail 'Your account must have exactly one key that can create keys, with the description "temporary".'

reply="$(jq --arg description "${description}" '[["x:ApiKey/set", {create: {key: {
  description: $description,
  permissions: {"@type": "Replace", permissions: .}
}}}, "0"]]' create-mail-settings-key.permissions.json | jmap)" ||
  fail "The mail server did not confirm the key. ${restart}"
# A refusal names its reason and never holds a key. An account may have five keys, and
# may not pass on rights that it does not have, so a mailbox account is refused too.
if reason="$(jq -er '.methodResponses[0][1] | (.notCreated.key // select(.type)) |
  "\(.type): \(.description // "no description")"' <<<"${reply}")"; then
  fail "The mail server refused the key (${reason})."
fi
secret="$(jq -er '.methodResponses[0][1].created.key.secret' <<<"${reply}")" ||
  fail "The mail server did not confirm the key. ${restart}"

printf '%s' "${secret}" | pbcopy ||
  fail "The clipboard did not take the key. ${restart}"
echo "The new key is on the clipboard."

jq -n --arg id "${id}" '[["x:ApiKey/set", {destroy: [$id]}, "0"]]' | jmap |
  jq -e '.methodResponses[0][1].destroyed | length == 1' >/dev/null ||
  fail 'The new key is good, but the temporary one is still there: delete "temporary" in the web interface.'
echo "The temporary key is deleted."

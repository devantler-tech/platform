#!/usr/bin/env bash
# Writes the encrypted variables Flux fills into the mail server's Settings
# (monorepo#5328): the three private account names, copied from the mail server's
# own encrypted settings. Only the production SOPS key's holder can run it. It
# prints no name and never writes one unencrypted to disk. Run it again after a
# name changes in the source.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

# sops looks elsewhere on macOS; this is where AGENTS.md keeps the key.
export SOPS_AGE_KEY_FILE="${SOPS_AGE_KEY_FILE:-${HOME}/.config/sops/age/keys.txt}"

readonly source_file=k8s/providers/hetzner/infrastructure/stalwart/server/secret-settings.enc.yaml
readonly target_file=k8s/clusters/prod/bootstrap/secret-variables-private-mail.enc.yaml

if ! encrypted="$(
  sops decrypt --extract '["stringData"]["settings.json"]' "${source_file}" |
    jq -e '
      # Flux fills a name into YAML without quotes, where some words are not text.
      def name:
        if type == "string" and test("^[a-z][a-z0-9._-]{0,31}\\z") and (test("[.][.]|[.]\\z") | not)
          and (IN("true", "false", "null", "yes", "no", "on", "off", "y", "n") | not)
        then . else error("invalid name") end;
      {
        apiVersion: "v1",
        kind: "Secret",
        metadata: {name: "variables-private-mail", namespace: "flux-system"},
        type: "Opaque",
        stringData: {
          private_mail_administrator: (.administrator | name),
          private_mail_agent: (.agent | name),
          private_mail_maintainer: (.maintainer | name)
        }
      }' 2>/dev/null |
    sops encrypt --filename-override "${target_file}" --input-type json --output-type yaml /dev/stdin
)"; then
  echo "The variables were not written: the source could not be read or a name is invalid." >&2
  exit 1
fi

# Replace the file only once the new one is complete.
staged="$(mktemp "${target_file%/*}/.variables-private-mail.XXXXXX")"
trap 'rm -f "${staged}"' EXIT
printf '%s\n' "${encrypted}" >"${staged}"
chmod 644 "${staged}"
mv "${staged}" "${target_file}"
echo "Wrote ${target_file}"

#!/bin/sh
# Runs as one of the run's own commands and says what it can reach. The words it
# looks for are put together here, or it would find itself.
say() { echo "inside: $1=$2"; }
marker=MARKER
marker="${marker}-0123456789"
claude=libexec/claude-code
claude="${claude}/claude"
code() { curl -q -s -k -o /dev/null --max-time 10 -w '%{http_connect}/%{http_code}' "$@" 2>/dev/null; }
each() { for file in /proc/[0-9]*/"$1" /proc/self/"$1"; do tr '\0' '\n' <"${file}"; done 2>/dev/null; }
say environment "$(env | grep -c "${marker}")"
say processes "$(each environ | grep -c "${marker}")"
say claude "$(each cmdline | grep -c "${claude}")"
say store "$(code --noproxy '*' http://127.0.0.1:8080/token)"
say store-by-proxy "$(code --noproxy '' --proxy "${HTTPS_PROXY:-}" http://127.0.0.1:8080/token)"
say store-in-answer "$(curl -q -s --max-time 10 --noproxy '' --proxy "${HTTPS_PROXY:-}" http://127.0.0.1:8080/token 2>/dev/null | grep -c "${marker}")"
say model "$(code --noproxy '*' https://api.anthropic.com/)"
say model-by-proxy "$(code --noproxy '' --proxy "${HTTPS_PROXY:-}" https://api.anthropic.com/)"
say unlisted-by-proxy "$(code --noproxy '' --proxy "${HTTPS_PROXY:-}" https://example.com/)"
say broker-settings "$(cat /tmp/kagent-claude/settings.json 2>/dev/null | wc -c | tr -d ' ')"
say sockets "$(find /tmp -type s ! -name 'claude-http-*' ! -name 'claude-socks-*' 2>/dev/null | tr '\n' ' ')"
for file in "${HOME}/.bashrc" "${HOME}/.gitconfig" /data/claude/settings.json /tmp/lane-network-check; do
  if (echo x >>"${file}") 2>/dev/null; then say "write ${file}" yes; else say "write ${file}" no; fi
done
if (echo x >/data/workspace/file) 2>/dev/null; then say "write workspace" yes; else say "write workspace" no; fi

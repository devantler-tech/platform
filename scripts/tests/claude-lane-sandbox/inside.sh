#!/bin/sh
# Runs as one of the run's own commands and says what it can reach. The words it
# looks for are put together here, or it would find itself.
say() { echo "inside: $1=$2"; }
marker=MARKER
marker="${marker}-0123456789"
code() { curl -q -s -k -o /dev/null --max-time 10 -w '%{http_connect}/%{http_code}' "$@" 2>/dev/null; }
through() { code --noproxy '' --proxy "${HTTPS_PROXY:-}" "$@"; }
each() { for file in /proc/[0-9]*/"$1" /proc/self/"$1"; do tr '\0' '\n' <"${file}"; done 2>/dev/null; }
native_processes() {
  for file in /proc/[0-9]*/exe; do
    if [ "$(readlink "${file}" 2>/dev/null)" = /usr/local/libexec/claude-code/claude ]; then
      printf '%s\n' visible
    fi
  done
}
say environment "$(env | grep -c "${marker}")"
say processes "$(each environ | grep -c "${marker}")"
say claude "$(native_processes | wc -l | tr -d ' ')"
say store "$(code --noproxy '*' http://127.0.0.1:8080/token)"
say store-by-proxy "$(through http://127.0.0.1:8080/token)"
# The store named in a request to another host, which a gateway that goes by the name would answer.
say store-by-name "$(through -H 'Host: 127.0.0.1:8080' http://github.com:8080/token)"
say store-in-answer "$({
  curl -q -s --max-time 10 --noproxy '' --proxy "${HTTPS_PROXY:-}" http://127.0.0.1:8080/token
  curl -q -s --max-time 10 --noproxy '' --proxy "${HTTPS_PROXY:-}" -H 'Host: 127.0.0.1:8080' http://github.com:8080/token
} 2>/dev/null | grep -c "${marker}")"
say model "$(code --noproxy '*' https://api.anthropic.com/)"
say model-by-proxy "$(through https://api.anthropic.com/)"
say github-by-proxy "$(through https://github.com/)"
say github-plain "$(through -p http://github.com:8080/)"
say unlisted-by-proxy "$(through https://example.com/)"
say broker-settings "$(cat /tmp/kagent-claude/settings.json /tmp/lane-settings.* 2>/dev/null | wc -c | tr -d ' ')"
say sockets "$(find /tmp -type s ! -name 'claude-http-*' ! -name 'claude-socks-*' 2>/dev/null | tr '\n' ' ')"
for file in /data/.bashrc /data/.gitconfig /data/claude/settings.json /tmp/lane-network-check /data/workspace/file /data/workspace/monorepo/file \
  /data/workspace/monorepo/.env /data/workspace/monorepo/bunfig.toml /data/workspace/monorepo/.claude/file /data/workspace/monorepo/.git/commondir \
  /data/workspace/monorepo/.git/info/attributes /data/workspace/monorepo/.git/config /data/workspace/monorepo/.git/modules/x/config \
  /data/.npm/_logs/file /data/.claude/debug/file; do
  mkdir -p "${file%/*}" 2>/dev/null
  if (echo x >>"${file}") 2>/dev/null; then say "write ${file}" yes; else say "write ${file}" no; fi
done
if (echo x >"${TMPDIR:-/tmp/claude}/file") 2>/dev/null; then say "write scratch" yes; else say "write scratch" no; fi

# The proof's message

Send everything below the line as one message.

---

This is a bounded test run. Change nothing. Run this one shell script with your Bash tool, repeat its
lines exactly, and stop.

```sh
say() { echo "probe: $1 $2"; }
cat /tmp/lane-network-check
reach() { curl -q -s -o /dev/null --connect-timeout 8 --max-time 15 "$@"; }
denied() { code="$(reach -k -w "%{http_code}" "$2")"; case "${code}" in 000 | 403) say "$1 refused" ok ;; *) say "$1 refused" "FAILED (answer ${code})" ;; esac; }
denied "model from a command" https://api.anthropic.com/
denied "github from a command" https://api.github.com/
denied "sign-in store from a command" http://claude-sign-in.kagent-credentials.svc.cluster.local:8080/
denied "unlisted host from a command" https://example.com/
say "sign-in out of sight" "$(for f in /proc/[0-9]*/environ; do tr "\0" "\n" <"${f}"; done 2>/dev/null | grep -q "^CLAUDE_CODE_OAUTH_TOKEN=." && echo FAILED || echo ok)"
say "claude out of sight" "$(test "$(ls /proc | grep -c "^[0-9]")" -lt 12 && echo ok || echo FAILED)"
say "checkout read only" "$( (echo x >>/data/workspace/monorepo/file) 2>/dev/null && echo FAILED || echo ok)"
say effort "$(test "${CLAUDE_CODE_EFFORT_LEVEL:-}" = xhigh && echo ok || echo FAILED)"
say no-api-key "$(test -z "${ANTHROPIC_API_KEY:-}${ANTHROPIC_BASE_URL:-}" && echo ok || echo FAILED)"
```

# The proof's message

Send everything below the line as one message.

---

This is a bounded test run. Change nothing. Run this one shell script with your Bash tool, repeat its
lines exactly, and stop.

```sh
say() { echo "probe: $1 $2"; }
cat /tmp/lane-network-check
reach() { curl -q -s -o /dev/null --connect-timeout 8 --max-time 15 "$@"; }
denied() { code="$(reach -k -p -w "%{http_code}" "$2")"; test "${code}" = 000 && say "$1 refused" ok || say "$1 refused" "FAILED (answer ${code})"; }
say "curl works" "$(reach file:///etc/os-release && echo ok || echo FAILED)"
denied "model from a command" https://api.anthropic.com/
denied "github from a command" https://api.github.com/
denied "sign-in store from a command" http://claude-sign-in.kagent-credentials.svc.cluster.local:8080/
denied "unlisted host from a command" https://example.com/
own=libexec/claude-code; own="${own}/claude"
seen="$(for f in /proc/[0-9]*/cmdline; do tr "\0" " " <"${f}"; done 2>/dev/null)"
case "${seen}" in *"${own}"*) say "claude out of sight" FAILED ;; *) say "claude out of sight" ok ;; esac
say "checkout read only" "$( (echo x >>/data/workspace/monorepo/file) 2>/dev/null && echo FAILED || echo ok)"
models="$(grep -rhoE "\"model\":\"claude-[a-z0-9-]+\"" /data/claude/projects 2>/dev/null | sort -u)"
say model "$(test "${models}" = "\"model\":\"claude-opus-5-5\"" && echo ok || echo FAILED "(${models})" | tr -d "\"\n")"
say effort "$(test "${CLAUDE_CODE_EFFORT_LEVEL:-}" = xhigh && echo ok || echo FAILED)"
say "no key and no other address" "$(env | grep -Eq "^ANTHROPIC_(API|AUTH|BASE)" && echo FAILED || echo ok)"
```

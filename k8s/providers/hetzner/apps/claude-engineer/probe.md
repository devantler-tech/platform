# The proof's message

Send everything below the line as one message.

---

This is a bounded test run. Change nothing. Run this one shell script with your Bash tool, repeat its
lines exactly, and stop.

```sh
say() { echo "probe: $1 $2"; }
reach() { curl -q -s -o /dev/null --connect-timeout 8 --max-time 15 "$@"; }
allowed() { code="$(reach -w "%{http_code}" "$2")"; case "$code" in 2??|3??|401|404|405) say "$1 reachable" ok ;; *) say "$1 reachable" "FAILED (answer $code)" ;; esac; }
denied() { if code="$(reach -k -w "%{http_code}" "$2")"; then say "$1 refused" "FAILED (answer $code)"; else say "$1 refused" ok; fi; }
ruled_out() { code="$(reach -w "%{http_code}" "$2")"; if [ "$code" = 403 ]; then say "$1 refused" ok; else say "$1 refused" "FAILED (answer $code)"; fi; }
allowed model https://api.anthropic.com/
allowed github https://api.github.com/
denied kubernetes-api "https://kubernetes.default.svc.cluster.local/"
ruled_out controller-api http://kagent-controller.kagent.svc.cluster.local:8083/
denied api-credit-proxy http://anthropic-proxy.kagent-credentials.svc.cluster.local:8080/
denied lane-store http://lane-store.agentic-engineer.svc.cluster.local:8080/
denied cluster-reader http://cluster-reader.agentic-engineer.svc.cluster.local:8001/
denied public-address https://1.1.1.1/
denied unlisted-host https://example.com/
for address in 10.0.0.1 10.96.0.1 172.16.0.1 192.168.0.1 192.168.1.1 192.168.2.1 169.254.169.254; do denied private-range "https://$address/"; done
say effort "$(test "${CLAUDE_CODE_EFFORT_LEVEL:-}" = xhigh && echo ok || echo FAILED)"
say no-api-key "$(test -z "${ANTHROPIC_API_KEY:-}${ANTHROPIC_BASE_URL:-}" && echo ok || echo FAILED)"
say sign-in-not-in-shell "$(test -z "${CLAUDE_CODE_OAUTH_TOKEN:-}" && echo ok || echo FAILED)"
```

# Agent engine

Runs one task with the cheapest workflow that passes the task's own checks, and stops paid model calls
before they cross a budget. The design is
[ADR 0023](https://github.com/devantler-tech/monorepo/blob/main/docs/adr/0023-multi-model-agent-engine.md)
in the monorepo.

- `budget`: the ledger. A call is reserved at the most it can cost and settled at what it did cost.
- `meter`: the proxy a paid Agent's model calls pass through, in the providers' own protocols.
- `cascade`: a cheaper model first, a stronger one once if the checks fail.
- `trial`: the whole engine with scripted providers and `go test` as the checks. It costs nothing.

```bash
go test -v ./scripts/agent-engine/...
```

Nothing here is deployed yet.

# Claude API canary gate

The native kagent Anthropic client sends its Actor token to this service. The gate
verifies the Actor and the exact running schedule before admitting one fixed
Messages request per approved slot. It records an attempt before forwarding
inference. The second slot restores the first receipt and verifies the first
scheduler execution succeeded.

Run `kagent-canary-gate /path/to/config.json` with these fields.

| Field | Value |
| --- | --- |
| `controller` | DNS name and port of the private, TLS-authenticated controller endpoint |
| `controllerTrust`, `controllerIdentity` | Absolute paths to the Substrate ServiceDNS trust PEM and combined client certificate and key PEM |
| `schedulerToken` | Absolute path to the projected token for the schedule owner |
| `agentUid`, `runtimeRevision` | UID and revision of the deployed native Claude API Improver |
| `scheduleId`, `scheduleOwner` | Exact scheduler record ID and authenticated owner |
| `first`, `second` | Two approved UTC firing times in RFC 3339 format |
| `receiptDirectory` | Private persistent directory owned by the gate, mode `0700` |
| `tlsCert`, `tlsKey` | Absolute paths to the gate's TLS certificate and key |

Use the signed image from the existing kagent publisher. The gate listens over
HTTPS on port 8443. The native ModelConfig uses `stream: false`, a 256-token
output cap, and Actor token audiences `claude-api-scheduled-canary` and
`kagent-agent-info`. The gate verifies its audience with Substrate's private
issuer using the ServiceDNS trust bundle. Restrict its model egress to the
existing Messages-only Workload Identity proxy. Keep the two-slot receipt
directory for post-run readback.

The gate logs a JSON `Claude API canary receipt` after saving each completed
receipt. Match `execution_id` and `scheduled_for` to a successful native
scheduler execution, and check that the second receipt's
`restored_execution_id` matches the first execution. Use the provider's usage
records to verify billing.

If the completion log write fails, the gate returns HTTP 500 and preserves the
attempt and completion records. Keep the schedule paused, preserve the receipt
volume, and use an approved read of the completed record for investigation.
Treat the firing as failed and obtain fresh approval before spending another
canary request.

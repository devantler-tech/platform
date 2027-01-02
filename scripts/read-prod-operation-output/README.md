# Read a production operation's output

This repository's Actions logs are public. A dispatched production operation
(`.github/workflows/prod-operation.yaml`) therefore publishes only its exit
status and its stdout/stderr encrypted with age to the production SOPS
recipient. Anyone can see that a run happened and how it ended. The key holder
can decrypt what it printed. [Production recipient](../../.sops.yaml)

To read a run:

```sh
go run ./scripts/read-prod-operation-output <run-id>
```

It fetches the run's job logs with your `gh` login, extracts each encrypted
block and decrypts it locally with age 1.3 or later.
The identity file is `AGE_IDENTITY_FILE`, then `SOPS_AGE_KEY_FILE`, then
`~/.config/sops/age/keys.txt`. The plaintext is printed only on your terminal.

## Operations the agents may start

The agents' two GitHub Apps may start the operations below on `main`. Every other operation still needs `devantler`, and `prod-operation.yaml` refuses it before it uses a credential.

These only read:

| Workflow | Operation to choose or type |
| --- | --- |
| `observe-kagent-identities.yaml` | `observe-kagent-identities` |
| `observe-runtime-health.yaml` | `observe-runtime-health` |
| `read-alert-routes.yaml` | `read-alert-routes` |
| `recreate-waiting-pods.yaml` | `observe-waiting-pods` |
| `verify-mail-settings.yaml` | `verify-mail-settings` |
| `verify-stalwart-generated-secrets.yaml` | `verify-stalwart-generated-secrets` |

These repair one server or the listed pods. They need the number of the issue that says why. The
run's name then shows the operation, the account and that issue:

| Workflow | Operation to choose and type |
| --- | --- |
| `retire-registry-sign-in.yaml` | `restart-worker-<n>`, or `open-worker-<n>` after a lost run |
| `recreate-waiting-pods.yaml` | `recreate-waiting-pods` |

Start a server restart as the last act of a run. It waits up to 20 minutes until no agent run is
active, and does nothing if there is no such gap.

An agent sees `PROD_OPERATION_EXIT` in the log. What the exit status means is described at the
top of each program. The rest of the output stays encrypted.

To add an operation, first check that its program creates, changes and deletes nothing, or that
it repairs one thing and refuses when something could be lost. Then add
its name, program and arguments to the guard in `prod-operation.yaml`, to its test and to this
table.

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

## Checks the agents may start

The agents' two GitHub Apps may start the operations below on `main`. They only read. Every
other operation still needs `devantler`, and `prod-operation.yaml` refuses it before it uses a
credential.

| Workflow | Operation to choose or type |
| --- | --- |
| `observe-kagent-identities.yaml` | `observe-kagent-identities` |
| `observe-runtime-health.yaml` | `observe-runtime-health` |
| `read-alert-routes.yaml` | `read-alert-routes` |
| `recreate-waiting-pods.yaml` | `observe-waiting-pods` |
| `verify-mail-settings.yaml` | `verify-mail-settings` |
| `verify-stalwart-generated-secrets.yaml` | `verify-stalwart-generated-secrets` |

An agent sees `PROD_OPERATION_EXIT` in the log. What the exit status means is described at the
top of each program. The rest of the output stays encrypted.

To add an operation, first check that its program creates, changes and deletes nothing. Then add
its name, program and arguments to the guard in `prod-operation.yaml`, to its test and to this
table.

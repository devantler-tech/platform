# Verify the agents' mail account

The agents' account may submit mail to the maintainer and to nobody else, and the
server enforces that. This command proves it from the agents' own machine, with the
account's own credential, over verified TLS on `mail.devantler.tech:465`.

The credential lives in the macOS Keychain of that machine and is read at run time,
through the system's `security` tool. It is never an argument, an environment
variable or a file, and the output holds verdicts only. The maintainer stores
the credential in this item using the hidden password prompt:

```sh
security add-generic-password -U -s devantler-tech-agent-mail -a agents@devantler.tech -w
```

With GitHub sign-in activated, use an app password issued for the agent account.
The [mail sign-in runbook](../../docs/operations/email-secure-defaults.md#keep-native-clients-working)
describes enrollment and when the OpenBao `password` is used. Verify the app
password before and after the activation:

```sh
go run ./scripts/verify-agent-mail -require-app-password
```

Omit that flag when verifying an installation still using the local directory
and its ordinary password.

For a protected rotation, pipe the handoff directly into
`go run ./scripts/verify-agent-mail -install-app-password` on the agent host.
The handoff has three lines in order. Supply the fresh random rotation ID as
32 lowercase hex digits, the preceding credential verifier, and the replacement
app password. Prepare the verifier with `-fingerprint-predecessor <rotation>`
on the agent host. It derives a rotation-specific PBKDF2 verifier from the
existing Keychain credential. Keep the handoff out of terminal output,
command arguments, environment variables and files.

The command tests all six submission controls before changing the existing
agent item in the default macOS Keychain. It prints a receipt for the rotation
only after reading back the replacement. An exact retry verifies the installed
credential without rewriting it. The protected rotation can retire the
preceding password after accepting the matching receipt.

| Check | Passes when the server |
| --- | --- |
| `anonymous-relay` | refuses a client that did not sign in |
| `maintainer-recipient` | accepts the maintainer (the transaction is then dropped) |
| `other-recipient` | refuses an outside address |
| `own-recipient` | refuses the agents' own mailbox |
| `second-recipient` | refuses an outside address beside the maintainer |
| `other-sender` | refuses another sender address |

Only a permanent refusal counts. A temporary one, or a lost connection, fails the
check. No message is sent unless `-send` is given, and then exactly one marked
message goes to the maintainer, after every check held. `AGENT_MAIL=PASS` with exit
0 means that all of them held.

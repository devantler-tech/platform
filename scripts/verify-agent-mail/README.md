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

Use `-fingerprint-predecessor <rotation>` with the fresh random rotation ID
to prepare the rotation-specific PBKDF2 verifier from the existing Keychain
credential. Include it only in the private approval on the Mac.

For a protected rotation, run `go run ./scripts/verify-agent-mail
-install-signed-handoff <handoff-directory> -rotation-approval <local-approval>`
on the agent host. Pass the ephemeral post-quantum Age private identity on
standard input, followed on the next line by a temporary Ed25519 signing seed
as 64 lowercase hex digits. The private handoff directory contains `handoff.age` and
`handoff.sigstore.json`. Keep the local approval from the authorized request
and dispatch as a separate input. Use `-print-receipt-key-fingerprint` with
only the seed on standard input to derive the public fingerprint for approval.

The host verifies the exact GitHub Actions workflow and source revision before
opening the handoff. It requires the approval to match the host recipient, the
approved producer run and the pending record. The installer uses the locally
approved verifier to check the previous credential. Capture the signed JSON receipt
through the protected handoff channel. The host emits it after successful
SMTP checks and Keychain readback. The promotion workflow calls
`-verify-install-receipt <approved-pending-record>` with the receipt on
standard input. Build that private expectation from the approved host and
the exact pending record, including its replacement password, before the
version-guarded promotion. The receipt carries only a rotation-bound
credential verifier.

The direct `-install-app-password` operator path accepts three lines on
standard input. Supply the 32-digit lowercase hexadecimal rotation ID, the
preceding credential verifier, and the replacement app password. Keep
plaintext credentials out of terminal output, command arguments, environment
variables and files.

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

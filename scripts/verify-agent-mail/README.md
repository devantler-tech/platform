# Verify the agents' mail account

The agents' account may submit mail to the maintainer and to nobody else, and the
server enforces that. This command proves it from the agents' own machine, with the
account's own credential, over verified TLS on `mail.devantler.tech:465`.

The credential lives in the macOS Keychain of that machine and is read at run time,
through the system's `security` tool. It is never an argument, an environment
variable or a file, and the output holds verdicts only. The maintainer stores
the credential in this item using the hidden password prompt:

```sh
security add-generic-password -U -s devantler-tech-agent-mail -a <the agents' address> -w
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

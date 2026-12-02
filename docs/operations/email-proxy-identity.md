# Prepared Email client transport

The [mail proxy bundle](../../k8s/bases/infrastructure/stalwart/client-identity/proxy) runs a maintained Caddy adapter for the
existing Email administration route. Production selects it. Production identity
and availability proof belong to #5448 and #5412.

The Gateway replaces the client address header with connection metadata. The
adapter accepts one canonical address from that trusted path, removes HTTP
identity headers and sends a PROXY v2 envelope to a dedicated local Stalwart
listener. Backend connections are never reused between clients. Stalwart keeps
its ordinary access controls and evaluates each transported client address.

This adapter is needed because the pinned Gateway controller does not emit an
upstream PROXY envelope, while Stalwart evaluates connection bans before HTTP
forwarding headers. A listener-scoped local override avoids an address-wide
allowed-IP exception. The adapter receives no credential, mailbox or TLS-key
volume; Cilium limits the frontend to the Gateway's and the auth-proxy's
identities and explicitly fences native and recovery endpoints. The auth-proxy
carries the [web pages behind the GitHub sign-on](email-secure-defaults.md#web-pages-behind-the-github-sign-on);
the one address it sends is the oauth2-proxy pod's. The address check in Caddy supplements
that identity policy and cannot replace it.

The configuration helper's `useProxyClientIP` setting defaults to false and
cannot be combined with `useForwardedClientIP`. It declares the local listener's
trusted set explicitly in both directions, so replaying false clears a previous
enabled setting. The unused local listener remains declared during rollback;
it is never an externally exposed endpoint.

The opt-in bundle declares `--proxy-client-ip=true` on the initializer. This
non-secret deployment option overrides the legacy JSON setting without reading
or rewriting encrypted repository settings. Both plan generation and the full
bootstrap lifecycle accept `--proxy-client-ip=false` for an explicit rollback.
Omitting the option retains the legacy setting, and conflicting HTTP forwarding
still refuses initialization. A rollback must declare false when legacy private
configuration was already enabled; removing an override alone does not clear it.

The bounded startup and access observers recognize the verified bootstrap image
published from #5503. They admit either its native process alone or that process
with the declared adapter. The adapter must use the same immutable image, exact
command and sole public configuration mount, with no environment or credential
mount. Both container identities and the adapter's public configuration are
bound before and after observation; replacement or restart makes the result
inconclusive. Both containers must be ready for a healthy sample. This observer
support does not activate the transport or prove external access.

Before activation, require current-head native Caddy/Stalwart and pinned Envoy
proof, correct real-client identity through the deployed provider, refusal of
forged/ambiguous/direct untrusted requests, unchanged retained access rules,
authenticated administration and sustained readiness. The production source
must pin the newly published signed image, opt into the bundle and settings,
and coordinate the provider/receiver transport settings. The prepared bundle
requests direct DNS through its existing declarative owner. No browser DNS
change is part of this preparation.

Rollback restores the explicit disabled provider and receiver settings, selects
the administration bundle and declares `--proxy-client-ip=false` on its initializer
when an enabled legacy setting also needs overriding. The administration bundle
serves the web pages on port 8080, so the auth-proxy's egress rule moves there
from 8081 in the same change. Retain data,
credentials and client access rules throughout. A successful source test is not
production identity or recovery evidence.

## Mail listeners behind their own load balancer

Inbound SMTP, submission on 587 and 465 and IMAPS do not use this adapter.
They reach the server through the mail server's own Hetzner load balancer,
which sends PROXY protocol directly (#5481). The shared Gateway cannot carry
them with the client address: its TCP and TLS passthrough opens a new
connection from Envoy.

The initializer's `--mail-proxy-source=<address>` option names that load
balancer's private IPv4 address. The address is not secret and never comes from
the encrypted settings. With it, the `smtp-inbound`, `submission`,
`submissions` (served with `--hostname`) and `imaps` listeners trust PROXY
headers from that one address only. Without it, they trust none. Every plan writes these listeners' trust
explicitly, so omitting the option removes a trust that an earlier plan granted.

The option accepts exactly one private IPv4 address in canonical form. A
prefix, or a public, loopback or IPv6 address, is refused without being
repeated. The listener census accepts that one address, alone or as its `/32`,
on those four listeners only, and the plan readback then requires the exact
configured address. The management and adapter listeners are unchanged.

References: [Caddy's maintained upstream PROXY transport](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy#the-http-transport),
[Stalwart's listener-scoped trust](https://www.stalw.art/docs/server/reverse-proxy/proxy-protocol/),
[pinned Gateway cluster construction](https://github.com/cilium/cilium/blob/v1.20.3/operator/pkg/model/translation/envoy_cluster.go).

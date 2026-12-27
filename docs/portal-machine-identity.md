# Portal machine identity

The customer Dex is prepared with a confidential client `business-portal-agent`
for portal automation. Its client-credentials grant is disabled in production.
The client has no browser redirect and no cross-client trust. It is separate
from the `business-portal` browser client and represents no human user.

The OpenBao seed Password generator creates its credential once in a durable
Kubernetes Secret. Its create-only PushSecret stores it at
`apps/customer-identity/portal-agent-client`, property `client-secret`, in OpenBao.
An ExternalSecret projects that value into customer Dex through
`CUSTOMER_PORTAL_AGENT_CLIENT_SECRET`. The portal needs only the issuer's public
signing keys. Agents must never read, print, copy or transmit the credential or
production tokens. A future caller receives the credential through its own
reviewed native workload projection.

After a separate reviewed activation, request `grant_type=client_credentials`
and `scope=openid` at the issuer's token endpoint. The explicitly activated native
fixture of the pinned Dex distribution returns both `access_token` and `id_token`
as signed JWTs with these claims:

| Claim | Value |
| --- | --- |
| `iss` | `https://login.devantler.tech` |
| `aud` | `business-portal-agent` (one string) |
| `sub` | `ChVidXNpbmVzcy1wb3J0YWwtYWdlbnQ` |
| `exp - iat` | 300 seconds |

The subject encodes the client ID and an empty connector. The browser sign-in
verifier must refuse that subject. Dex's grant list is global: after activation,
the browser client's credential can also obtain client-credentials tokens, but those have the
browser audience and its own empty-connector subject. Neither token belongs to
the portal's machine allow-list or its human sign-in flow. Refresh tokens and
`offline_access` are unavailable for client credentials.

## Activation and acceptance

The production grant list contains only `authorization_code`, so both the
browser and machine clients are refused client-credentials issuance. Preparing
the static client and its credential does not enable that grant or portal API
access.

Activation is tracked separately in [#6448](https://github.com/devantler-tech/platform/issues/6448).
It requires a reviewed Git change after the deployed signed Business Site release
has been verified to contain the strict machine verifier, the browser refusal
for empty-connector subjects, and the offer-agent verification command. The portal
authentication changes are in [Business Site #665](https://github.com/devantler-tech/business-site/pull/665).

For the initial verification, create two synthetic project requests in separate
workspaces. In the reviewed activation change, enable the Dex grant and give the
agent read access to the first request only. Replace `ASSIGNED_REQUEST_ID` in the
portal settings with that request's identifier.

```dotenv
PORTAL_AGENT_AUDIENCE=business-portal-agent
PORTAL_AGENT_SUBJECTS=[{"issuer":"https://login.devantler.tech","subject":"ChVidXNpbmVzcy1wb3J0YWwtYWdlbnQ","grants":["offers.draft.read"],"offer_requests":["ASSIGNED_REQUEST_ID"]}]
```

The native regression exercises the exact first-party image selected by the
customer Dex HelmRelease with disposable synthetic credentials and memory
storage. It first proves the actual production grant configuration refuses both
clients with `unsupported_grant_type` and emits no tokens. Only after that proof
passes does it add `client_credentials` to a copied configuration in memory for
an explicitly activated test-only fixture. That fixture verifies both
signatures, the identity and lifetime of both tokens, wrong-credential and
offline-access refusals, the browser client's separate identity, and rejection
of a browser redirect for the machine client:

```sh
CUSTOMER_AGENT_NATIVE_TEST=1 go test -count=1 -v ./scripts/tests/customer-agent
```

Production acceptance still requires normal protected GitOps deployment,
metadata-only readback of generation, PushSecret and projection readiness, and a
reviewed native verifier workload. Run the signed Business Site image's
`--verify-offer-agent-projection` command with a confined file containing the
credential and both synthetic request identifiers. The workload obtains both token
types internally and checks that each can read the assigned offer. It also checks
refusal of the second request, general operator inventory, draft writes, the
operator page and anonymous reads. Keep credentials, tokens and response data
inside the workload. Record the result and clear the temporary assignment after
the check.

## Pinned source

The deployed image's build record names Dex revision
`75eb19238e10fc4750e7efb05a4031b254b04029`. Its
[client-credentials handler](https://github.com/dexidp/dex/blob/75eb19238e10fc4750e7efb05a4031b254b04029/server/grants/clientcredentials.go)
uses the client ID with an empty connector. Its
[token issuer](https://github.com/dexidp/dex/blob/75eb19238e10fc4750e7efb05a4031b254b04029/server/tokens/issuer.go)
signs both token types with the configured ID-token lifetime. The
[claims implementation](https://github.com/dexidp/dex/blob/75eb19238e10fc4750e7efb05a4031b254b04029/server/tokens/claims.go)
encodes that subject and uses the requesting client as the sole audience when no
cross-client scope is requested.

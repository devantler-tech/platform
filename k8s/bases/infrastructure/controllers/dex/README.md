# Dex

A federated OpenID Connect provider for Kubernetes.

- [Documentation](https://dexidp.io/docs/)
- [Helm Chart](https://github.com/dexidp/helm-charts/tree/master/charts/dex)

## Source-built distribution

[`publish-dex-security-image.yaml`](../../../../../.github/workflows/publish-dex-security-image.yaml)
builds a reviewed Dex release with the narrow dependency corrections in
[`dex-v2.46.1-network.patch`](dex-v2.46.1-network.patch), the dedicated mail
client profile in [`dex-v2.46.1-mail-administration.patch`](dex-v2.46.1-mail-administration.patch),
a limit on the size of requests in
[`dex-v2.46.1-request-size.patch`](dex-v2.46.1-request-size.patch),
and Dex's own fix for sign-ins that overlap in PostgreSQL in
[`dex-v2.46.1-login-retry.patch`](dex-v2.46.1-login-retry.patch)
([dexidp/dex#5313](https://github.com/dexidp/dex/pull/5313)). Drop that last patch when the
pinned release contains the fix. A request address may be at most 4 KB and a request body at most 16 KB.
It verifies the exact upstream commit and patched tree, runs the authentication,
signing, command, server, memory-store, PostgreSQL-store and OIDC connector tests, then compiles a
static executable with SQLite support.
The runtime contains that musl-linked executable, upstream web files, CA
certificates, license notices and a passive source archive covering the patched
upstream and vendored dependencies. It accepts native Dex configuration and launches directly;
gomplate templates are outside this distribution's contract.

The admission command runs the pinned scanner on the actual executable itself.
Missing module coverage or a new reachable finding refuses publication. One
historical advisory has an open-ended Go version mapping but an upstream custom
range fixed before this release. Its disposition requires unchanged primary
metadata, the fixing commit's ancestry, the exact patched executable's build
information, and real HTTPS **and** gRPC handshakes. Configured TLS 1.3 must work
before and after an observed renewal on both endpoints; TLS 1.2, a wrong CA and a wrong hostname must
fail. A real TLS-1.2-configured negative control must fail admission. This is a
specific fix-or-refute decision, not a scanner suppression or a claim that all
required modules are free of advisories.

Renewal writes a new certificate with a distinct issuer and serial, waits until
both endpoints serve that leaf, and repeats the controls with its new trust
pool. A deliberately non-shipping reloader mutation must fail that observation.
The immutable archive name comes from its producing job's output, so a partial
publisher retry retains the successful verification attempt's artifact.

CI also extracts and rechecks the packaged executable and web files. Publication
loads the same archive produced by verification, checks both its hash and image
identity, and pushes those bytes without rebuilding. The main-only workflow
signs the resulting digest and attaches verified build and CycloneDX statements.
Image tags identify the source revision; consumers must use the verified digest.

The production infrastructure broker runs this distribution: the Hetzner
provider patch
[`run-source-built-image.yaml`](../../../../providers/hetzner/infrastructure/controllers/dex/patches/run-source-built-image.yaml)
pins one published digest, and both workload admission and node image pulls
accept that repository only with this workflow's main-branch signature. Moving
to a newer build is a reviewed change of that digest pin. The image is built for
amd64 only, so the local Docker cluster, which may run on arm64 hosts, keeps the
upstream multi-architecture image.
The infrastructure broker and any customer broker retain independent
configuration, clients, credentials and storage.

## Company mail sign-in

The optional `oauth2.mailAdministration` profile binds a dedicated GitHub
connector and registered personal accounts to `company-mail-admin` and
`company-mail-webmail`. Other Dex clients cannot use the mail connector.
Both clients are public and use authorization code with S256 PKCE. Register
the administration and account callbacks on the same HTTPS Stalwart host and
the locale-specific webmail callbacks on the HTTPS Bulwark host. Allow the
Stalwart origin for its browser token requests.

Each client receives an access token for its own audience. The native Stalwart
client receives Stalwart's full scope and sends the entered address as
`login_hint`. A stable GitHub subject can use its registered personal account
from either callback. With no hint, Dex selects that account automatically.
For explicitly configured administrator accounts, Dex requires fresh GitHub
membership in the configured organization team. Repeated and unlisted addresses
are denied. Dex binds the selection to the authorization code, then checks the
identity and account again when it exchanges the code for tokens. The signed
`mail_account` claim names the selected Stalwart account. Stalwart applies that
account's permissions.
Webmail selects the registered personal account and receives only the
standard mail, contact, calendar and file scopes. Refresh validates
the webmail client's identity binding and allowed scopes again. Webmail sign-out
revokes its refresh token at Dex.

## Sign-in pages

Dex's pages carry the Devantler Tech look: the Devantler Tech wordmark, the devantler.tech
dark backdrop and neon-green buttons, links and focus rings.

- [`config-map.yaml`](config-map.yaml) holds the theme: its stylesheet, the header wordmark
  (`logo.svg`) and the page icon (`favicon.png`).
- `config.frontend` in [`helm-release.yaml`](helm-release.yaml) names the theme and
  the page title, and the release mounts the ConfigMap beside Dex's built-in themes.
- [`test-dex-theme-mount.sh`](../../../../../scripts/tests/test-dex-theme-mount.sh)
  fails CI when the theme Dex is told to use is not the directory that is mounted.

Dex skips two of these pages in this setup. With GitHub as the only connector it
sends people straight to GitHub, and `skipApprovalScreen` skips the approval page.
The page people do see is the error page, for example when their account is not in
the `maintainers` team. Setting `config.oauth2.alwaysShowLoginScreen: true` would
show the sign-in page first, at the cost of one more click on every sign-in.

![The Dex sign-in page with the Devantler Tech logo and a "Log in with GitHub" button](../../../../../docs/images/dex-theme/login.png)

![The Dex approval page with a green "Grant Access" button and a "Cancel" button](../../../../../docs/images/dex-theme/approval.png)

![A Dex error page in the Devantler Tech theme](../../../../../docs/images/dex-theme/error.png)

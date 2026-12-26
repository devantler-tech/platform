# Bulwark webmail

[Bulwark](https://github.com/bulwarkmail/webmail) (AGPL-3.0-only) is a webmail for JMAP servers.
The platform runs it so that the maintainer can read the company mailbox from devices he does not
own ([#6662](https://github.com/devantler-tech/platform/issues/6662)). It is a Next.js server; the
browser talks JMAP straight to Stalwart, and the server handles the OAuth sign-in and checks
session limits.

It is a third-party app, so it runs in production only (ADR 0016), in the `bulwark` namespace
(`k8s/providers/hetzner/apps/bulwark/`). It is served at `https://mail.${domain}`, behind GitHub
SSO; Stalwart's web side (JMAP, sign-in, account and admin pages, CalDAV and CardDAV) is at
`https://stalwart.${domain}`.

## Access and sessions

- The mail browser proxy and the mailbox sign-in both use GitHub SSO through Dex.
  The proxy admits registered personal mailbox users and members of the mail
  administrator team. The mailbox sign-in opens the registered personal mailbox.
- Sessions end after 15 minutes without activity and 12 hours after sign-in. "Remember me" is
  offered and off unless ticked.
- Stalwart allows uploads for the maintainer's account only.

## What is deployed

`deployment.yaml` explains each setting.

- Bulwark uses the public OAuth client `company-mail-webmail` at `https://dex.${domain}` for
  sign-in. It uses `https://stalwart.${domain}` for JMAP.
- `NO_THIRD_PARTY_TRAFFIC` turns off every outside host Bulwark knows about: telemetry, update
  check, push relay, extension directory, sender favicons and the rest.
- `STALWART_FEATURES=false` hides the Stalwart account screens. `STALWART_ADMIN_ACCESS=off` with
  no `ADMIN_PASSWORD` leaves Bulwark's admin dashboard disabled: a Stalwart administrator gets no
  Bulwark admin rights, and there is no admin password to guess.
- The admin config is a read-only ConfigMap (`config-map.yaml`). Its `policy.json` holds the
  session limits in `organisation.session`: `idleMinutes: 15`, `maxHours: 12` and the default
  `warnSeconds: 60` ([Bulwark's sign-out times](https://bulwarkmail.org/docs/guides/organisation/sessions)).
- The session secret is generated once by an External Secrets `Password` generator and read from
  a file. A new secret, after a rebuild, signs everyone out once.
- One replica. Without a shared store (Valkey), sessions, sign-in limits and admin state are per
  pod, and they live on scratch volumes.
- The pod runs under restricted pod security with a read-only root filesystem, as UID 65532.
- The network policy admits ingress on port 3000 from the auth-proxy's pods only. It allows
  TCP port 443 to `stalwart.${domain}` and `dex.${domain}`, plus the DNS lookups required to
  resolve those names. Readiness (`/api/health/ready`) needs an answer from Stalwart's session
  resource. Liveness (`/api/health/live`) checks that Bulwark itself responds.

`scripts/tests/bulwark/` pins these settings. Run `go test ./scripts/tests/bulwark/`.

The `apps` layer waits for Bulwark to be ready, so `stalwart.${domain}` must resolve before this
deploys: #6662's first step adds that hostname to Stalwart's route.

## Check it

Read-only checks against production:

```bash
kubectl --context oidc@prod -n bulwark get deployment bulwark
kubectl --context oidc@prod -n bulwark logs deployment/bulwark --tail 50
```

`READY 1/1` means Bulwark started, read its config and reached Stalwart.
To verify sign-in, open webmail, complete GitHub sign-in and confirm the mailbox, calendar and
contacts load.

## Update the image

Bulwark is pinned by tag and digest in `deployment.yaml`, and the test pins the same reference.

1. Read the release notes from the current version up to the new one, for changes to settings,
   `policy.json` or sign-in.
2. Resolve the new tag's digest, the multi-platform index:

   ```bash
   crane digest ghcr.io/bulwarkmail/webmail:<version>
   # or: docker buildx imagetools inspect ghcr.io/bulwarkmail/webmail:<version>
   ```

3. Check the settings against the new version's source: `lib/admin/types.ts` (environment
   variables and defaults), `lib/admin/organisation-policy.ts` (the session schema),
   `lib/admin/paths.ts` (config and state directories) and `Dockerfile` (port, user, writable
   directories).
4. Update the image in `deployment.yaml` and in `scripts/tests/bulwark/deployment_test.go`, then
   validate the manifests and run the tests.

## How a request reaches it

`mail.${domain}` is served like the platform's other SSO-gated apps (for example `budget.${domain}`):

1. The HTTPRoute in `bulwark` sends everything to the `oauth2-proxy-mail` Service. It is DNS-only,
   as every company Email host is, and the mail proxy's ReferenceGrant admits it.
2. The mail OAuth2 Proxy signs the user in with GitHub through its dedicated Dex client.
   Dex accepts the callback on `mail.${domain}`, and the session cookie has the
   `__Host-` prefix, so no other host can set it.
3. The auth-proxy (Traefik) forwards the request to the `bulwark` Service. It sets
   `X-Forwarded-Proto: https`, which Bulwark's cookie and HSTS settings depend on.
4. Bulwark's network policy admits only the auth-proxy's pods, not the Gateway, so the sign-in
   cannot be bypassed.

The webmail sign-in button opens Dex's authorization endpoint for `company-mail-webmail`.
Dex authenticates the user through GitHub and returns the browser to Bulwark's locale-specific
callback. Bulwark's server exchanges the authorization code at Dex's token endpoint. Stalwart
validates the token's issuer and audience and maps it to the company mailbox. The Stalwart
[sign-in and recovery runbook](email-secure-defaults.md#github-sign-in-for-webmail-and-administration)
covers administration and local recovery.

The browser then talks JMAP straight to `stalwart.${domain}`, which answers with CORS headers for
`https://mail.${domain}` only: a page on any other origin cannot read its answers. Every request
still needs the mailbox sign-in.

`TRUSTED_PROXY_DEPTH` is 3. The Gateway, the mail OAuth2 Proxy and the auth-proxy each add the
address they saw to `X-Forwarded-For`, so the third entry from the right is the client. Entries a
client puts before it are ignored, and Bulwark's limit of 5 failed sign-ins in 15 minutes counts
each client address by itself. The auth-proxy keeps that list only on its mail listener, which only
the mail OAuth2 Proxy can reach, and removes the other `X-Forwarded-*` headers that proxies commonly trust.

`scripts/tests/bulwark/` pins each of these links, the auth-proxy's forwarding headers
included, and
`scripts/tests/test-oauth2-proxy-sso-redirects.sh` pins the shared Platform callbacks.
The Bulwark test suite pins the dedicated mail browser callbacks and routes.

The controllers layer grants the two mail routes access to the mail proxy
before the public routes reconcile. The mail proxy connects to a dedicated
listener restricted to the two mail hosts. After both routes and GitHub
sign-ins pass production checks, cleanup removes the shared proxy's callbacks,
route grants, and listeners for mail.

## Limits

From [Bulwark's sign-out times](https://bulwarkmail.org/docs/guides/organisation/sessions):

- The browser enforces both session limits. The server also refuses to restore or renew a
  session older than 12 hours, but Stalwart's own token lifetimes are separate.
- Ending a Bulwark session leaves the identity provider's browser session in place. The same
  browser can sign in again while that session lasts.
- The mail proxy's GitHub SSO session ends 12 hours after a successful sign-in.
  When it ends first, the page's background requests are answered with a
  sign-in redirect they cannot follow: reload the page to sign in again. An unsaved draft may be
  lost.
- Bulwark cannot be installed as an app: browsers fetch the app manifest without cookies, so the
  SSO step answers that request with a sign-in redirect. Opening SSO for it would let anyone read
  the page, so it stays a limit.

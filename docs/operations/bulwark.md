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

## Decisions

The maintainer's decisions of 2026-11-25:

- Bulwark serves `mail.${domain}`; Stalwart's web side moves to `stalwart.${domain}`.
- Bulwark sits behind GitHub SSO, and the mailbox sign-in is only Stalwart's own OAuth login: the
  mail password and two-factor code are typed on Stalwart's page, never Bulwark's. Since
  29 November 2026 that page is behind GitHub SSO too.
- Sessions end after 15 minutes without activity and 12 hours after sign-in. "Remember me" is
  offered and off unless ticked.
- Uploads are allowed for the maintainer's account only. That is a Stalwart setting, changed in
  #6662's restart step.

## What is deployed

`deployment.yaml` explains each setting. In short:

- Sign-in is OAuth only (`OAUTH_ONLY`) against `JMAP_SERVER_URL=https://stalwart.${domain}`, as
  the public client `bulwark`.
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
- The network policy admits ingress on 3000 from the auth-proxy's pods only. Egress is
  `stalwart.${domain}` on 443 and the DNS lookups for it. Readiness (`/api/health/ready`) proves that path: it needs an answer from Stalwart's
  session resource. Liveness (`/api/health/live`) does not, so a mail outage never restarts Bulwark.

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

1. The HTTPRoute in `bulwark` sends everything to the `oauth2-proxy` Service. It is DNS-only, as
   every company Email host is, and oauth2-proxy's ReferenceGrant admits it.
2. oauth2-proxy signs the user in with GitHub and lets only members of the maintainers team
   through. Dex accepts the callback on `mail.${domain}`, and the session cookie has the
   `__Host-` prefix, so no other host can set it.
3. The auth-proxy (Traefik) forwards the request to the `bulwark` Service. It restores
   `X-Forwarded-Proto: https`, which Bulwark's cookie and HSTS settings depend on.
4. Bulwark's network policy admits only the auth-proxy's pods, not the Gateway, so the sign-in
   cannot be bypassed.

The sign-in button opens Stalwart's sign-in page at `stalwart.${domain}`, which is behind the same
SSO on its own host: the browser is sent through GitHub once there too, then sees the page. After the
mailbox sign-in Stalwart returns the browser to the webmail, and Bulwark's server fetches the tokens
from `/auth/token`, which needs no SSO. [Email secure
defaults](email-secure-defaults.md#web-pages-behind-the-github-sign-on) lists the paths that stay open.

The browser then talks JMAP straight to `stalwart.${domain}`, which answers with CORS headers for
`https://mail.${domain}` only: a page on any other origin cannot read its answers. Every request
still needs the mailbox sign-in.

`TRUSTED_PROXY_DEPTH` stays 1. The auth-proxy trusts no one's `X-Forwarded-*` headers: it drops
those it receives and writes its own peer, so Bulwark sees exactly one address, an oauth2-proxy
pod's. It cannot be forged, but Bulwark's sign-in limits are then shared by everyone who comes
through that pod.

`scripts/tests/bulwark/` pins each of these links, the auth-proxy's scheme header and its refusal to
trust forwarded headers included, and
`scripts/tests/test-oauth2-proxy-sso-redirects.sh` pins Dex's callbacks for every SSO-gated host.

## Limits

From [Bulwark's sign-out times](https://bulwarkmail.org/docs/guides/organisation/sessions):

- The browser enforces both session limits. The server also refuses to restore or renew a
  session older than 12 hours, but Stalwart's own token lifetimes are separate.
- A sign-out after a limit does not end a sign-in session at the identity provider. If Stalwart
  keeps one, the same browser can sign in again without the password while it lasts.
- The GitHub SSO session in front of Bulwark is separate and lasts a week, so it normally outlives
  Bulwark's 12 hours. When it ends first, the page's background requests are answered with a
  sign-in redirect they cannot follow: reload the page to sign in again. An unsaved draft may be
  lost.
- Bulwark cannot be installed as an app: browsers fetch the app manifest without cookies, so the
  SSO step answers that request with a sign-in redirect. Opening SSO for it would let anyone read
  the page, so it stays a limit.

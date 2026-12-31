# Mattermost, the customer chat's server

[Mattermost](https://github.com/mattermost/mattermost) Team Edition is the free edition of a chat
server. Staff read and answer customers' messages in its web app and its apps for phones and
desktops. Customers never see it: they write in the portal on `devantler.tech`, and the portal
passes the messages on ([#9246](https://github.com/devantler-tech/platform/issues/9246)).

**It is off.** The manifests are in `k8s/providers/hetzner/apps/mattermost/`, and no overlay lists
that folder. It is a third-party app, so it belongs in production only (ADR 0016).

## What the manifests give

`deployment.yaml` explains the settings.

- One server in the `mattermost` namespace, under restricted pod security, as a user without rights on
  the server, with a read-only disk.
- A PostgreSQL database with two instances. It is copied to R2 all the time, with a full copy each
  day, and can be restored to any point in the last 21 days. The settings and the keys that the
  server makes for itself are in the database too, so a restore brings everything back.
- Accounts are only the ones an administrator makes. Sign-up, guests, invitations and the
  forgotten-password link are off.
- Files, plugins, webhooks, commands, mail, push messages, link previews, telemetry and update
  checks are off. A push message would show a customer's words to an outside service.
- No route, and no rule that lets anything reach the server. The server itself reaches its database
  only.

Every setting given in `deployment.yaml` is locked in Mattermost's system console. Change it with a
pull request.

## Turn it on

Follow the order. Each step is its own pull request, and the step before it must be healthy first.

1. **The server, still private.** Add `mattermost` to `k8s/providers/hetzner/apps/kustomization.yaml`.
   In the same pull request, name its database everywhere a restore looks:
   - `mattermost/mattermost-db` in `scripts/restored-databases.yaml`, with the archive
     `mattermost-db` and the variable `mattermost_db_archive`
   - `mattermost/mattermost-db-*` in `scripts/restored-volumes-left-out.yaml`
   - the lists in `scripts/check-database-archives/archives_test.go` and
     `scripts/tests/test-restored-databases-list.sh`
   - the table of databases in [the recovery runbook](../dr/runbook.md)

   Those checks refuse a name without a manifest in production, so the names can't come earlier.
2. **The first administrator, the team and the portal's bot,** as resources
   ([#9245](https://github.com/devantler-tech/platform/issues/9245)). The server gives administrator
   rights to the first account anyone makes. That is why this comes before the route.
3. **The private checks.** Restart the server and see that a message is still there. Restore the
   database's backup to a new database and read the message from it.
4. **The staff's route,** `chat.${domain}`, and a network rule that lets the Gateway in. Decide how
   staff sign in: the free edition has no single sign-on, and its phone and desktop apps can't pass
   the platform's sign-in proxy. Set the rate limits and the trusted address header to fit
   the Gateway, or the sign-in limit counts all visitors as one.
5. **The portal's side:** a network rule from the portal to the server, and the portal's settings.
   They stay off until the page about how we handle customers' data tells about the chat.

## Check it

Read-only checks against production:

```bash
kubectl --context oidc@prod -n mattermost get deployment,cluster.postgresql.cnpg.io,backup.postgresql.cnpg.io
kubectl --context oidc@prod -n mattermost logs deployment/mattermost --tail 50
```

## Update it

The image is pinned to a release and its digest. The release is from the long-term line, which gets
security fixes for longest. The database changes on the first start of a new version, and an older
version may not start after that. Going back means restoring the database too.

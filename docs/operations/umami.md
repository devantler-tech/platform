# Umami teams, websites and logins

Umami is the platform's web analytics. Its teams, websites, the customer's login and that login's
team membership are declared in Git as Crossplane managed resources in
`k8s/providers/hetzner/apps/umami/`. `devantler-tech-provider-umami`
(`k8s/providers/hetzner/infrastructure/crossplane/provider-umami.yaml`) reconciles them through
Umami's API. Nothing here is set up in the Umami UI or by a script: a change goes in as a pull
request, and the provider applies it within a minute of the deploy.

There is one recorded exception: Umami's admin password. Umami creates its admin login with the
default password and offers no setting or API to choose the first one. The `umami-provision-tenants`
CronJob and its bootstrap Job (`k8s/bases/infrastructure/umami/cron-job.yaml`, `job.yaml`) change
it to the managed password from OpenBao (`apps/umami/admin`), and the provider logs in with that
password. The CronJob runs every 15 minutes: once the password is changed, each run only logs in to
confirm it and stops.

## What is declared

| Kind | Objects | Management policies |
| --- | --- | --- |
| `ProviderConfig` | `umami`: the admin login, rendered by the `umami-provider-credentials` ExternalSecret | — |
| `Team` | `devantler-tech`, `ascoachingogvaner` | `Observe`, `Update` |
| `Website` | one per tracked site, each owned by a team | `Observe`, `Create`, `Update` |
| `User` | `ascoachingogvaner`, the customer's view-only login | `Observe`, `Create`, `Update` |
| `TeamUser` | `ascoachingogvaner`, the login's view-only team membership | `Observe`, `Create`, `Update` |

- **No object includes `Delete`.** Removing an object from Git never deletes the team, website,
  login or its data in Umami.
- **Each object is found by the id Umami already uses**, in its `crossplane.io/external-name`
  annotation. A website's id is the one its tracking snippet sends; a `TeamUser`'s is
  `<team id>/<user id>`.
- **The teams do not include `Create`.** Umami picks a team's id itself, so a team the provider
  created could never carry the id in Git.
- **The provider sets a login's password only when it creates the login.** The customer keeps the
  password they chose. The Secret in `passwordSecretRef` holds the first password, which is used
  only if the login has to be created again.

The `apps` layer waits for every object here to become Ready. An object that can never become
Ready holds the layer and every deploy after it
([#7346](https://github.com/devantler-tech/platform/issues/7346)), so check a new object's ids
before you merge it.

## Check it

Read-only checks against production:

```bash
kubectl --context oidc@prod -n umami get teams.umami.m.crossplane.io,websites.umami.m.crossplane.io,users.umami.m.crossplane.io,teamusers.umami.m.crossplane.io
kubectl --context oidc@prod -n umami get jobs --sort-by=.metadata.creationTimestamp
```

Every object should show `SYNCED True` and `READY True`. A `SYNCED False` object names the
failing API call in its `Synced` condition (`kubectl describe`). If every object fails to log in,
check the newest `umami-provision-tenants-<number>` Job, the CronJob's last run: it should show
`Complete`. The provider cannot log in until the admin password has been changed. A `Failed` Job's
log (`kubectl --context oidc@prod -n umami logs job/<name>`) says which step failed.

## Add a website

1. Generate the website's id, for example with `uuidgen | tr '[:upper:]' '[:lower:]'`.
2. Copy `website-wedding.yaml` to `website-<site>.yaml`. Set `metadata.name` to `<site>`, the
   external-name annotation to the new id, `forProvider.name` and `forProvider.domain` to the
   site's, and `teamIdRef.name` to the owning team's object. Add the file to `kustomization.yaml`.
3. Put the same id in the site's tracking snippet (`data-website-id`).
4. Merge. The provider creates the website with that id, so the site's first visits are counted.

## Add a team

A team the provider creates gets the id Umami picks, and the provider records it in the object's
external-name annotation on the cluster only.

1. Copy `team-devantler-tech.yaml` to `team-<name>.yaml`. Set `metadata.name` and
   `forProvider.name` to `<name>`, remove the external-name annotation, and set
   `managementPolicies` to `[Observe, Create, Update]`. Add the file to `kustomization.yaml` and
   merge.
2. Read the id Umami gave the team:

   ```bash
   kubectl --context oidc@prod -n umami get teams.umami.m.crossplane.io <name> \
     -o jsonpath='{.metadata.annotations.crossplane\.io/external-name}'
   ```

3. In a second pull request, add that id as the external-name annotation and set
   `managementPolicies` back to `[Observe, Update]`. Without this, a rebuilt cluster would create a
   second team with the same name.

## Add a customer login

A customer login is a `User` with role `view-only` and a `TeamUser` that makes it a
`team-view-only` member of the customer's team, so it sees only that team's websites.

1. Seed the first password in OpenBao the way `ascoachingogvaner`'s is seeded: a `Password`
   generator, an ExternalSecret and a PushSecret to `apps/umami/<customer>` in
   `k8s/bases/infrastructure/openbao/seed/`, and an ExternalSecret in
   `k8s/bases/infrastructure/umami/` that renders it as Secret `umami-<customer>`. Add the three
   seed files to `openbao/seed/kustomization.yaml` and the ExternalSecret to
   `umami/kustomization.yaml`: both list their files one by one, and a file they do not list is
   never deployed.
2. Generate the login's id, as for a website.
3. Copy `user-ascoachingogvaner.yaml` and `team-user-ascoachingogvaner.yaml` to
   `user-<customer>.yaml` and `team-user-<customer>.yaml`. In both, set `metadata.name` to
   `<customer>`. In the `User`, set `forProvider.username` to the customer's login name, the
   external-name to the new id, and `passwordSecretRef.name` to `umami-<customer>`. In the
   `TeamUser`, set the external-name to `<team id>/<new id>`, `teamIdRef.name` to the customer's
   team object and `userIdRef.name` to `<customer>`. Add both files to `kustomization.yaml` and
   merge. The provider creates the login with that id; it refuses to create one whose username is
   already taken.
4. Hand the first password to the customer once, through a password-manager share, never by
   email. Ask them to change it at first sign-in.

## Offboard a customer

1. Delete `user-<customer>.yaml` and `team-user-<customer>.yaml`, remove both from
   `kustomization.yaml`, and merge. A file `kustomization.yaml` still lists fails the build, and
   Flux then removes nothing. While the objects exist, a login deleted in the Umami UI is created
   again within a minute.
2. Wait until Flux has removed both objects. Both of these should answer `NotFound`:

   ```bash
   kubectl --context oidc@prod -n umami get users.umami.m.crossplane.io <customer>
   kubectl --context oidc@prod -n umami get teamusers.umami.m.crossplane.io <customer>
   ```

3. Only then delete the login in the Umami UI (Settings → Users), signed in as the admin. The
   provider holds no `Delete` policy, so this step stays deliberate.
4. Decide separately whether the customer's team and websites, and their data, stay. Removing those
   objects from Git only stops managing them.

## Recover the admin password

If Umami's database is rebuilt, the admin password goes back to the default. The CronJob detects
that on its next run and changes it again, and the provider logs in again after that. Nothing needs
doing by hand. A CronJob that keeps failing alerts through `cronjob-failure-alert`
([alerting](../dr/alerting.md)).

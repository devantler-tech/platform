# Offboard a hosted project

Use this when hosting for a project ends. It keeps the promise in section 9 of the hosting data
processing agreement:

- The customer can get a copy of their data within 30 days of the end.
- The project's data is deleted from the platform 30 days after the end, or sooner on request.
- Copies in backups are deleted at the latest 30 days after that.
- The deletion is confirmed to the customer by email.

The backup copies expire by themselves. A hosted project's database backups go to its own bucket,
`<project>-db-backups`, and the bucket deletes every object 29 days after it was written. Velero's
daily backups expire after 14 days. Nobody deletes a backup by hand (step 6 covers the
namespace's Kopia repository, which does not expire by itself).

It happens in three stages, and each one is guarded:

| Stage | When | What it does | What stops a mistake |
| --- | --- | --- | --- |
| End (step 1) | the day after the last day | takes the project offline and withdraws its hosted domain | CI checks the record, removal of domain approval and retention of project data |
| Remove from Git (step 3) | from `E + 31 days` | removes the declaration; for some projects this deletes the data | CI refuses it before that, or without the record |
| Delete (step 4) | after stage 2 | deletes exactly the list that was shown | the tool refuses without the record, the days and the code of that list |

Nothing here starts by itself. [#7926](https://github.com/devantler-tech/platform/issues/7926) tracks
this procedure.

**Dates.** All dates are Danish. `E` is the last day of hosting. The customer can ask for a copy for 30
days after it, and the 30th day is still theirs, so data may go from `E + 31 days`. It may go sooner only
when the customer asked for that; then add `deletionRequested` to the record, in a change of its own.
`D` is the day the platform data is deleted. `V` is the day the last backup copy is gone, and must be no
later than `D + 30 days`.

**Do not use the shared in-cluster backup credential for any step here.** It can read every shared
consumer's backups ([Velero and CloudNativePG](../dr/velero-cnpg.md)). Do not copy it out of the
cluster. Do not write any secret, hostname or address into the ticket or the confirmation.

## 0. Collect the facts

Name the tenant `<tenant>` (its `Tenant` `spec.name`, namespace and directory name are the same).
Read, from the revision that still has it:

```sh
ls k8s/bases/apps/tenants/<tenant>/
grep -rn "destinationPath" k8s/bases/apps/tenants/<tenant>/ k8s/providers/*/apps/tenants/<tenant>/
grep -rn "kind: Cluster$" -l k8s/bases/apps/tenants/<tenant>/
```

Record in the ticket (no secrets):

- The tenant name and namespace, and the repository that owns the tenant's package.
- Whether the tenant is a kro `Tenant` (it has a `tenant.yaml` of `kind: Tenant`) or hand-copied
  (step 3 differs).
- Every CloudNativePG database: its Cluster name and the `destinationPath` of its ObjectStore. The
  path is the exact backup location, for example `s3://<project>-db-backups/<database>`
  ([TENANTS.md, section 10](../TENANTS.md#10-backups-of-a-hosted-projects-database)).
- Whether the project uses `spec.hostedDomain` or `hosted-domain.yaml`. Keep a private list of its public hostnames for the DNS checks.
- Whether the tenant declared its own `external-dns` and its own OpenBao policy and role.

Go through [everything that belongs to a project](#everything-that-belongs-to-a-project) as well, and
write down which parts this project has.

## 1. End the hosting

On the day after `E`, run `scripts/end-hosted-project.sh <tenant> <E>`. It writes two things, and you merge
them as one pull request that keeps all project data:

- A policy that closes the project to visitors and stops it from reaching the internet and the other
  services in the cluster, so it also sends no more emails or reminders. The database keeps running and keeps its backups.
- An entry in [the record of ended projects](../../scripts/offboard-hosted-project/ended.yaml): the last
  day, and where its databases are backed up. That place cannot be looked up later.

Do not change the project's own repository until step 3: its package can remove data too, and CI here
does not see that.

A preview (`<tenant>-dev`) with its own data needs an entry of its own. Write it by hand.

### Remove a hosted domain

If the project uses a hosted domain, remove it **in that same change** from
`k8s/bases/apps/tenants/<tenant>/`. Remove the `hosted-domain` base and the
`hosted-domain/project` transformer from `kustomization.yaml`.

- For a KRO Tenant, remove only the `spec.hostedDomain` block from `tenant.yaml`. Review
  the change and update that Tenant's digests in `scripts/rgd-template-static-scan-baseline.tsv`
  and `scripts/validate-eks-ci-role-policy/approved-surface.txt`.
- For a hand-written namespace, delete `hosted-domain.yaml` and its resource entry in
  `kustomization.yaml`.

This withdraws approval for both names and stops renewal and monitoring.
CI refuses to leave an approval or a generated object for an ended
or absent project. Ask the customer to remove or replace just the two website records,
including any website IPv6 record. Leave mail and the registration alone.

After Flux applies the change, check that the namespace's `platform.devantler.tech/hosted-domain`
label is absent or empty. Check both names for any remaining routes,
including temporary solver routes. Set `project` to the namespace being retired.
The following list must be empty.

```sh
kubectl get listenersets,httproutes,referencegrants,certificates,issuers,cronjobs,ciliumnetworkpolicies,pods \
  -A -l "platform.devantler.tech/hosted-project=${project:?}" -o name
```

**The certificate goes in step 4.** cert-manager keeps the Secret `kube-system/hosted-<tenant>` when its
Certificate goes. The workflow in step 4 lists it and deletes it with the rest. It refuses a Secret
that belongs to another certificate, and it refuses to start while any other part of the domain is
left. The shared ACME account key stays. Check that the other projects still work before continuing.

## 2. Export for the customer (optional, on request)

Only on the customer's request. The request must come within 30 days of `E`; the export may take longer. **Nothing is
deleted while a requested export is unfinished,** also when `E + 31 days` has passed. CI knows only the date, not
the request, so write an open request in the ticket and close it there before step 3.

**Finish the export first.** It must be complete, checked and handed over **before the
removal pull request in step 3 is opened or queued.** For a kro `Tenant`, a merge-queue candidate
that removes `tenant.yaml` makes kro delete the generated namespace, with its claims and database,
as soon as the candidate deploys, before the pull request merges, and an evicted candidate does not
bring the data back.

1. Ask the tenant's own repository for its export route first. A product that has one (an admin
   export, a documented dump) is the better source, because it respects the product's data model.
2. Otherwise take a logical dump of each database from a running instance and write it to a private
   location only the operator can read. Pick the instance by label, not by name, and pass a
   database user that the tenant's own export needs (not the superuser unless nothing else can read
   the data):

   ```sh
   pod=$(kubectl -n <tenant> get pod -l cnpg.io/cluster=<database>,cnpg.io/instanceRole=primary -o name)
   kubectl -n <tenant> exec "$pod" -c postgres -- pg_dump -U <user> --format=custom <db> > <db>.dump
   ```

   Check that the dump restores into a scratch database before you rely on it.
3. Copy uploaded files and other content from the tenant's volumes the same way, or from the
   product's own storage.
4. If the customer asks for the code before the end of the period, give them a copy of the source repository now. It
   is handed over for good [at the end of the period](#everything-that-belongs-to-a-project).
5. Hand the files to the customer over a route the customer picked. Delete the operator's copy once
   the customer confirms receipt. Without an answer, delete it at `E + 31 days`, or 14 days after you handed it over
   if that is later. Record both dates.

## 3. Remove the tenant from Git

CI refuses this pull request before `E + 31 days`, and without the record from step 1 on `main`. It does not
know about an open export, so check the ticket first (step 2). For a kro `Tenant`, the removal itself deletes the namespace and the database.

Removal follows the GitOps way: one pull request that deletes the tenant's declaration, then a
deliberate deletion of what production protects from pruning.

   **Know which kind of tenant it is, because the two behave differently.**

- **A kro `Tenant`** (has `tenant.yaml`). Removing it makes kro delete the namespace it
     generated, and everything in it, **when the merge-queue candidate deploys**. The two-stage
     protection against pruning does not apply, because this is a cascade delete and not a prune,
     and an evicted candidate has still deleted the data. Treat the queue as the point of no
     return and make sure step 2 is done.
- **A hand-copied tenant** (no `tenant.yaml`). Production does not prune its namespace, claims,
     releases or databases (item 6), so they keep running after the merge until you delete them.

1. Delete `k8s/bases/apps/tenants/<tenant>/` and its line in
   `k8s/bases/apps/tenants/kustomization.yaml`. Delete the tenant's directory under
   `k8s/providers/hetzner/apps/tenants/<tenant>/` and any `docker` overlay, and their lines in the
   parent `kustomization.yaml`. Delete `k8s/providers/hetzner/apps/mail-senders/<tenant>/` and its line as
   well, if the project sends email: Crossplane then removes its sender at Amazon. For a kro `Tenant`, kro also removes the service account, role
   binding, network policy, `OCIRepository` and Flux `Kustomization` it generated.
2. In the same pull request, delete **every** OpenBao policy and role file for the tenant under
   `k8s/providers/hetzner/apps/openbao/`, and its grants in the `openbao-crossplane` policy in the
   OpenBao configuration job. There are variants: list them all with
   `ls k8s/providers/hetzner/apps/openbao/ | grep <tenant>` and expect names such as
   `policy-app-<tenant>.yaml`, `policy-app-<tenant>-readonly.yaml`, `auth-backend-role-<tenant>.yaml`,
   `…-preview`, `…-smtp-seed` and `…-calendar`, plus their lines in the directory's
   `kustomization.yaml`. Some belong to a shared helper (a calendar seed, an SMTP seed): remove
   one only when it names this tenant alone
   ([TENANTS.md, section 3](../TENANTS.md#3-secrets)).
   Remove the project's own names from the job as well: the policy it writes, and the policy in the
   list of the `external-secrets` role.
3. Remove the project from the restore lists: `scripts/restored-databases.yaml`,
   `scripts/restored-volumes.yaml`, `scripts/restored-volumes-left-out.yaml` and
   `scripts/check-restored-projects/projects-without-files.yaml`. CI refuses most entries of a project
   that is gone, but not one left in `charts` in `scripts/tests/test-restored-volumes-list.sh`. Remove
   that one too.
4. Remove the database from `hostDatabases` in `scripts/migrate-longhorn-v2/host_reboot.go`. **Keep the
   bucket and its rule in devantler-tech/cloudflare** (step 5). Then search for every other reference
   and remove it: `grep -rn "<tenant>" k8s scripts docs`. Typical
   leftovers are Kyverno exceptions, network-policy allow-lists in other namespaces, a Flagger or
   alert rule, and a `docs` mention.
5. Open the pull request as a draft, run the repository checks, and merge it through the normal
   lane. A merge-queue candidate is deployed before it merges, so an evicted candidate that
   removes a tenant has already acted on production
   ([production lane](../production-lane.md)); keep the pull request to this removal only.
6. **Hand-copied tenants only: production does not prune the protected objects.** Production
   disables pruning on every
   PersistentVolumeClaim, HelmRelease and Namespace, and a few hand-written annotations add
   CloudNativePG Clusters ([storage retention](../adr/storage-retention.md);
   [production lane](../production-lane.md), "Persistence retirement is always two-stage").
   After the pull request has merged and deployed, the tenant's workloads, namespace, database
   Cluster and claims can still be running. Step 4 deletes them.
7. Optionally run `kubectl -n observability create job --from=cronjob/prune-protected-orphan-alert
   "prune-protected-orphan-check-$(date +%s)"`. This is a **partial check only**: the job skips
   objects with an owner reference or marked adopted, and objects whose Kustomization is not Ready,
   so it will not see a leftover kro-generated namespace. Rely on the list in
   step 4 and the final check, not on this job.

## 4. Remove what the namespace did not take with it

Run the **Offboard a Hosted Project** workflow from `main`. Its output is encrypted; read it as
[described here](../../scripts/read-prod-operation-output/README.md).

1. **list**, with the project's name. It changes nothing. It shows the databases, the namespace and
   what is in it, the role bindings elsewhere that name it, every volume with its storage, and the day the last
   backup copy is gone. It ends with a code. It refuses a project that Git still names, a preview
   (`<project>-dev`) that is still there, and a backup that would outlive the agreement.
2. Read the list. Check that every line belongs to this project, and that step 2 is done.
3. **delete**, with the project's name and the code. If anything on the list changed since, it refuses
   and changes nothing. Go back to 1.
4. **check**, with the project's name and the deletion date that **delete** printed. It fails as long as anything is left.

**If a run stops halfway**, it fails and says so. Nothing needs to be undone: run **list** again, read
what is left, and delete that with the new code. Running it again after everything is gone changes
nothing. The project's name and the dates are visible in the public run; the output is not. If the
namespace sticks in `Terminating`, find what it waits on
(`kubectl get namespace <tenant> -o yaml`) and resolve that; do not remove finalizers to force it.

The tool does not reach these. Check each one and delete what is left:

- **Secrets in OpenBao.** Delete the tenant's `apps/<tenant>/` path (all versions) with an
  operator that has the right on the `secret/` mount, and confirm the path now lists empty. An
  `ExternalSecret` only projected it; the source stays until deleted.
- **DNS.** List the tenant's hostnames in the DNS zone. Records `external-dns` created are removed
  when its `HTTPRoute` goes, unless the controller is set not to; delete any that remain, together
  with their ownership TXT records. Confirm each hostname no longer resolves to the platform.
- **Certificates and other cluster-scoped objects.** Look for other cluster-scoped objects the
  tenant's directory created, such as a `ClusterRole` or a `ClusterPolicy` exception:
  `kubectl get clusterrolebinding,clusterrole -o name | grep <tenant>`.
- **Hetzner volumes.** Look in the Hetzner project for a detached volume that no PersistentVolume names.
  The tool finds such storage in Longhorn only.
- **Container images and packages.** The tenant's signed artifacts in the registry are the
  tenant repository's data. Delete package versions that hold customer data (a baked-in dataset,
  for example) there; a plain application image holds none.

## 5. Check that the database backups expire

The project's own bucket deletes each object 29 days after it was written
(`deploy/r2-bucket-lifecycles.yaml` in devantler-tech/cloudflare). The last one is written on the day
the database is deleted, so the bucket is empty 30 days later at the latest.

1. The tool in step 4 checks every place in the record. If no rule deletes one of them after 29 days, it
   refuses. Then add an expiry rule for exactly that folder in devantler-tech/cloudflare. Never shorten a
   rule that other projects share.
2. Nothing may write there any more. The database Cluster and its `ScheduledBackup` are gone (step 4);
   confirm that `kubectl get cluster.postgresql.cnpg.io -A` no longer shows the Cluster.
3. The rule must be in effect. **check** in step 4 fails when it is not.
4. Ask the maintainer to revoke the project's backup key in the Cloudflare dashboard. The expiry rule
   does not need it.
5. **Keep the bucket and its rule until the bucket is empty.** Removing the rule first would keep the
   backups for good. After `V`, remove both manifests from devantler-tech/cloudflare, then ask the
   maintainer to delete the empty bucket in the dashboard: Crossplane never deletes a bucket.

To delete the backups sooner on request, ask the maintainer on the ticket to empty that one bucket in
the dashboard. Give its full name.

This covers the database archives only. Velero's copies of the namespace, volumes included, are
handled in step 6.

## 6. Check the Velero copies

Velero backs up the whole namespace daily, volumes of the database
included (file-system backup and the data mover), so it holds a copy of the database for up to
14 days. Those backups expire by themselves. The namespace's Kopia repository does not.

The volume data of a namespace lives under
`kopia/<tenant>/` in the recovery bucket, described by a `BackupRepository`:

```sh
kubectl -n velero get backuprepositories.velero.io | grep <tenant>
```

After the last backup of the namespace has expired (`V`), Velero's repository maintenance removes
the data no backup uses. Check that a maintenance run has completed after `V`
(`status.lastMaintenanceTime` on that repository) and list the objects under
`kopia/<tenant>/`. If objects remain, ask the maintainer on the ticket to approve deleting that
prefix and then the `BackupRepository`, as the Velero runbook describes. Record `V` as the day
that listing is empty.

Set `V` to the later of `D + 30 days` for the database backups and the empty listing above.
If it is later than `D + 30 days`, the agreement's backup period is missed: tell the maintainer on
the ticket and do not send the email in step 8 as written.

## 7. Final check

Before sending the confirmation, show each line below in the ticket. Each one is a readback, not
an assumption.

| Check | How | Expect |
| --- | --- | --- |
| The tenant is gone from Git | `grep -rn "<tenant>" k8s` | no tenant manifest remains |
| Nothing left in the cluster | **check** in step 4 | succeeds; it covers the namespace, databases, role bindings, volumes and their Longhorn storage |
| No tenant objects in any namespace | `kubectl get all,pvc,cluster.postgresql.cnpg.io,externalsecret -A \| grep <tenant>` | none |
| No secrets | OpenBao `apps/<tenant>/` path listing | empty |
| Everything else is settled | [the list](#everything-that-belongs-to-a-project) | each line is deleted, handed over or kept with a reason |
| No DNS | each hostname, on public DNS | no record to the platform |
| No hosted domain | step 1 and **check** in step 4 | no approval, listeners, routes, grant, certificate, issuer, solver policies, monitor or TLS Secret copies remain |
| Database backups expire | step 5 | the backups are in the project's own bucket, no Cluster writes to it, the rule is in effect and the key is revoked |
| Orphan alert (partial) | the optional Job in step 3.7 | Succeeded, tenant not named; it cannot see a leftover kro namespace, so it proves nothing alone |
| Velero | step 6 | `kopia/<tenant>/` is empty or its removal is dated, `V` is set |

`D` is the date that **delete** printed. Write it in the ticket with the time of the last readback. It is the
**deletion date** of the platform data. Every backup copy expires or is removed by `V`.

## 8. Confirm to the customer

Send this by email from the operator, with the blanks filled and no technical detail beyond it.
Send it only after the table above holds and `V` is set.

> Subject: Hosting of `<project>` has ended and the data has been deleted
>
> Hello `<name>`,
>
> Hosting of `<project>` ended on `<E>`. As described in section 9 of our data processing
> agreement:
>
> - The project's data (workloads, databases, files and secrets) was deleted from the platform on
>   `<deletion date>`.
> - Our backups still hold copies of the project. They are deleted automatically when they expire,
>   at the latest on `<V>`, which is within 30 days after the deletion above.
> - `<A copy of your data was sent to you on <date>. / You did not ask for a copy.>`
>
> Reply to this email if you want more detail.
>
> `<operator name>`

Put a link to the pull request and the date of the email in the ticket. After `V`, remove the entry from the
record of ended projects, and close the ticket.

## Everything that belongs to a project

The agreement says: "I keep nothing unless EU or Danish law requires me to." So each part is deleted or
handed over, unless the last column names the reason to keep it. The customer's own account with
Devantler Tech is not part of the project. The privacy notice covers it.

| Part | What happens | How, and why |
| --- | --- | --- |
| Databases, files, secrets in the cluster | deleted at `D` | the tool, step 4 |
| Secrets in OpenBao | deleted at `D` | by hand, step 4 |
| Backups of databases and volumes | expire by `D + 30 days` | steps 5 and 6 |
| The project's GitHub repository, its packages and its issues | handed over at the end of the period | Transfer it to the customer, as the proposal promises the code. It holds the site's text and pictures, which can show people. If the customer does not want it, tell the maintainer, then delete it. GitHub can restore it for 90 days. Archiving keeps the data |
| Accounts of the project's own users | deleted at `D` | They are in the project's database. If the project uses the shared sign-in service, delete its application and the users that belong to it alone |
| Mailboxes and sending addresses | deleted at `D` | Offer the customer a copy of a mailbox with the export. Then delete the mailbox, its aliases and the sending identity. The project's own sender goes with step 3 |
| Domain and DNS | handed over or deleted | A customer's own domain stays with the customer: tell them which records to remove. Delete the records of a name under our domain |
| Visitor statistics | deleted at `D` | Remove its website, team and login from the Umami configuration, and check that Umami no longer shows the website. Offer the numbers with the export |
| Uptime and scheduled-job checks | deleted at `D` | Remove them from devantler-tech/healthchecks. Alert rules go with step 3 |
| Technical logs, traces and metrics | expire by themselves | logs and traces after 2 days, metrics after 14 days |
| Keys and accounts at other services (payment, text messages, calendar) | revoked at `D` | They belong to the customer. Revoke our access and tell the customer |
| Invoices and other accounting records | kept for 5 years from the end of the financial year | The Danish Bookkeeping Act requires it |
| The customer's portal account, orders and proposals | kept for 3 years after the last access | The privacy notice says so: the limitation period for claims. Remove the access when the hosting ends |
| The agreement, the ticket and the confirmation of the deletion | kept for as long as a claim is possible | To show that the deletion was done. They hold no data from the project |

## The first run

Before a real customer leaves, run the whole procedure once with a made-up project, in production, in a
slot of its own. It needs no customer data and costs nothing extra beyond a bucket with a few megabytes.

1. **Prepare.** Register a kro project with an invented name, a small website, a database with invented
   rows, one uploaded file, and the backups from
   [TENANTS.md, section 10](../TENANTS.md#10-backups-of-a-hosted-projects-database). Register a second one
   the same way. It must survive. Wait for one night's backup of both.
2. **End** the first one. Check that visitors no longer reach it, that its pods cannot reach the internet or the mail service,
   that its data is still there and that the next database backup succeeds. This is the first time the
   policy runs in production.
3. **Try to go too early.** Open the removal as a draft: CI must refuse it. Run **delete**: it must refuse.
   Close the draft without queueing it.
4. **Export** the database and the file, and restore the dump elsewhere.
5. **Ask for the deletion** as the made-up customer: add `deletionRequested` in a change of its own.
6. **Remove** the project from Git, then run **list**, read it, and run **delete**. Note how long the
   storage takes to detach. Run **delete** and **check** again: nothing may change.
7. **Compare the second project** before and after: the same objects, the same rows, a working backup.
8. **After 30 days**, check that the backups are gone. Then offboard the second project the same way.

Stop at once if a list names anything of another project. Each stage can be left as it is: the project is
only offline, and nothing is lost before step 6.

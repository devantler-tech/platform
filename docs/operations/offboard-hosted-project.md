# Offboard a hosted project

Use this when hosting for a project ends. It keeps the promise in section 9 of the hosting data
processing agreement:

- The customer can get a copy of their data within 30 days of the end.
- The project's data is deleted from the platform 30 days after the end, or sooner on request.
- Copies in backups are deleted at the latest 30 days after that.
- The deletion is confirmed to the customer by email.

The last promise keeps itself. A hosted project's database backups go to its own bucket,
`<project>-db-backups`, and the bucket deletes every object 29 days after it was written. Velero's
daily backups expire after 14 days. Nobody deletes a backup by hand (step 5 covers the
namespace's Kopia repository, which does not expire by itself).

People decide and a tool deletes. The [offboarding workflow](../../.github/workflows/offboard-hosted-project.yaml)
never starts by itself. It first shows a list of everything that goes, and it deletes only when it is
given the project's name and the code of exactly that list.
[#7926](https://github.com/devantler-tech/platform/issues/7926) tracks this procedure.

**Dates.** Write the end date `E`, the last day of hosting, in the ticket. The customer can ask for a copy
for 30 days after it, so steps 2 to 4 happen on `E + 31 days`, or sooner only when the customer asked for
that. Only the backup copies expire later. Velero's backups of the namespace
keep 14 days and expire by themselves. The namespace's Kopia repository stays until
repository maintenance clears it. Step 5 checks it and says what to do. Write `D` for the day the platform data is deleted and
`V` for the day the last backup copy is gone; `V` must be no later than `D + 30 days` (section 9
counts the backup period from the platform deletion, not from the end).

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
  (step 2 differs).
- Every CloudNativePG database: its Cluster name and the `destinationPath` of its ObjectStore. The
  path is the exact backup location, for example `s3://<project>-db-backups/<database>`
  ([TENANTS.md, section 10](../TENANTS.md#10-backups-of-a-hosted-projects-database)).
- Every public hostname the tenant served.
- Whether the tenant declared its own `external-dns` and its own OpenBao policy and role.

Take the backup location **from the manifest, never from memory or a guess**: step 4 checks the
folder you name.

## 1. Export for the customer (optional, on request)

Only on the customer's request, and only within 30 days of `E`.

**Finish the export first.** It must be complete, and handed over or stored privately, **before the
removal pull request in step 2 is opened or queued.** For a kro `Tenant`, a merge-queue candidate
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
4. Hand the files to the customer over a route the customer picked. Delete the operator's copy once
   the customer confirms receipt, or at `E + 31 days`, whichever comes first. Record both dates.

## 2. Stop the tenant and remove it from Git

**Do not queue the removal pull request before `E + 31 days`, unless the customer asked for an earlier
deletion.** For a kro `Tenant`, the removal itself deletes the namespace and the database, and the tool
in step 3 cannot hold that back.

Removal follows the GitOps way: one pull request that deletes the tenant's declaration, then a
deliberate deletion of what production protects from pruning.

   **Know which kind of tenant it is, because the two behave differently.**

- **A kro `Tenant`** (has `tenant.yaml`). Removing it makes kro delete the namespace it
     generated, and everything in it, **when the merge-queue candidate deploys**. The two-stage
     protection against pruning does not apply, because this is a cascade delete and not a prune,
     and an evicted candidate has still deleted the data. Treat the queue as the point of no
     return and make sure step 1 is done.
- **A hand-copied tenant** (no `tenant.yaml`). Production does not prune its namespace, claims,
     releases or databases (item 5), so they keep running after the merge until you delete them.

1. Delete `k8s/bases/apps/tenants/<tenant>/` and its line in
   `k8s/bases/apps/tenants/kustomization.yaml`. Delete the tenant's directory under
   `k8s/providers/hetzner/apps/tenants/<tenant>/` and any `docker` overlay, and their lines in the
   parent `kustomization.yaml`. For a kro `Tenant`, kro also removes the service account, role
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
3. Remove the database from `hostDatabases` in `scripts/migrate-longhorn-v2/host_reboot.go`. **Keep the
   bucket and its rule in devantler-tech/cloudflare** (step 4). Then search for every other reference
   and remove it: `grep -rn "<tenant>" k8s scripts docs`. Typical
   leftovers are Kyverno exceptions, network-policy allow-lists in other namespaces, a Flagger or
   alert rule, and a `docs` mention.
4. Open the pull request as a draft, run the repository checks, and merge it through the normal
   lane. A merge-queue candidate is deployed before it merges, so an evicted candidate that
   removes a tenant has already acted on production
   ([production lane](../production-lane.md)); keep the pull request to this removal only.
5. **Hand-copied tenants only: production does not prune the protected objects.** Production
   disables pruning on every
   PersistentVolumeClaim, HelmRelease and Namespace, and a few hand-written annotations add
   CloudNativePG Clusters ([storage retention](../adr/storage-retention.md);
   [production lane](../production-lane.md), "Persistence retirement is always two-stage").
   After the pull request has merged and deployed, the tenant's workloads, namespace, database
   Cluster and claims can still be running. Step 3 deletes them.
6. Optionally run `kubectl -n observability create job --from=cronjob/prune-protected-orphan-alert
   "prune-protected-orphan-check-$(date +%s)"`. This is a **partial check only**: the job skips
   objects with an owner reference or marked adopted, and objects whose Kustomization is not Ready,
   so it will not see a leftover kro-generated namespace. Rely on the list in
   step 3 and the final check, not on this job.

## 3. Remove what the namespace did not take with it

Run the **Offboard a Hosted Project** workflow from `main`. Its output is encrypted; read it as
[described here](../../scripts/read-prod-operation-output/README.md).

1. **list**, with the project's name. It changes nothing. It shows the databases, the namespace and
   what is in it, the role bindings elsewhere that name it, every volume with its storage, and the day the last
   backup copy is gone. It ends with a code. It refuses a project that Git still names, a preview
   (`<project>-dev`) that is still there, and a backup that would outlive the agreement.
2. Read the list. Check that every line belongs to this project, and that step 1 is done.
3. **delete**, with the project's name and, as details, the end date `E` and the code:
   `2027-03-01 0123456789abcdef`. Before `E + 31 days`, add `on-request`, and only if the customer
   asked for it. If anything on the list changed since, it refuses and changes nothing. Go back to 1.
4. **check**, with the project's name and the deletion date that **delete** printed. Add `no-database`
   if step 0 found no database. It fails as long as anything is left.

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

## 4. Check that the database backups expire

The project's own bucket deletes each object 29 days after it was written
(`deploy/r2-bucket-lifecycles.yaml` in devantler-tech/cloudflare). The last one is written on the day
the database is deleted, so the bucket is empty 30 days later at the latest.

1. The `destinationPath` recorded in step 0 must start with `s3://<project>-db-backups/`. If it does
   not, the backups may never expire: ask the maintainer on the ticket to delete exactly that folder,
   and do not continue to step 7 before it is empty. The tool in step 3 refuses such a
   project while its namespace exists. For a kro tenant the namespace is already gone by then, so only
   this check finds it.
2. Nothing may write there any more. The database Cluster and its `ScheduledBackup` are gone (step 2);
   confirm that `kubectl get cluster.postgresql.cnpg.io -A` no longer shows the Cluster.
3. The rule must be in effect. **check** in step 3 fails when it is not, or when the bucket's manifest
   is gone.
4. Ask the maintainer to revoke the project's backup key in the Cloudflare dashboard. The expiry rule
   does not need it.
5. **Keep the bucket and its rule until the bucket is empty.** Removing the rule first would keep the
   backups for good. After `V`, remove both manifests from devantler-tech/cloudflare, then ask the
   maintainer to delete the empty bucket in the dashboard: Crossplane never deletes a bucket.

To delete the backups sooner on request, ask the maintainer on the ticket to empty that one bucket in
the dashboard. Give its full name.

This covers the database archives only. Velero's copies of the namespace, volumes included, are
handled in step 5.

## 5. Check the Velero copies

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
the ticket and do not send the email in step 7 as written.

## 6. Final check

Before sending the confirmation, show each line below in the ticket. Each one is a readback, not
an assumption.

| Check | How | Expect |
| --- | --- | --- |
| The tenant is gone from Git | `grep -rn "<tenant>" k8s` | no tenant manifest remains |
| Nothing left in the cluster | **check** in step 3 | succeeds; it covers the namespace, databases, role bindings, volumes and their Longhorn storage |
| No tenant objects in any namespace | `kubectl get all,pvc,cluster.postgresql.cnpg.io,externalsecret -A \| grep <tenant>` | none |
| No secrets | OpenBao `apps/<tenant>/` path listing | empty |
| No DNS | each hostname, on public DNS | no record to the platform |
| Database backups expire | step 4 | the backups are in the project's own bucket, no Cluster writes to it, the rule is in effect and the key is revoked |
| Orphan alert (partial) | the optional Job in step 2.6 | Succeeded, tenant not named; it cannot see a leftover kro namespace, so it proves nothing alone |
| Velero | step 5 | `kopia/<tenant>/` is empty or its removal is dated, `V` is set |

Write the date and time of the last readback of the platform checks in the ticket. That is `D`, the
**deletion date** of the platform data. Every backup copy expires or is removed by `V`.

## 7. Confirm to the customer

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

Put a link to the pull request and the date of the email in the ticket, and close it.

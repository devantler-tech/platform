# Offboard a hosted project

Use this when hosting for a project ends. It keeps the promise in section 9 of the hosting data
processing agreement:

- The customer can get a copy of their data within 30 days of the end.
- The project's data is deleted from the platform 30 days after the end, or sooner on request.
- Copies in backups are deleted at the latest 30 days after that.
- The deletion is confirmed to the customer by email.

The simplest way to keep the last promise is to delete the backups **in the same sitting** as the
platform data. Then no backup outlives the platform deletion, and the 30-day backup window is spare.

Why a runbook and no automation: removing a tenant is rare, runs once per customer and needs
judgement at each step. The two things that go wrong silently are a prune opt-out that keeps the
tenant running, and CloudNativePG backups that stay in R2 after the database is gone (the
ObjectStore `retentionPolicy: 30d` only trims backups while a Cluster is archiving; nothing trims a
deleted Cluster's prefix). Both are covered below. [#7926](https://github.com/devantler-tech/platform/issues/7926)
tracks this procedure.

**Dates.** Write the end date `E` in the ticket. Everything below happens on or before `E + 30
days`, backups included. Velero's own backups of the namespace keep 14 days and expire by
themselves; nothing needs doing for them.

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
- Every CloudNativePG database: its Cluster name and the `destinationPath` of its ObjectStore. The
  path is the exact backup location, for example `s3://<bucket>/cnpg/<database>`. A tenant with a
  dedicated bucket names its own bucket instead of the shared one.
- Every public hostname the tenant served.
- Whether the tenant declared its own `external-dns` and its own OpenBao policy and role.

Take the backup location **from the manifest, never from memory or a guess**: the R2 step deletes
whatever you name.

## 1. Export for the customer (optional, on request)

Only on the customer's request, and only within 30 days of `E`. Do this before step 3.

1. Ask the tenant's own repository for its export route first. A product that has one (an admin
   export, a documented dump) is the better source, because it respects the product's data model.
2. Otherwise take a logical dump of each database from a pod that already has access, with a
   read-only role, and write it to a private location only the operator can read:
   `kubectl -n <tenant> exec <database>-1 -c postgres -- pg_dump --format=custom <db> > <db>.dump`.
   Do not log into a database with a role the tenant's workloads use.
3. Copy uploaded files and other content from the tenant's volumes the same way, or from the
   product's own storage.
4. Hand the files to the customer over a route the customer picked. Delete the operator's copy once
   the customer confirms receipt, or at `E + 30 days`, whichever comes first. Record both dates.

## 2. Stop the tenant and remove it from Git

Removal follows the GitOps way: one pull request that deletes the tenant's declaration, then a
deliberate deletion of what production protects from pruning.

1. Delete `k8s/bases/apps/tenants/<tenant>/` and its line in
   `k8s/bases/apps/tenants/kustomization.yaml`. Delete the tenant's directory under
   `k8s/providers/hetzner/apps/tenants/<tenant>/` and any `docker` overlay, and their lines in the
   parent `kustomization.yaml`. A tenant created from a kro `Tenant` has a `tenant.yaml` in its
   directory; deleting the directory removes the `Tenant`, and kro removes the namespace, service
   account, role binding, network policy, `OCIRepository` and Flux `Kustomization` it generated.
2. In the same pull request, delete the tenant's OpenBao policy and `AuthBackendRole` (the
   `app-<tenant>` policy and `auth-backend-role-<tenant>` under
   `k8s/providers/hetzner/apps/openbao/`) and remove their grants from the `openbao-crossplane`
   policy in the OpenBao configuration job, if the tenant had them
   ([TENANTS.md, section 3](../TENANTS.md#3-secrets)).
3. Search for every other reference and remove it: `grep -rn "<tenant>" k8s scripts docs`. Typical
   leftovers are Kyverno exceptions, network-policy allow-lists in other namespaces, a Flagger or
   alert rule, and a `docs` mention.
4. Open the pull request as a draft, run the repository checks, and merge it through the normal
   lane. A merge-queue candidate is deployed before it merges, so an evicted candidate that
   removes a tenant has already acted on production
   ([production lane](../production-lane.md)); keep the pull request to this removal only.
5. **Production does not prune the protected objects.** Production disables pruning on every
   PersistentVolumeClaim, HelmRelease and Namespace, and a few hand-written annotations add
   CloudNativePG Clusters ([storage retention](../adr/storage-retention.md);
   [production lane](../production-lane.md), "Persistence retirement is always two-stage").
   After the pull request has merged and deployed, the tenant's workloads, namespace, database
   Cluster and claims can still be running. Delete them by hand, in this order, naming the tenant's
   namespace in every command:

   ```sh
   kubectl -n <tenant> get cluster.postgresql.cnpg.io,helmrelease,pvc,pods
   kubectl -n <tenant> delete cluster.postgresql.cnpg.io <database>   # each database, by name
   kubectl delete namespace <tenant>
   ```

   Never run a delete without `-n`, and never delete by label across namespaces. If the namespace
   sticks in `Terminating`, find what it waits on (`kubectl get namespace <tenant> -o yaml`) and
   resolve that; do not remove finalizers to force it.
6. Run `kubectl -n observability create job --from=cronjob/prune-protected-orphan-alert
   "prune-protected-orphan-check-$(date +%s)"`. It must **Succeed** and its log must not name
   any of the tenant's objects.

## 3. Remove what the namespace did not take with it

Deleting a namespace does not remove everything. Check each item and delete what is left.

- **Volumes.** Every deleted claim leaves a PersistentVolume. With reclaim policy `Delete` the
  storage goes with it; with `Retain` the volume sits `Released` and the storage (a Hetzner volume
  that is billed, or a Longhorn volume that holds replica space) stays. List them, and for each
  one that names the tenant's namespace, follow **To discard the data** in
  [Reclaiming a released volume](../adr/storage-retention.md#reclaiming-a-released-volume).
  `kubectl get pv -o custom-columns=NAME:.metadata.name,CLAIM:.spec.claimRef.namespace,POLICY:.spec.persistentVolumeReclaimPolicy,PHASE:.status.phase`
  and look for the tenant's namespace. The readback must show none.
- **Secrets in OpenBao.** Delete the tenant's `apps/<tenant>/` path (all versions) with an
  operator that has the right on the `secret/` mount, and confirm the path now lists empty. An
  `ExternalSecret` only projected it; the source stays until deleted.
- **DNS.** List the tenant's hostnames in the DNS zone. Records `external-dns` created are removed
  when its `HTTPRoute` goes, unless the controller is set not to; delete any that remain, together
  with their ownership TXT records. Confirm each hostname no longer resolves to the platform.
- **Certificates and other cluster-scoped objects.** Look for cluster-scoped objects the tenant's
  directory created, such as a `ClusterRoleBinding` or a `ClusterPolicy` exception:
  `kubectl get clusterrolebinding,clusterrole -o name | grep <tenant>`.
- **Container images and packages.** The tenant's signed artifacts in the registry are the
  tenant repository's data. Delete package versions that hold customer data (a baked-in dataset,
  for example) there; a plain application image holds none.

## 4. Delete the tenant's database backups in R2

CloudNativePG archives to R2 under the prefix in the ObjectStore `destinationPath`. After the
database is gone, nothing trims the prefix, so delete it now, in the same sitting as step 3. The
shared bucket holds other consumers' prefixes (other tenants, Umami, Coroot, the customer identity
database) beside it, so this is the one step where a typo does real damage.

The commands below work with any S3 client that can reach R2. The sketch uses the AWS CLI with a
profile named `r2-offboarding`; the endpoint is the account's R2 endpoint, which the operator
already holds. The credential is a short-lived R2 API token created in the Cloudflare account for
this one deletion, scoped to **Object Read & Write on the one bucket** involved, and revoked when
the step is done. Not the shared in-cluster credential.

Set the two values you copied from the manifest in step 0, and nothing else:

```sh
BUCKET=<bucket-from-destinationPath>
PREFIX=cnpg/<database>/          # keep the trailing slash
EP=<the account's R2 endpoint>   # not written in this repository's docs
```

1. **Refuse a prefix that is not the tenant's.** The prefix must start with `cnpg/`, end with `/`,
   have a final segment equal to the database's name, and be copied from the removed
   manifest. Stop if you cannot show that in the ticket. A dedicated bucket (for example the
   wedding app's) is deleted by emptying that bucket, which is only valid when the bucket belongs
   to this tenant alone.
2. **Dry run and record the count.** Nothing is deleted yet:

   ```sh
   aws --profile r2-offboarding --endpoint-url "$EP" s3 ls "s3://$BUCKET/$PREFIX" --recursive --summarize | tail -3
   aws --profile r2-offboarding --endpoint-url "$EP" s3 ls "s3://$BUCKET/cnpg/" | head -50
   ```

   The first command lists only this database (base backups and `wals/`) and prints the object
   count and size. The second lists the sibling prefixes: record them and their number, so you
   can show afterwards that they are unchanged. If the first command lists a sibling's name
   or nothing at all, stop: the prefix is wrong.
3. **Make sure nothing writes to it.** The database Cluster and its `ScheduledBackup` are gone
   (step 2); confirm `kubectl get cluster.postgresql.cnpg.io -A` no longer shows it. A live Cluster
   would keep archiving WAL into the prefix.
4. **Delete it.**

   ```sh
   aws --profile r2-offboarding --endpoint-url "$EP" s3 rm "s3://$BUCKET/$PREFIX" --recursive
   ```

5. **Read it back.** The prefix must be empty, and the sibling prefixes unchanged:

   ```sh
   aws --profile r2-offboarding --endpoint-url "$EP" s3 ls "s3://$BUCKET/$PREFIX" --recursive --summarize | tail -3   # 0 objects
   aws --profile r2-offboarding --endpoint-url "$EP" s3 ls "s3://$BUCKET/cnpg/"                                      # same siblings as before
   ```

   Run the first command again a few minutes later; R2 listings can lag a deletion. If any object
   remains (the client reports a partial failure), rerun step 4; it is safe to repeat.
6. Revoke the temporary token and remove the local profile.

A bucket that a tenant owns alone (a dedicated bucket) is handled the same way, with an empty
`PREFIX`, after you have shown from the manifests that no other consumer names that bucket
(`grep -rn "<bucket>" k8s`). Delete the bucket itself in the Cloudflare tenant's repository
(`devantler-tech/cloudflare`), by Git, once it is empty.

Velero's copy of the namespace (and the file-system copies of its volumes) expire on their own
after 14 days. Note the date in the ticket: `date of removal + 14 days`. No action.

## 5. Final check

Before sending the confirmation, show each line below in the ticket. Each one is a readback, not
an assumption.

| Check | How | Expect |
| --- | --- | --- |
| The tenant is gone from Git | `grep -rn "<tenant>" k8s` | no tenant manifest remains |
| No namespace | `kubectl get namespace <tenant>` | NotFound |
| No tenant objects in any namespace | `kubectl get all,pvc,cluster.postgresql.cnpg.io,externalsecret -A \| grep <tenant>` | none |
| No volumes | the volume listing in step 3 | none for the tenant's namespace; no `Released` volume left; the Hetzner or Longhorn volume is deleted as well |
| No secrets | OpenBao `apps/<tenant>/` path listing | empty |
| No DNS | each hostname, on public DNS | no record to the platform |
| No database backups | step 4, step 5 | zero objects under the prefix; sibling prefixes unchanged |
| No orphan alert | the Job in step 2.6 | Succeeded, tenant not named |
| Velero | the Backup records for the namespace | expire by `removal + 14 days` |

Write the date and time of the last readback in the ticket. That is the **deletion date** you give
the customer.

## 6. Confirm to the customer

Send this by email from the operator, with the blanks filled and no technical detail beyond it.
Send it only after the table above holds.

> Subject: Hosting of `<project>` has ended and the data has been deleted
>
> Hello `<name>`,
>
> Hosting of `<project>` ended on `<E>`. As described in section 9 of our data processing
> agreement:
>
> - The project's data (workloads, databases, files and secrets) was deleted from the platform on
>   `<deletion date>`.
> - Copies of the project's database in our backups were deleted on the same date.
> - Our short-lived cluster backups keep copies for at most 14 days and expire by themselves; the
>   last one expires on `<removal + 14 days>`.
> - `<A copy of your data was sent to you on <date>. / You did not ask for a copy.>`
>
> Reply to this email if you want more detail.
>
> `<operator name>`

Put a link to the pull request and the date of the email in the ticket, and close it.

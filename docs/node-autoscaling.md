# Node Autoscaling

Automatic horizontal and vertical scaling of Hetzner worker nodes via the
[Kubernetes Cluster Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler/cloudprovider/hetzner)
with the Hetzner Cloud provider.

KSail natively installs and manages the Cluster Autoscaler when
`spec.cluster.autoscaler.node.enabled: true` is set in the ksail config.

---

## Architecture

```text
KSail (static baseline)
├── 3 control planes (cpx42, 8 vCPU / 16 GB, never autoscaled)
└── 3 static workers (cpx62, 16 vCPU / 32 GB, guaranteed minimum, Longhorn storage nodes)

Cluster Autoscaler (dynamic workers, managed by KSail)
├── Pool: autoscale-cx43 → 0-4 × CX43 (8 vCPU, 16 GB)
├── Pool: autoscale-cx53 → 0-4 × CX53 (16 vCPU, 32 GB)
├── Pool: autoscale-arc-runners → 0-1 × CX53 (CI runners only: ci-runner label + NoSchedule taint)
├── capacityBuffers: true (CapacityBuffer warm headroom, see overprovisioning/)
├── maxNodesTotal: 9 (total cluster nodes incl. baseline: 6 static + 3 autoscaler — one server slot stays reserved, see Cost guardrails)
└── Expander: [LeastNodes, LeastWaste] (priority chain)
```

- **Horizontal scaling** — autoscaler adds workers when pods are Pending due
  to insufficient resources, and removes underutilized workers after a
  configurable cooldown.
- **Vertical scaling** — multiple node pools with different server types.
  The expander is an ordered priority chain, `[LeastNodes, LeastWaste]`
  (upstream `--expander=least-nodes,least-waste`). `LeastNodes` runs first and
  keeps the pools that satisfy the pending pods with the fewest total new nodes
  — preferring the largest adequate type so a burst consolidates onto fewer,
  bigger servers; `LeastWaste` then breaks any tie by least idle CPU/memory.
  (`Price` is **not supported on Hetzner**: the cluster-autoscaler hcloud
  provider implements no pricing API, so KSail rejects it and the autoscaler
  crashes on startup.) See
  [cluster-autoscaler FAQ](https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/FAQ.md).
- **KSail integration** — KSail installs the Cluster Autoscaler Helm chart,
  generates the worker config secret (`cluster-autoscaler-config`), and
  manages the Talos snapshot lifecycle. Node pool configuration lives in
  `ksail.prod.yaml`, not in Flux manifests.
- **Storage architecture** — ⚠️ the three servers in the
  `autoscale-longhorn-v1` and `autoscale-longhorn-v2` pools **hold data**: every
  copy of every Longhorn V2 volume is on them. Never drain or delete one of them as
  if it were spare capacity. Replace at most one at a time, and only after every
  volume has all its copies back (#5582, #6351). The static KSail workers keep only
  the remaining Longhorn V1 copies, on their root filesystem under
  `/var/lib/longhorn`. The servers in the other pools are **compute-only**: their
  pods reach Longhorn volumes over the network through the CSI driver.
  A new worker gives about 30 % of its system disk to programs and the rest to
  Longhorn (`talos/workers/reserve-ephemeral-space.yaml`), whatever its server type.
  Servers in the `autoscale-cx53` and `autoscale-arc-runners` pools keep all but
  104 GiB for programs. Changing these sizes never resizes a running server.
  The Hetzner Cluster Autoscaler [does not support volume attachment](https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/cloudprovider/hetzner/README.md).

### Elastic V2 retirement components (inactive)

`longhorn-elastic-eviction-guard` adds a Kyverno `Pod/eviction` gate for
instance managers on ordinary elastic workers. Its separate
`longhorn-elastic-eviction-reader` component supplies read access to worker
metadata and Longhorn resources in `longhorn-system`. Neither component is
included in the production or local overlays. Ordinary elastic disks remain
excluded from replica placement.

Separate mutation and validation policies follow the native admission stages.
The guard binds an eviction that lacks a UID precondition to the fetched Pod
UID, preserving an explicitly supplied UID. Validation requires that exact UID
and resolves the actual Pod, its instance-manager owner, and its worker.
Eviction requires a Ready worker with a UID-bound
`storage.platform.devantler.tech/elastic-retirement:NoSchedule` taint, disabled
Longhorn placement, and requested replica eviction. Engine, frontend, replica,
shard, shard-group and backing-image process maps must be empty. Complete native
resource collections must also contain no matching placement, instance-manager
reference or orphan. Missing reads or inconsistent identities refuse eviction.
Fixed migration pools keep their existing retirement procedure.

This is an additional admission check. It neither changes a disruption budget
nor permits a cloud server deletion. Activation requires the reader in the
controllers layer before the policy in the infrastructure layer, together with
a reviewed owner for provider deletion protection and the durable retirement
fence. That owner must establish three healthy copies on distinct remaining
hosts and workload availability before releasing deletion protection, and must
restore protection before cancelling either placement fence. Safe client
prepacking, raw-device qualification, recovery and a controlled V2 scale-down
trial are separate prerequisites; adding this component alone does not enable
elastic replica storage.

The source action baseline includes the inactive policy. The separate
production action baseline requires every active rule and rejects unregistered
additions; activating this component also requires updating that baseline.

### How new nodes join

1. Cluster Autoscaler detects Pending pods with unmet resource requests.
2. It calls the Hetzner API to create a new server using:
   - `HCLOUD_IMAGE` — a Talos snapshot managed by KSail.
   - `HCLOUD_CLOUD_INIT` — base64-encoded Talos worker machine config
     generated by KSail.
3. The server boots Talos, applies the machine config, and joins the cluster.
4. Once the node is Ready, pending pods are scheduled.

---

## Configuration

All autoscaler configuration lives in `ksail.prod.yaml` under
`spec.cluster.autoscaler.node`:

```yaml
spec:
  cluster:
    autoscaler:
      node:
        enabled: true
        expander: [LeastNodes, LeastWaste]
        maxNodesTotal: 9
        scaleDownUnneededTime: "10m"
        capacityBuffers: true
        pools:
          - name: autoscale-cx43
            serverType: cx43
            location: fsn1
            min: 0
            max: 4
          - name: autoscale-cx53
            serverType: cx53
            location: fsn1
            min: 0
            max: 4
          - name: autoscale-arc-runners
            serverType: cx53
            location: fsn1
            min: 0
            max: 1
            labels:
              platform.devantler.tech/ci-runner: enabled
            taints:
              - key: platform.devantler.tech/ci-runner
                value: enabled
                effect: NoSchedule
```

| Field | Default | Description |
| ------- | --------- | ------------- |
| `enabled` | `false` | Enable/disable node autoscaling |
| `expander` | `LeastWaste` | Node selection strategy: `LeastWaste`, `LeastNodes`, `Random` (`Price` is unsupported on Hetzner — no pricing API). Accepts a single value or an ordered priority chain, e.g. `[LeastNodes, LeastWaste]` (requires KSail expander-list support; scalar-only up to v7.57.0) |
| `maxNodesTotal` | `0` (unlimited) | Hard ceiling on total cluster nodes, including the static baseline (see [ksail#5017](https://github.com/devantler-tech/ksail/issues/5017)) |
| `scaleDownUnneededTime` | `10m` | Time before an underutilized node is eligible for removal |
| `pools[].name` | — | DNS-1123 pool identifier |
| `pools[].serverType` | — | Hetzner server type (e.g., `cx23`, `cx33`) |
| `pools[].location` | — | Hetzner datacenter (e.g., `fsn1`) |
| `pools[].min` | — | Minimum nodes in pool |
| `pools[].max` | — | Maximum nodes in pool |
| `pools[].labels` / `pools[].taints` | — | Node labels and taints for the pool's servers (the runner pool uses both to keep ordinary workloads off) |
| `capacityBuffers` | `false` | Install the CapacityBuffer CRD and controller so the platform's `CapacityBuffer` reserves warm scale-up headroom |

### Cost guardrails

- **Hard max per pool** — `pools[].max` caps each pool independently. The two
  general pools are set to `4` so any single CX type can serve a full burst
  instead of forcing larger types, and the CI runner pool is capped at `1`; the `maxNodesTotal` total ceiling still caps the autoscaler at 3
  (`9 − 6` baseline), so this changes only the type distribution, never the
  node count.
- **Total node ceiling** — `maxNodesTotal` caps the **total cluster node
  count, including** the static baseline. Set to `9` (6 static + up to 3
  autoscaler). It is passed straight to cluster-autoscaler's
  `--max-nodes-total`, so the runtime already enforces this total.
- **serverLimit** (`spec.provider.hetzner.serverLimit`) — the Hetzner account
  hard cap (`10`). **Keep `maxNodesTotal` strictly BELOW `serverLimit`** —
  KSail's Talos snapshot build creates a TEMPORARY extra server, so a
  `10 ≤ 10` config leaves it no slot: every Talos image bump then fails at
  the snapshot-ensure step, evicting every merge-queue deploy and breaking
  Heal Prod until a slot is freed (the 2026-07 CD outage). KSail enforces
  `maxNodesTotal < serverLimit` for Talos+Hetzner since
  [ksail#6172](https://github.com/devantler-tech/ksail/pull/6172); the
  reserved slot here is that rule applied.
- **Expander** — `[LeastNodes, LeastWaste]` (current) is an ordered priority
  chain. `LeastNodes` runs first and keeps the pools that scale up with the
  fewest total new nodes (preferring the largest adequate type to keep the node
  count down); `LeastWaste` then breaks any remaining tie by least idle
  CPU/memory. The list form needs KSail expander-list support — releases up to
  v7.57.0 are scalar-only and reject a list, so the pinned `KSAIL_VERSION` must
  be bumped to a release that ships it first. (`Price` is unsupported on
  Hetzner.)
- **Scale-down** — underutilized nodes are removed after 10 minutes.

### Adding more pools

Add a new entry to the `pools` list in `ksail.prod.yaml` and name both changes in
`scripts/planned-server-changes.txt`: `setting cluster.autoscaler.node.pools[<pool>]` and
`setting cluster.autoscaler.node.chartValues`. The deploy then updates the Helm release. To raise a
limit, name `setting cluster.autoscaler.node.pools[<pool>].max` (or `.min`) instead of the pool. Each line
starts with its last day, at most 14 days ahead:

```text
<YYYY-MM-DD>  setting  cluster.autoscaler.node.pools[<pool>].max
<YYYY-MM-DD>  setting  cluster.autoscaler.node.chartValues
```

**Before you raise `max` above `min`,** check that the pool's servers are protected. The autoscaler may
remove any idle server above `min`, also an old one, unless its node has the annotation
`cluster-autoscaler.kubernetes.io/scale-down-disabled: "true"`. If a server that must stay lacks it, ask
the maintainer first. Look at every node with `autoscale` in its name; an older one may lack the label
`ksail.io/autoscaled`.

```bash
kubectl get nodes -o custom-columns='NODE:.metadata.name,PROTECTED:.metadata.annotations.cluster-autoscaler\.kubernetes\.io/scale-down-disabled'
```

Other pool changes can remove or replace servers, so the deploy stops at them and they cannot be
named: removing a pool, lowering a limit, or changing its server type, location, labels or taints.
They wait for devantler-tech/ksail#9151. If one cannot wait, the maintainer decides; the only way is a
reviewed pull request that changes the rule in `scripts/guard-ksail-plan.sh` for exactly that change.

---

## Pod rebalancing & consolidation (descheduler)

The Cluster Autoscaler only ever **adds or removes nodes** — it never moves a
running pod. Over time placement degrades (replica clumps after a node failure,
pods left on nodes that now violate their affinity, half-empty `autoscale-cx*`
nodes the autoscaler can't drain because one pod is stuck there). On clouds with
Karpenter that gap is closed by its *consolidation* feature, but **Karpenter has
no Hetzner provider** — so the platform pairs the autoscaler with the
[Kubernetes SIG Descheduler](https://github.com/kubernetes-sigs/descheduler)
instead: the descheduler evicts misplaced pods (the scheduler re-places them),
and the autoscaler reclaims any node that empties out
(`scaleDownUnneededTime: 10m`).

It runs as a `HelmRelease` in `kube-system`
(`k8s/providers/hetzner/infrastructure/controllers/descheduler/`), as a
two-replica Deployment on a 30-minute descheduling loop. Required pod
anti-affinity keeps the replicas on different nodes, and leader election lets
only the lease holder evict pods, so a standby survives a node drain. Enabled
strategies:

- **Placement repair** — `RemovePodsViolatingNodeAffinity` (required affinity),
  `RemovePodsViolatingNodeTaints`, `RemovePodsViolatingInterPodAntiAffinity`,
  `RemovePodsViolatingTopologySpreadConstraint` (hard constraints only), and
  `RemoveDuplicates` (re-spread replica clumps after node churn).
- **Consolidation** — `HighNodeUtilization` drains nearly-empty nodes
  (< 15% requested CPU **and** memory) toward the rest of the cluster so the
  autoscaler can delete them. kube-scheduler scores nodes with `MostAllocated`
  (`talos/cluster/pack-pods-onto-busy-nodes.yaml`), so evicted pods are more
  likely to land on a busier node that still fits than back on an empty-ish
  one. On a cx43, the DaemonSets plus Longhorn's per-node instance manager
  already request about 19% CPU and 21% memory (measured 2026-09-24), so a cx43
  never falls below 15%; a cx53's larger capacity puts the same requests at
  roughly half that. Raising the threshold above the cx43 floor is
  [#4167](https://github.com/devantler-tech/platform/issues/4167).

Guardrails (all in the `HelmRelease` values):

- Evictions go through the **eviction API**, so PodDisruptionBudgets are always
  honored.
- **PVC-backed pods are never evicted** (`PodsWithPVC` protection): CNPG
  clusters, Longhorn-attached workloads and openbao. Stateful moves
  stay deliberate runbook operations (see `docs/dr/`).
- All default protections stay on: DaemonSet, mirror/static, system-critical,
  terminating, local-storage, and failed bare pods are untouchable.
- `nodeFit: true` — a pod is only evicted if it provably fits on another node.
- Blast-radius caps: at most **2 evictions per node and 2 per namespace** per
  30-minute cycle.

Evictions surface as Kubernetes Events (visible in Coroot); watch for pods
bouncing between nodes every cycle — that's the signal a threshold is fighting
the scheduler and should be tuned down.

---

## Troubleshooting

### Autoscaler not scaling up

```bash
# Check autoscaler logs
kubectl -n kube-system logs -l app.kubernetes.io/name=cluster-autoscaler --tail=100

# Check for unschedulable pods
kubectl get pods -A --field-selector=status.phase=Pending

# Check autoscaler status ConfigMap
kubectl -n kube-system get cm cluster-autoscaler-status -o yaml
```

### Autoscaler nodes not joining

```bash
# Check if the Hetzner server was created
hcloud server list --selector hcloud/node-group

# Check Talos bootstrap status (if server IP is known)
talosctl -n <node-ip> health

# Verify the machine config is valid
talosctl validate --config worker.yaml --mode cloud
```

### Cluster rebuild

After a full cluster rebuild (`ksail cluster delete` + `create`):
1. KSail regenerates the worker config secret automatically.
2. KSail manages the Talos snapshot lifecycle — no manual snapshot
   creation is needed.

---

## Maintenance

### Talos version upgrades

**Talos upgrades wait** until production runs a KSail release with the fix of
devantler-tech/ksail#9151; the deploy stops at them.
[Runbook scenario 2](dr/runbook.md#scenario-2--planned-rolling-talos--kubernetes-upgrade) says what
to do until then. A Kubernetes upgrade must be named in `scripts/planned-server-changes.txt` in the
same pull request.

A Talos upgrade brings **both** node classes onto the new baseline:

1. KSail's snapshot lifecycle manager creates or updates the Talos
   snapshot automatically during `cluster update`, and the worker machine
   config is regenerated to match — so **new** autoscaler nodes boot the new
   version.
2. The static control planes and workers are upgraded in place (rolling).
3. **Existing autoscaler nodes are recycled automatically** so they follow the
   new baseline instead of drifting on the old version: after the refreshed
   cluster-autoscaler is ready, KSail cordons and drains each autoscaler node
   one at a time (via the Kubernetes eviction API, honoring
   PodDisruptionBudgets) and deletes its Hetzner server; the autoscaler then
   re-provisions any still-needed capacity from the new snapshot on demand.
   This runs only when the version actually changes — a no-op `cluster update`
   leaves autoscaler nodes untouched. A change to the image extensions counts as a
   new version. ⚠️ **Don't change the version or the extensions while production
   pins a KSail release without the fix for devantler-tech/ksail#9151:** older
   releases delete the storage servers one after another without waiting until their
   copies are rebuilt. See the KSail
   [Autoscaler Node Upgrades](https://ksail.devantler.tech/providers/hetzner/#autoscaler-node-upgrades)
   docs.

> A strict PodDisruptionBudget on a workload running on autoscaler nodes can
> slow or block the drain (the update fails rather than force-evicting), so keep
> PDBs realistic for compute-only/burstable workloads.

### Hetzner server type changes

Hetzner periodically renames or retires server types. Check the
[Hetzner Cloud changelog](https://docs.hetzner.cloud/changelog) and update
the `pools[].serverType` values in `ksail.prod.yaml`. The deploy stops at such a change; ask the
maintainer first.

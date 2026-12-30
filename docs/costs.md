# Platform costs

Low infrastructure cost is a design goal, alongside redundancy, backups, and
repeatable deployments. This is self-managed infrastructure used for real
business services, not a managed Kubernetes service or an uptime guarantee.

## Baseline budget

Public prices checked **25 December 2026**, in EUR excluding VAT, for
Falkenstein, where every server runs. Server prices leave out the IPv4 address,
which the table lists separately. Hetzner's website includes it and so shows
each server €0.50 higher.

This is a new-instance estimate, not the maintained platform's invoice.
Compute sizing follows [`ksail.prod.yaml`](../ksail.prod.yaml); networking
assumes one Primary IPv4 per node, one Floating IPv4 for the API endpoint, and
the configured LB11 load balancer.

| Resource                 | Count | Unit/month |    Subtotal |
| ------------------------ | ----: | ---------: | ----------: |
| CPX42 control plane      |     3 |     €69.49 |     €208.47 |
| CPX62 worker             |     3 |    €129.99 |     €389.97 |
| LB11                     |     1 |      €7.49 |       €7.49 |
| Primary IPv4             |     6 |      €0.50 |       €3.00 |
| Floating IPv4            |     1 |      €3.00 |       €3.00 |
| **Compute + networking** |       |            | **€611.93** |

The control planes run CPX42 because CX43 had no capacity in any configured
location on 18 December 2026. Moving them back to CX43 would cost €47.97
instead of €208.47 (#7976). A CPX42 costs €58.99 in Helsinki.

The workers run CPX62 because the cheaper CX53 had no capacity in any configured
location on 29 December 2026. Three CX53 would cost €88.47 instead of €389.97.
Their disk is half as large, so the volumes must fit before a move (#5582).

Count the running servers when you state what an instance costs. Hetzner's
invoice arrives about a month after the month it covers, so it misses every
server added since.

Rates come from Hetzner's [server price list][servers],
[load-balancer pricing][load-balancers], and [IPv4 pricing][ipv4]. Servers and
load balancers are billed hourly up to their monthly caps. Budget from current
public rates rather than assuming a legacy price will survive a replacement.

The production configuration can also keep one warm spare worker running, so new
workloads can start without waiting for a server to boot. One spare fits a
single server of either autoscaled size, so the autoscaler's least-waste
tiebreak picks the smaller CX43; the maintained instance ran a CX43 spare when
checked on 11 October 2026. That is **€16.49/month** with its Primary IPv4, or
**€628.42/month** for compute and networking. A CX53 spare would cost €29.99
instead.
Remove the [capacity buffer](../k8s/providers/hetzner/infrastructure/overprovisioning/capacity-buffer.yaml)
to run at the six-node figure, at the cost of slower scale-up.
During the Longhorn V2 migration (#5582) the ordinary overprovisioning buffer is
set to zero and the fixed
migration workers supply the spare room; restore it when they are retired.

## Add storage and usage

The subtotal above deliberately excludes these variable costs:

- **Persistent storage:** Longhorn keeps its replicas on each worker's
  included local disk, so replicated volumes add no separate charge. Their
  capacity is bounded by that disk, and replication, snapshots, and free-space
  headroom reduce it further; three workers do not give three disks of
  application data. Hetzner [block storage][volumes] is charged only for
  volumes created through the Hetzner CSI driver, at €0.0572 per provisioned
  GB-month. As an illustration, three 50 GB volumes would add **€8.58/month**,
  taking the six-node subtotal and that storage to **€620.51/month** before
  VAT and the other items below. This is an example, not a claim about live volume
  sizes.
- **Backups:** Cloudflare [R2 Standard storage][r2] costs $0.015 per GB-month
  beyond its free allowance, and $0.0185 for new subscriptions from 2027 and
  for all others from 15 March 2027; requests are charged separately.
  Retention, database write volume, and restore activity affect the bill.
  Check existing R2 usage before budgeting from a free allowance. Each hosted
  project adds [its own backups](TENANTS.md#what-it-costs).
- **Burst capacity:** autoscaled CX43 and CX53 workers beyond the warm spare
  are extra, billed for
  their lifetime. Their monthly server caps are €15.99 and €29.49 respectively,
  plus allocated IPv4. Pools can scale to zero; a retained resource still costs
  money even if its workloads are idle.
- **Other charges:** domains, provider snapshots, extra traffic, any paid
  service plans, temporary rollout resources, and taxes. R2 prices are in USD;
  currency conversion is not included in the EUR estimate.

Choose storage and backup retention for your recovery needs, not merely to
reach a headline price. See [storage setup](rwx-storage.md) and
[backups and recovery](dr/README.md).

## Why the price is low—and what you take on

The baseline uses shared-vCPU servers and open-source components, without a
separate managed Kubernetes control-plane fee. Shared CPU is economical for
variable, modest workloads; sustained CPU-heavy workloads may need larger or
dedicated resources. See Hetzner's [shared versus dedicated guidance][cloud].

For context, [Amazon EKS][eks] charges $0.10 per cluster-hour for standard
version support: $73 for a 730-hour month, before workers, storage, or networking.
That is one managed-service fee, not a like-for-like total-cost comparison.
Managed services take on responsibilities this platform leaves with its operator.

Redundant nodes and replicated storage are production foundations, not a
substitute for workload sizing, upgrades, security maintenance, monitoring,
tested restores, and incident response. Include that work in your budget;
the [architecture guide](architecture.md) describes the design and environment
differences.

[servers]: https://www.hetzner.com/cloud/
[load-balancers]: https://www.hetzner.com/cloud/load-balancer/
[ipv4]: https://docs.hetzner.com/general/infrastructure-and-availability/ipv4-pricing/
[volumes]: https://www.hetzner.com/cloud/block-storage/
[r2]: https://developers.cloudflare.com/r2/pricing/
[cloud]: https://www.hetzner.com/cloud/
[eks]: https://aws.amazon.com/eks/pricing/

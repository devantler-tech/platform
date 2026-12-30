# Platform costs

This platform is self-managed. It comes without an uptime guarantee.

## Baseline budget

Start with [the production configuration](../ksail.prod.yaml). Look up each
server type in the region you plan to use. Check capacity there before choosing
an alternative. A smaller worker can have less local disk. Check that the
volumes fit before moving them.

Multiply the count of each server type by its monthly rate. Include the
configured load balancer, one Primary IPv4 per node and a Floating IPv4 for the
API endpoint. Check whether each rate already includes an address. Count all
running servers, including temporary ones, even if they are missing from the
last invoice.

Rates come from Hetzner's [server price list][servers],
[load-balancer pricing][load-balancers], and [IPv4 pricing][ipv4]. Servers and
load balancers are billed hourly up to their monthly caps. Budget from current
public rates rather than assuming a legacy price will survive a replacement.

The production configuration can also keep one warm spare worker running, so new
workloads can start without waiting for a server to boot. One spare fits a
single server of either autoscaled size, so the autoscaler's least-waste
tiebreak picks the smaller CX43. Include its server and IPv4 charges if you
enable the [capacity buffer](../k8s/providers/hetzner/infrastructure/overprovisioning/capacity-buffer.yaml).
Without the buffer, scale-up takes longer.
During the Longhorn V2 migration (#5582) the ordinary overprovisioning buffer is
set to zero and the fixed
migration workers supply the spare room; restore it when they are retired.

## Add storage and usage

Include these variable costs too:

- **Persistent storage:** Longhorn keeps its replicas on each worker's
  included local disk, so replicated volumes add no separate charge. Their
  capacity is bounded by that disk, and replication, snapshots, and free-space
  headroom reduce it further; three workers do not give three disks of
  application data. Hetzner [block storage][volumes] is charged only for
  volumes created through the Hetzner CSI driver, at €0.0572 per provisioned
  GB-month. As an illustration, three 50 GB volumes would add **€8.58/month**
  before VAT.
- **Backups:** Cloudflare [R2 Standard storage][r2] costs $0.015 per GB-month
  beyond its free allowance, and $0.0185 for new subscriptions from 2027 and
  for all others from 15 March 2027; requests are charged separately.
  Retention, database write volume, and restore activity affect the bill.
  Check existing R2 usage before budgeting from a free allowance. Each hosted
  project adds [its own backups](TENANTS.md#what-it-costs).
- **Burst capacity:** include autoscaled workers and their allocated IPv4
  addresses for their lifetime. Pools can scale to zero. Retained resources
  still cost money even when idle.
- **Other charges:** domains, provider snapshots, extra traffic, any paid
  service plans, temporary rollout resources, currency conversion and taxes.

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

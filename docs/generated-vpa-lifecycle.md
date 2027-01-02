# Generated VPA lifecycle

The three auto-VPA GeneratingPolicies create an autoscaler in the workload's
namespace with an owner reference to that workload's actual UID. A replacement
with the same name is a different owner. Kubernetes garbage collection can remove
the previous owner's autoscaler; Kyverno generates the replacement for the current
owner. No controller or blockOwnerDeletion permission is added.

The ownership change is backported from reviewed kyverno-policies revision
8a36995dcf62df42448f494e024681533ebbe48a. The Platform keeps its existing
name formula, namespace exclusions, update modes and resource bounds, except for
a 2Gi memory ceiling instead of 6Gi, lower ones on Crossplane and its AWS providers
(#7922), and four workloads whose written limit is far above their request: the Coroot
server, its ClickHouse database (request up to 1920Mi), FleetDM and Velero (#8675).
There the autoscaler sets only the request, and the limit stays as written. Both consumer discovery
guards allow only the complete reviewed generators, without CEL variables, arbitrary
resource reads or additional generated objects.

## Validation and deployment evidence

Run the policy fixtures with the repository-pinned Kyverno CLI, followed by the
[ownership](../scripts/tests/test-auto-vpa-generating-policy-ownership.sh) and
[namespace exclusion](../scripts/tests/test-auto-vpa-generating-policy-exclusion.sh)
checks. The ownership check covers all three workload kinds, same-name
replacements, and malformed or stale owner UIDs.

After deployment, inspect generated autoscalers against the current workloads'
UIDs and confirm that a normal workload replacement receives an autoscaler bound
to its new UID. For a live ownership issue, check the recommender's current logs
and the matching Coroot observation window.

The legacy orphan cleanup is complete. Its
[protected run](https://github.com/devantler-tech/platform/actions/runs/40635750896)
and [production follow-up](https://github.com/devantler-tech/platform/issues/5408#issuecomment-6463273062)
record the outcome.

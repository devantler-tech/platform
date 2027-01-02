# Cilium default-deny proof

The [disposable proof report for #3501](https://github.com/devantler-tech/platform/issues/3501#issuecomment-5966258087)
records that Actions run `37102114892` passed on October 3, 2026. The test confirmed
that the generated policy blocked traffic where no rule allowed it, preserved allowed
HTTP and DNS, and cleaned up the disposable cluster.

[Platform #4406](https://github.com/devantler-tech/platform/pull/4406) shipped the
policy fix. The [production readback](https://github.com/devantler-tech/platform/issues/3501#issuecomment-5967331389)
confirmed that the generated default-deny policies were valid.

The [default-deny shape test](../scripts/tests/test-add-default-deny-shape.sh)
continues to check the Kyverno generator and the policy used by Flux.

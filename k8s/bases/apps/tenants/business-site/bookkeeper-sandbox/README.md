# Bookkeeper sandbox activation

This package installs the suspended Bookkeeper receipt CronJob and the separate
credential projection for the Stripe fee scan.

## Stripe fee scan

The development reader projects one restricted Stripe sandbox key with the
`rk_test_` prefix into a dedicated Secret. Verify synchronization through
ExternalSecret status before running the reviewed Bookkeeper candidate.

```sh
kubectl -n business-site-dev wait --for=condition=Ready \
  secretstore/bookkeeper externalsecret/bookkeeper-stripe-sandbox --timeout=90s
```

Dispatch **Verify Bookkeeper Stripe Sandbox** from protected Platform main after
the projection is ready and the sandbox contains the synthetic fee dated
December 13, 2026 UTC. The scan covers December 13 from 00:00 UTC up to, but
excluding, December 14 at 00:00 UTC. The verifier builds the signed, current
Bookkeeper candidate and sends the sandbox key over standard input to a
disposable scanner container. The operation succeeds only after seeing the one expected fee
and zero drafts. It uses no mailbox or Numina credentials and runs on demand.
Track acceptance on [Bookkeeper #25](https://github.com/devantler-tech/bookkeeper/issues/25).

If the run stopped at the stale-source guard before it loaded credentials,
run `bash scripts/dispatch-bookkeeper-stripe-sandbox-retry.sh <stale-run-id>`
from the Platform checkout. The helper reports pending validation of current
signed main and binds a single new first-attempt dispatch to the validated
revision. Repeat the command with the same run ID to check progress or
retrieve an existing sandbox job. If the dispatch guard skipped a run
because main moved, the helper can retry once the new revision passes the
same checks. Use `--verify-only` to check eligibility without dispatching.

## Receipt collector

Complete the credential follow-up before creating a receipt-verification Job or
enabling the schedule.

The protected mailbox publisher accepts a verified enrollment receipt and the
date of the synthetic fixture. It creates a separate mailbox record in
OpenBao, verifies it through readback, and preserves any existing version.
Use the signed credential overlay that selects that record before running
the collector.

1. Confirm a mailbox containing only synthetic receipts and a separate Numina
   test company. Provision the four private inputs in development credential
   custody and verify the Numina credential resolves to the approved test
   company. [Business Site package](https://github.com/devantler-tech/business-site/blob/v3.77.0/deploy/bookkeeper/README.md)
2. Render `deploy/bookkeeper/dev/credentials` from the exact signed Business
   Site release pinned in this directory's Kustomization. Import its receipt
   ExternalSecret through a separate reviewed GitOps change while the schedule
   stays suspended. It uses the ServiceAccount and SecretStore already owned
   by this package.
3. Before any run, confirm the store can authenticate and the ExternalSecret
   has synchronized the namespace-local `bookkeeper` Secret.

   ```sh
   kubectl -n business-site-dev wait --for=condition=Ready \
     secretstore/bookkeeper externalsecret/bookkeeper --timeout=90s
   ```

Verify synthetic receipt attachment and deduplication in the approved test
company. Before enabling automatic posting, also prove that Numina rejects
stale draft revisions on both attachment and posting.

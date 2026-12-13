# Bookkeeper sandbox activation

This package installs the suspended Bookkeeper receipt CronJob and the separate
credential projection for the Stripe fee scan.

## Stripe fee scan

The development reader projects one Stripe test key into a dedicated Secret.
Verify synchronization through ExternalSecret status before running the
reviewed Bookkeeper candidate against synthetic Stripe transactions.

```sh
kubectl -n business-site-dev wait --for=condition=Ready \
  secretstore/bookkeeper externalsecret/bookkeeper-stripe-sandbox --timeout=90s
```

Mount the projected key as a read-only file in the verification runtime. Run
`sync-stripe-fees` in its default dry-run mode and retain only the result and
counts. The Stripe check has no scheduler entry, mailbox inputs or Numina
credentials. Track acceptance on [Bookkeeper #25](https://github.com/devantler-tech/bookkeeper/issues/25).

## Receipt collector

Complete the credential follow-up before creating a receipt-verification Job or
enabling the schedule.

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

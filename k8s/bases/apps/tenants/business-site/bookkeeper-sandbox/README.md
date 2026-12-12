# Bookkeeper sandbox activation

Flux applies the suspended CronJob and its egress policy from
`bookkeeper/dev` in the Business Site's verified release. Complete the
credential follow-up before creating a verification Job or enabling the schedule.

1. Confirm a mailbox containing only synthetic receipts and a separate Numina
   test company. Provision the four private inputs in development credential
   custody and verify the Numina credential resolves to the approved test
   company. [Business Site package](https://github.com/devantler-tech/business-site/blob/main/deploy/bookkeeper/README.md)
2. Render `deploy/bookkeeper/dev/credentials` from the same signed Business
   Site release the development OCIRepository verified. Import the rendered
   ServiceAccount, SecretStore, and ExternalSecret through a separate reviewed
   GitOps change while the schedule stays suspended.
3. Before any run, confirm the store can authenticate and the ExternalSecret
   has synchronized the namespace-local `bookkeeper` Secret.

   ```sh
   kubectl -n business-site-dev wait --for=condition=Ready \
     secretstore/bookkeeper externalsecret/bookkeeper --timeout=90s
   ```

Verify synthetic receipt attachment and deduplication in the approved test
company. Before enabling automatic posting, also prove that Numina rejects
stale draft revisions on both attachment and posting.

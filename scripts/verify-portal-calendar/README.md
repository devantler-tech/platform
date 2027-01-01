# iCloud booking acceptance

The protected calendar workflow offers the `verify-portal-icloud-calendar-acceptance`
confirmation. Use a pinned, signed Business Site image that includes the iCloud
adapter and the acceptance command.

The acceptance check reads the existing `verification-json` enrollment and a
separate `acceptance-markers-json` field from the same confined OpenBao record.
The marker field contains only `movedOccurrence` and `allDay`, each with
`start` and `end` timestamps carrying a UTC offset. Record the moved
occurrence's actual busy time and the all-day event's Copenhagen civil-day
boundaries. Verify that both belong to the selected calendar.

Update the marker field through the approved OpenBao path using its current
KV version as the write condition. This lets the operator replace fixture
times without exporting or replacing the existing enrollment. External Secrets
projects one file containing the enrolled credential, ordinary busy interval
and two markers. The acceptance command checks all three intervals and the
workflow verifies removal of the temporary resources.

## Pace renewals in Stripe Test mode

The `verify-company-stripe-pace` confirmation runs the portal's own Pace changes against Stripe: start,
repeated start, withdrawal and ending, across three renewals on a Stripe test clock. It uses the test key
and network policy of `verify-company-stripe-test`, and can take seven minutes. Only `devantler` can start it:

```sh
gh workflow run verify-portal-google-calendar.yaml -R devantler-tech/platform -f confirm=verify-company-stripe-pace
```

A failure names the step, and whether the key lacks a permission there. The key needs write access to test
clocks, customers, prices and subscriptions, and read access to invoices.

## Payment pages in Stripe Test mode

The `verify-company-stripe-checkout` confirmation opens the payment page for each kind of order, compares the
amount, currency and payment type with the portal's own, and closes the page. It covers private and business
customers, both languages, monthly hosting, add-ons, and a company in another EU country. Nothing is paid. It uses
the test key and network policy of `verify-company-stripe-test`. Only `devantler` can start it:

```sh
gh workflow run verify-portal-google-calendar.yaml -R devantler-tech/platform -f confirm=verify-company-stripe-checkout
```

A failure names every page that failed, and whether the key lacks a permission there. The key needs read access
to tax rates, and write access to checkout sessions and customers.

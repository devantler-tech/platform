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

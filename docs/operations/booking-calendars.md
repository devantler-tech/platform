# Booking calendars at Google and Apple

Before the portal offers an appointment, it is to check a Google and an iCloud calendar for busy
times. Booking is still closed, and the running portal reads neither calendar yet:
[opening it](https://github.com/devantler-tech/platform/issues/7109) is separate work. What the two
calendars need at Google and Apple is set up by hand, and stays a recorded exception to
[managing everything from Git](https://github.com/devantler-tech/monorepo/issues/5328).

| By hand                                                                                      | Why it is not declared                                                                                         |
|----------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------|
| One Google Cloud project with the Calendar API enabled, and one service account with its key | Crossplane would need a Google credential of its own, also made by hand and with far more access than this one |
| Sharing the Google calendar with the service account                                         | Someone who may manage its sharing does it, from their own Google account                                      |
| Sharing the iCloud calendar with a separate Apple Account                                    | Only the calendar's owner can share it, from their own Apple Account                                           |
| That Apple Account and its app-specific password                                             | Apple has no API to create either                                                                              |

## Set up again

1. In the owner's Google Cloud project, enable the Google Calendar API. Create a service account
   without any project role, and a JSON key for it.
2. In Google Calendar, share the calendar with the service account's address as **See only free/busy
   (hide details)**. Copy the calendar's ID from its integration settings.
3. At Apple, use an Apple Account that serves only the portal:
   1. As the calendar's owner, share the calendar with it privately, as **View Only**, and accept the
      share as that account.
   2. As that account, create an app-specific password.
   3. As the owner, make sure that the calendar has a past busy event of 1 to 30 minutes without
      personal details. The check passes only if it finds that event.
4. Store both credentials in OpenBao, never in Git. Delete the downloaded key file afterwards:

   | Record                                      | Properties                                                                                                                                             |
   |---------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------|
   | `apps/business-site/portal-calendar-google` | `calendar-id`, and `service-account-json` with the key                                                                                                 |
   | `apps/business-site/portal-calendar-icloud` | `verification-json`, in the form that the [portal's booking guide](https://github.com/devantler-tech/business-site/blob/main/server/BOOKINGS.md) shows |

   The record for iCloud also needs the calendar's CalDAV address as the portal's account sees it, and
   the start and end of the past event.
5. Run the protected check from `main` once for each calendar. It accepts only runs that `devantler`
   starts:

   ```sh
   gh workflow run verify-portal-google-calendar.yaml -R devantler-tech/platform -f confirm=verify-portal-google-calendar
   gh workflow run verify-portal-google-calendar.yaml -R devantler-tech/platform -f confirm=verify-portal-icloud-calendar
   ```

Starting a check says nothing about its result. Each command prints the address of the run that it
started; if it prints none, update `gh`, or open the newest run of the workflow and check its start
time. A credential is verified only when that run succeeds. To wait for it, use the number at the end
of the address:

```sh
gh run watch <number> -R devantler-tech/platform --exit-status
```

After a new key passes, delete the old one in Google Cloud.

The check proves that a stored credential can read its calendar, for example after a key was replaced
or the sharing was changed. It runs in a temporary job, so it says nothing about the running portal.

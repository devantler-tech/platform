# Booking calendars at Google and Apple

Before the portal offers an appointment, it is to check a Google and an iCloud calendar for busy
times. Booking is still closed, and the running portal reads neither calendar yet:
[opening it](https://github.com/devantler-tech/platform/issues/7109) is separate work. What the two
calendars need at Google and Apple is set up by hand, and stays a recorded exception to
[managing everything from Git](https://github.com/devantler-tech/monorepo/issues/5328).

| By hand                                                                                      | Why it is not declared                                                                                         |
|----------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------|
| One Google Cloud project with the Calendar API enabled, and one service account with its key | Crossplane would need a Google credential of its own, also made by hand and with far more access than this one |
| Sharing the Google calendar with the service account                                         | Only the calendar's owner can share it, from their own Google account                                          |
| An app-specific password for the iCloud calendar                                             | Apple has no API to create one                                                                                 |

## Set up again

1. In the owner's Google Cloud project, enable the Google Calendar API. Create a service account
   without any project role, and a JSON key for it.
2. In Google Calendar, share the calendar with the service account's address as **See only free/busy
   (hide details)**. Copy the calendar's ID from its integration settings.
3. In the Apple account, create an app-specific password for the portal.
4. Store both credentials in OpenBao, never in Git:

   | Record                                      | Properties                                                                                                                                             |
   |---------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------|
   | `apps/business-site/portal-calendar-google` | `calendar-id`, and `service-account-json` with the key                                                                                                 |
   | `apps/business-site/portal-calendar-icloud` | `verification-json`, in the form that the [portal's booking guide](https://github.com/devantler-tech/business-site/blob/main/server/BOOKINGS.md) shows |

5. Run the protected check from `main` once for each calendar. It accepts only runs that `devantler`
   starts:

   ```sh
   gh workflow run verify-portal-google-calendar.yaml -R devantler-tech/platform -f confirm=verify-portal-google-calendar
   gh workflow run verify-portal-google-calendar.yaml -R devantler-tech/platform -f confirm=verify-portal-icloud-calendar
   ```

The check proves that a stored credential can read its calendar, for example after a key was replaced
or the sharing was changed. It runs in a temporary job, so it says nothing about the running portal.

# Business site email workload identity

This production bundle binds the business site WebApp to its dedicated SES sender.
The deployment admission policy projects a one-hour, STS-audience token into the
web container at `/run/ses-identity/token`. The mail runtime exchanges the token
for temporary AWS credentials and reads the renewed projection as needed.
The same volume holds a ten-minute proof for our GitHub token broker at
`/run/ses-identity/broker-token`. The portal exchanges it for a read-only GitHub token
when a customer downloads the code of a project, and stores nothing. The broker's
reviewed policy `portal-project-code` in devantler-tech/.github decides which
repositories that token can read.
The workload admission policy confines the service account to the WebApp's
Deployment and its controller-managed ReplicaSets and Pods. One other workload
may use it: the website's daily project code check, whose Pods can hold a proof for the
token broker but never a mail token.

The bundle does not change which sender the site uses. The projection reaches
the pods when kro next applies the WebApp's Deployment, for example with the next
site release.

## Switching the sender

The portal settings select the SES transport with `PORTAL_SES_REGION`,
`PORTAL_SES_ROLE_ARN` and `PORTAL_SES_TOKEN_FILE`, in place of the two SMTP file
settings. The site refuses to start when the token file is missing, so confirm
that the running pods carry the `ses-identity` volume before switching. Verify
delivery through the portal and an STS renewal before retiring the SMTP
credential. Until then, rollback restores the SMTP settings.

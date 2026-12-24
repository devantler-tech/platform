# Business site email workload identity

This production bundle binds the business site WebApp to its dedicated SES sender.
The deployment admission policy projects a one-hour, STS-audience token into the
web container at `/run/ses-identity/token`. The mail runtime exchanges the token
for temporary AWS credentials and reads the renewed projection as needed.
The workload admission policy confines the service account to the WebApp's
Deployment and its controller-managed ReplicaSets and Pods.

The bundle is available as a standalone render for review. The separate
infrastructure admission policy must be enforcing before the apps overlay
creates the service account and AWS role. Enable the bundle after confirming
that policy, the Platform issuer, the token-request policy and the business site
release with SES support. The authorization ledger must approve the activated
render.

The portal settings select the SES transport using the regional endpoint, the
send-only role ARN and the projected token path. A reviewed WebApp revision
triggers the Deployment admission policy. Confirm that the resulting pods have
the projection before switching the settings. Verify delivery through the portal
and an STS renewal before retiring the SMTP credential. Rollback uses the
retained SMTP settings and credential until that verification is complete.

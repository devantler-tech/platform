# Business site email workload identity

This production bundle binds the business site WebApp to its dedicated SES sender.
The deployment admission policy projects a one-hour, STS-audience token into the
web container at `/run/ses-identity/token`. The mail runtime exchanges the token
for temporary AWS credentials and reads the renewed projection as needed.
The workload admission policy confines the service account to the WebApp's
Deployment and its controller-managed ReplicaSets and Pods.

The site's [portal settings](../../../../bases/apps/tenants/business-site/external-secret-runtime.yaml)
select this sender with `PORTAL_SES_REGION`, `PORTAL_SES_ROLE_ARN` and
`PORTAL_SES_TOKEN_FILE`. The site refuses to start when the token file is
missing, or when SMTP settings are present as well.

## Switching back

Revert the change that selected this sender, which also restores its test. Order,
receipt and invoice mail waits and is retried, but invitations and hosting
notices stop after three attempts, so look for those afterwards.

The SMTP credential stays in the site's Secret for this. Verify delivery through
the portal and an STS renewal before retiring it.

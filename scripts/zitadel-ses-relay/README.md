# Customer identity mail relay

ZITADEL submits messages to the relay over the pod's IPv4 loopback interface.
The relay accepts the designated identity sender and supplies the SMTP
envelope recipients to SES separately from the original MIME message. It
returns acceptance when SES provides a message ID. Temporary responses leave
retries with the SMTP client.

The relay takes an AWS region, a send-only role ARN and the path to its projected
service account token. The SDK exchanges that token for temporary credentials
and reopens the token file when the credentials need renewal. The token volume
belongs to the relay container. Port 2525 is local to the pod, and
`--healthcheck` checks that the loopback listener is reachable.

The publish workflow tests and builds the Linux amd64 image before publishing
and signing its verified bytes from the protected default branch. The
customer identity setup and a live delivery test govern activation.

# Email outbound relay

**Status:** Accepted. The maintainer chose a hosted relay, Amazon SES in
`eu-central-1`, on 2026-11-13.

## Context

Company Email first planned direct delivery from the cluster (#5481). That needs
a stable sending address with matching reverse DNS, routed only for the Email
server. On 2026-11-13 the maintainer chose a hosted relay. The initial service
should be the lowest-cost option that meets the business's needs, with room to
switch to a more capable service later. No dedicated address is bought.
Inbound mail, migration and recovery are unchanged.

## Decision

- **Amazon SES** on the existing AWS account, pay-per-use, in `eu-central-1`.
  At about $0.10 per 1,000 messages it costs pennies at this volume, and its
  terms allow ordinary mailbox mail from our own domain.
- **The mail domain is an SES identity** with 2048-bit Easy DKIM, plus a custom
  MAIL FROM domain on a subdomain, so both SPF and DKIM align for DMARC. SES
  signs every relayed message, so the server signs none and keeps no signing
  key. Upstream's automatic keys would add two signatures, and SES refuses a
  message with two `DKIM-Signature` headers: outside mail sent on 2026-11-29 was
  bounced that way.
- **Stalwart relays all outbound mail** to the SES SMTP endpoint on port 587,
  with STARTTLS and SMTP authentication.
- **Send-only relay identity.** An IAM user may only `ses:SendRawEmail` on that
  identity, with the sender limited to the mail domain. Crossplane creates its
  access key and publishes the key ID, which is the SMTP username, and the
  derived SES SMTP password. That password is valid only for the provider's
  own region, which is why SES runs in `eu-central-1`. A platform-applied
  PushSecret seeds one complete username and password pair when the OpenBao
  record is absent. OpenBao owns the active pair after initialization, and
  the Email server reads that pair. Reconciliation preserves existing and
  restored values.
- **Ownership.** The identity and MAIL FROM domain grant no permission, so the
  `aws` tenant owns them. The SMTP user, its policy and its key stay
  platform-owned, like the EKS CI role, so the public tenant cannot widen them.
- **DNS.** The platform's external-dns publishes the three DKIM CNAMEs and
  the MAIL FROM domain's MX and SPF records as DNS-only `DNSEndpoint`
  resources. They are new names, so each keeps one owner; external-dns also
  manages MX and TXT records for this. SPF is checked on the MAIL FROM domain,
  so the mailbox domain's own SPF record, which still lists the existing
  provider, is unchanged. The existing DMARC record keeps its current owner.
- **Production access** is requested through a reviewed main-only workflow.
  Until SES grants it, its sandbox delivers only to verified recipients.
- **Swappable.** Changing relay means changing Stalwart's relay route and its
  credential; nothing else depends on SES.

## Order

1. Install the SES provider and activate the kinds (#6184).
2. Declare the identity and MAIL FROM domain (devantler-tech/aws#78).
3. Create the send-only SMTP identity and store its credential in OpenBao.
4. Publish the DNS records through external-dns once the identity's DKIM
   tokens exist.
5. Request production access.
6. Add Stalwart's relay route. Its network policy now denies all egress, and a
   deny overrides any allow, so this step replaces the deny with egress to DNS
   and to the SES SMTP endpoint on port 587 only. That ends the server's
   preparation-only network contract. It takes two revisions, because
   production runs only the signed bootstrap image published from `main`:
   1. The bootstrap configures the route, from two private inputs, the SMTP
      username and password. Every remote recipient goes to one relay route
      with STARTTLS required and the certificate checked. The route and the
      TLS strategy are named explicitly: the server falls back to direct MX
      delivery for an unknown route name, and to optional TLS for an unknown
      strategy. The password is stored as a value rather than a file path,
      because the server silently drops authentication when a secret file is
      missing or empty. Missing or malformed relay inputs stop the bootstrap,
      so serving stays stopped.
   2. Production adopts that image, supplies both inputs from the OpenBao key,
      and replaces the egress deny. The image was built from `main` after the
      #5387 sign-in and recovery preparation, which production had not run.
      Under the 0.16.27 schema that production selects, its plan equals the
      previous image's plus the three relay operations, so those preparations
      change nothing until a 1.x schema is selected.
7. Send real mail to external mailboxes. Check that SPF, DKIM and DMARC pass,
   and that replies thread against the sender's Sent copy despite SES's
   Message-ID rewrite. If threading fails, report it before switching relay.

## The business site's sender

The business site sends its own automated mail, such as sign-in codes and
invitations, straight through SES rather than through company Email
(#5400). It needs no mailbox, so it does not wait on the Email server's
sign-in, recovery or public submission work, and it cannot reach any mailbox.

- **A second send-only credential.** A separate IAM user may only
  `ses:SendRawEmail` on the same domain identity, with the sender equal to
  `no-reply@devantler.tech`. Its access key, policy and attachment are
  platform-owned like the relay's, and no policy includes Delete.
- **Custody.** The protected **Seed Website Mail Credential** workflow
  seeds the key ID and derived SMTP password together in one OpenBao record.
  Run it on `main` with confirmation `seed-business-site-smtp` after recovering
  OpenBao and the site's IAM identity, or when provisioning the identity for
  the first time. OpenBao preserves existing and restored records. The
  business site reads that record through its dedicated role,
  which otherwise reads only its public disclosure and its portal billing
  keys (platform#6337).
- **Use.** Since #8072 the site sends through the SES API with a
  [short-lived identity of its own](../../k8s/providers/hetzner/apps/business-site-ses/README.md),
  still from `no-reply@devantler.tech`. The send-only credential and the egress to
  `email-smtp.eu-central-1.amazonaws.com` on port 587 stay for switching back.
- **Stopping the site's mail.** In the `business-site-ses` role, change the
  policy's `Effect` from `Allow` to `Deny`, and update its test and its line in
  `approved-surface.txt` in the same change. Do not delete the `inlinePolicy`
  block: Crossplane then stops managing the policy, and AWS keeps it. The change
  also covers sessions already issued, within a few minutes. Confirm it in AWS,
  because a synced status alone does not prove it. When it cannot wait for a
  deploy, the maintainer attaches `AWSDenyAll` to the role in AWS. The rotation
  and revocation steps below cover only the credential kept for switching back,
  and do not stop the site.
- **Sender verification.** Run **Seed Website Mail Credential** on `main`
  with confirmation `verify-business-site-smtp` to check the stored pair
  through the SES success simulator. The workflow sends one synthetic message
  and leaves the OpenBao record unchanged. Verify the website's delivery to a
  real inbox through the website separately.
- **Rotation.** Declare and verify a new access key while the previous key still
  works. A maintainer updates the OpenBao record with both new values in a
  version-checked write. Verify that the site sends with the new key before
  retiring the previous key. Restore the previous record version to roll back.
  Add Delete to the old key's policies before removing its declaration.
- **Revocation.** No policy includes Delete, so removing a manifest leaves the
  AWS object in place and the credential still sends. To stop sending, first
  add Delete to the attachment's management policies and let it reconcile,
  then remove the attachment and check in AWS that the user has no policy
  attached.

While the account is in the SES sandbox, this sender too reaches only verified
recipients.

## Alternatives

- **Direct delivery:** needs a dedicated address, reverse DNS and egress
  routing for one server. Superseded by the maintainer on 2026-11-13.
- **SMTP2GO Free:** 1,000 messages a month, hosted in the EU, and its terms
  allow this use. It is the fallback if SES fails the test in step 7.
- **Scaleway TEM, Cloudflare Email Service:** transactional-only terms.
- **SES in `eu-north-1`:** the provider would publish an SMTP password for the
  wrong region, so it would need a separate derivation step.

## Consequences

The account starts in the SES sandbox, so real delivery waits on production
access. If the active key is lost or revoked, issue a replacement and
explicitly promote the complete pair with a version-checked write to OpenBao.
Reconcile the Email server configuration from that record and verify outbound
delivery through the serving relay. During a planned rollover, keep the
previous key valid until that verification passes. Relayed mail and its
metadata are processed by SES in the EU.

## Sources

- [SES pricing](https://aws.amazon.com/ses/pricing/)
- [Requesting production access](https://docs.aws.amazon.com/ses/latest/dg/request-production-access.html)
- [DMARC with SES](https://docs.aws.amazon.com/ses/latest/dg/send-email-authentication-dmarc.html)
- [Header fields SES changes](https://docs.aws.amazon.com/ses/latest/dg/header-fields.html)

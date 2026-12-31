# Connect your domain to your website

Keep your domain where you bought it. We send you the website address to enter.
You never need to give us a password or access to your account.

**Before you change anything**, save a copy of the current DNS settings. If your mail
uses the domain itself as its mail server, or you are unsure, ask your mail provider
to check first. Changing the website address can affect mail in that setup.

Open the DNS settings at your provider. Replace the old website records for these two
names. Use your own domain in place of `bakery.example`.

| Name | Type | What to enter |
| --- | --- | --- |
| `@` (some providers use a blank field) | A | The IPv4 address we send you |
| `www` | CNAME | Your domain alone, for example `bakery.example` |

If we also send an IPv6 address, add it as an AAAA record at `@`. Remove any old
website AAAA record there. Keep just the CNAME at `www`. If your provider offers
a proxy, choose **DNS only**. Leave forwarding off.

**Leave mail and everything else alone.** Keep the nameservers, MX and TXT records,
including SPF, DKIM and DMARC, and any mail or calendar names. If another record at
`www` is used for something else, ask us before removing it.

Save the changes. They can take a few hours to reach everyone. We set up and renew
the security certificate automatically. Open `https://bakery.example` and
`https://www.bakery.example` with your own domain. Both should show your site
without a security warning. If either fails, tell us which address and what you see.

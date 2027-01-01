# Knyt dit domæne til din hjemmeside

Behold domænet hos den udbyder, hvor du købte det. Vi sender dig den adresse, du
skal bruge. Du skal hverken give os adgang til din konto eller sende os en adgangskode.

**Inden du går i gang**, så gem en kopi af dine nuværende DNS-indstillinger. Hvis
dit domæne også er adressen på din mailserver, kan en ændring påvirke din mail.
Spørg din mailudbyder først, hvis du er i tvivl.

Åbn DNS-indstillingerne hos din udbyder. Erstat de gamle oplysninger om hjemmesiden
for de to navne nedenfor. Brug dit eget domæne i stedet for `bakery.example`.

| Navn | Type | Det skal du skrive |
| --- | --- | --- |
| `@` (hos nogle udbydere skal feltet stå tomt) | A | Den IPv4-adresse, vi sender dig |
| `www` | CNAME | Dit domæne alene, fx `bakery.example` |

Sender vi også en IPv6-adresse, skal du tilføje den som en AAAA-post ved `@`.
Fjern en eventuel gammel AAAA-post for hjemmesiden der. Ved `www` skal kun CNAME-posten
stå. Hvis du kan vælge en proxy, så vælg **Kun DNS** eller **DNS only**.
Slå ikke viderestilling til.

**Lad mail og alt andet være.** Behold navneservere, MX- og TXT-poster, herunder SPF,
DKIM og DMARC, og alle navne til mail og kalender. Bruges en anden post ved `www`
til noget andet, så spørg os, før du fjerner den.

Gem ændringerne. Der kan gå nogle timer, før alle kan se dem. Vi sørger automatisk
for sikkerhedscertifikatet og fornyer det. Åbn både `https://bakery.example` og
`https://www.bakery.example` med dit eget domæne. Begge skal vise din hjemmeside
uden en sikkerhedsadvarsel. Hvis det ikke virker, så fortæl os hvilken adresse du
prøvede, og hvad du så.

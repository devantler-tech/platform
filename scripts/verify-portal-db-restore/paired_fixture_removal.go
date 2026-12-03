package main

import (
	"fmt"
	"os"
	"time"
)

type pairedFixtureRemovalInput struct {
	Import  pairedFixtureImportReceipt `json:"import"`
	Replay  pairedReplayProof          `json:"replay"`
	Receipt string                     `json:"receipt"`
}

func (k client) verifyPairedFixtureRemoval(run string, input pairedFixtureRemovalInput, archives *os.Root) error {
	imported, proof := input.Import, input.Replay
	if !imported.Imported || imported.Source.Run != run || imported.Binding != proof.Binding ||
		imported.Source.Image != proof.Image || !proof.valid(run) || !pairedReplaySHA256.MatchString(input.Receipt) {
		return refusal{"fixture-removal-binding"}
	}
	users, err := readPairedFixtureArchiveUsers(archives, imported.Source)
	if err != nil {
		return err
	}
	receipt, err := k.verifyPairedReplay(run, proof)
	if err != nil || receipt != input.Receipt {
		return refusal{"fixture-removal-replay"}
	}
	if !k.readPairedFixturePortal(proof.Binding, pairedFixtureRemovalSQLForUsers(users)) {
		return refusal{"fixture-removal-portal-readback"}
	}
	current, err := k.verifyPairedReplay(run, proof)
	if err != nil || current != receipt {
		return refusal{"fixture-removal-replay-after-readback"}
	}
	return nil
}

func pairedFixtureRemovalSQLForUsers(users pairedFixtureUsers) string {
	issuer := "https://" + pairedFixtureHost(pairedFixtureDexServiceName, users.Run)
	deleted, control := users.Users[0], users.Users[1]
	return fmt.Sprintf(pairedFixtureRemovalSQL, issuer, deleted.Subject, control.Subject,
		users.Organization, deleted.Created.UTC().Format(time.RFC3339Nano))
}

// A registered journal with no confirmations can produce a valid replay
// receipt. Read the actual consequence for the two archived fixture subjects.
const pairedFixtureRemovalSQL = `BEGIN READ ONLY;
SET LOCAL statement_timeout = '5s';
SELECT current_database() = 'portal' AND current_user = 'portal_runtime' AND
       (SELECT array_agg(id ORDER BY id) FROM public.portal_workspaces) =
         ARRAY['fictional-private', 'fictional-shared'] AND
       (SELECT count(*) FROM public.portal_memberships) = 1 AND
       EXISTS (SELECT FROM public.portal_memberships
         WHERE issuer = '%[1]s' AND subject = '%[3]s' AND role = 'client'
           AND client_id = 'fictional-shared' AND NOT revoked) AND
       NOT EXISTS (SELECT FROM public.portal_invitations
         WHERE issuer = '%[1]s' AND subject = '%[2]s' AND NOT revoked) AND
       (SELECT count(*) FROM public.portal_customer_deletions) = 1 AND
       EXISTS (SELECT FROM public.portal_customer_deletions
         WHERE issuer = '%[1]s' AND subject = '%[2]s' AND provider_organization = '%[4]s'
           AND provider_created_at = '%[5]s' AND confirmed_at IS NOT NULL);
COMMIT;
`

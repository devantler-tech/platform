package main

import (
	"fmt"
	"io"
)

type pairedFixturePortalPlan struct {
	Database  string `json:"database"`
	Issuer    string `json:"issuer"`
	SeedSQL   string `json:"seedSql"`
	VerifySQL string `json:"verifySql"`
}

const pairedFixtureDexServiceName = "dex-restore"

func planPairedFixturePortal(run string, input io.Reader) (pairedFixturePortalPlan, error) {
	authority, err := readPairedFixtureUsers(run, input)
	if err != nil {
		return pairedFixturePortalPlan{}, err
	}
	return pairedFixturePortalPlanForUsers(authority), nil
}

func pairedFixturePortalPlanForUsers(authority pairedFixtureUsers) pairedFixturePortalPlan {
	// IDs and subjects are now restricted to decimal and canonical base64url.
	deletion, control := authority.Users[0], authority.Users[1]
	database := "portal_restore_fixture_" + authority.Run
	issuer := "https://" + pairedFixtureHost(pairedFixtureDexServiceName, authority.Run)
	return pairedFixturePortalPlan{
		Database:  database,
		Issuer:    issuer,
		SeedSQL:   fmt.Sprintf(pairedFixturePortalSeedSQL, database, databaseOwner, issuer, deletion.Subject, control.Subject),
		VerifySQL: fmt.Sprintf(pairedFixturePortalVerifySQL, issuer, deletion.Subject, control.Subject),
	}
}

func readPairedFixtureUsers(run string, input io.Reader) (pairedFixtureUsers, error) {
	var authority pairedFixtureUsers
	if !digits.MatchString(run) || !readPairedRestoreInput(input, &authority) ||
		authority.Run != run || authority.Issuer != "https://"+pairedFixtureHost(pairedIdentityServiceName, run) ||
		!digits.MatchString(authority.Organization) || len(authority.Users) != 2 {
		return pairedFixtureUsers{}, errRefused
	}
	for _, user := range authority.Users {
		if !digits.MatchString(user.ID) || user.Created.IsZero() || user.Subject != pairedFixtureSubject(user.ID) {
			return pairedFixtureUsers{}, errRefused
		}
	}
	if authority.Users[0].ID == authority.Users[1].ID {
		return pairedFixtureUsers{}, errRefused
	}
	return authority, nil
}

// Fixed database and role checks run before locks or writes. The tested
// migration owns the tables. DELETE, grants and migrations do not belong here.
const pairedFixturePortalSeedSQL = `BEGIN;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '5s';
DO $fixture$
BEGIN
  IF current_database() <> '%[1]s' OR session_user <> '%[2]s' OR current_user <> session_user THEN
    RAISE EXCEPTION 'fixture database or role does not match';
  END IF;
END
$fixture$;
LOCK TABLE public.portal_workspaces, public.portal_workspace_settings,
  public.portal_memberships, public.portal_invitations IN ACCESS EXCLUSIVE MODE;
DO $fixture$
BEGIN
  IF EXISTS (SELECT FROM public.portal_workspaces) OR EXISTS (SELECT FROM public.portal_workspace_settings)
     OR EXISTS (SELECT FROM public.portal_memberships) OR EXISTS (SELECT FROM public.portal_invitations) THEN
    RAISE EXCEPTION 'fixture portal is not empty';
  END IF;
END
$fixture$;
INSERT INTO public.portal_workspaces (id) VALUES ('fictional-private'), ('fictional-shared');
INSERT INTO public.portal_workspace_settings (workspace_id, display_name) VALUES
  ('fictional-private', 'Fictional Private'), ('fictional-shared', 'Fictional Shared');
INSERT INTO public.portal_memberships (issuer, subject, client_id, role) VALUES
  ('%[3]s', '%[4]s', 'fictional-private', 'client'),
  ('%[3]s', '%[4]s', 'fictional-shared', 'client'),
  ('%[3]s', '%[5]s', 'fictional-shared', 'client');
COMMIT;
`

const pairedFixturePortalVerifySQL = `BEGIN READ ONLY;
SELECT (SELECT array_agg(id ORDER BY id) FROM public.portal_workspaces) =
         ARRAY['fictional-private', 'fictional-shared'] AND
       (SELECT count(*) FROM public.portal_memberships) = 3 AND
       (SELECT array_agg(client_id ORDER BY client_id) FROM public.portal_memberships
         WHERE issuer = '%[1]s' AND subject = '%[2]s' AND role = 'client' AND NOT revoked) =
         ARRAY['fictional-private', 'fictional-shared'] AND
       (SELECT array_agg(client_id ORDER BY client_id) FROM public.portal_memberships
         WHERE issuer = '%[1]s' AND subject = '%[3]s' AND role = 'client' AND NOT revoked) =
         ARRAY['fictional-shared'];
COMMIT;
`

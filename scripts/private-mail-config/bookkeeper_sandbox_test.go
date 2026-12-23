package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"reflect"
	"testing"
)

func TestBookkeeperSandboxMailboxPlan(t *testing.T) {
	v := fixture()
	v.RuntimeVersion = "1.2.1"
	baseline, err := render(v)
	if err != nil || bytes.Contains(baseline, []byte(bookkeeperSandboxName)) {
		t.Fatal("the sandbox mailbox must be opt-in")
	}

	f := flag.NewFlagSet("fixture", flag.ContinueOnError)
	var names deploymentNames
	names.register(f)
	if err := f.Parse([]string{"--bookkeeper-sandbox-mailbox"}); err != nil {
		t.Fatal(err)
	}
	names.apply(&v)
	want := map[string]any{
		"@type": "User", "name": bookkeeperSandboxName, "domainId": "#domain",
		"description": bookkeeperSandboxDescription, "roles": map[string]any{"@type": "User"},
		"permissions": map[string]any{
			"@type": "Replace",
			"enabledPermissions": map[string]any{
				"authenticate": true, "jmapMailboxGet": true, "jmapEmailQuery": true,
				"jmapEmailGet": true, "jmapBlobGet": true, "jmapEmailUpdate": true,
			},
			"disabledPermissions": map[string]any{"emailReceive": true},
		},
	}
	for _, id := range []string{"", "sandbox-id"} {
		v.accountIDs = map[string]string{bookkeeperSandboxName: id}
		raw, err := render(v)
		if err != nil {
			t.Fatal(err)
		}
		ops, err := planOperations(raw)
		if err != nil {
			t.Fatal(err)
		}
		var mailbox map[string]any
		for _, op := range ops {
			if op.Object != "Account" {
				continue
			}
			if id == "" && op.Type == "create" {
				mailbox, _ = op.Value["bookkeeperSandbox"].(map[string]any)
			}
			if id != "" && op.Type == "update" && op.ID == id {
				mailbox = op.Value
			}
		}
		if !reflect.DeepEqual(mailbox, want) {
			t.Fatal("the plan did not declare exactly the synthetic mailbox and its collector permissions")
		}
	}

	collision := v
	collision.MaintainerAliases = []string{bookkeeperSandboxName}
	if _, err := render(collision); err == nil {
		t.Fatal("an existing alias could take the dedicated sandbox name")
	}
	v.RuntimeVersion = "0.16.27"
	if _, err := render(v); err == nil {
		t.Fatal("an older runtime accepted the unaudited sandbox mailbox")
	}
}

func TestBookkeeperSandboxMailboxInventoryOwnership(t *testing.T) {
	v := fixture()
	v.RuntimeVersion = "1.2.1"
	v.bookkeeperSandboxMailbox = true
	owned := receivingOwner("sandbox-id", bookkeeperSandboxName, map[string]any{})
	owned["description"] = bookkeeperSandboxDescription

	for _, tc := range []struct {
		name                 string
		accounts             []map[string]any
		lists                []map[string]any
		wantAccount          bool
		wantBindRefusal      bool
		wantRecipientRefusal bool
	}{
		{name: "declared identity", accounts: []map[string]any{owned}, wantAccount: true},
		{
			name:            "unrelated identity",
			accounts:        []map[string]any{receivingOwner("other-id", bookkeeperSandboxName, map[string]any{})},
			wantBindRefusal: true,
		},
		{
			name: "existing alias",
			accounts: []map[string]any{
				receivingOwner("other-id", "other", map[string]any{
					"0": map[string]any{"name": bookkeeperSandboxName, "domainId": "domain", "enable": true, "description": nil},
				}),
			},
			wantBindRefusal: true, wantRecipientRefusal: true,
		},
		{
			name:                 "existing mailing list",
			lists:                []map[string]any{receivingOwner("list-id", bookkeeperSandboxName, map[string]any{})},
			wantRecipientRefusal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(receivingInventory(tc.accounts, tc.lists))
			if err != nil {
				t.Fatal(err)
			}
			ids, _, bindErr := managedAccountIDs(raw, v)
			recipientErr := validateRecipientOwnership(raw, v)
			if (bindErr != nil) != tc.wantBindRefusal || (recipientErr != nil) != tc.wantRecipientRefusal {
				t.Fatalf("unexpected account bind or recipient verdict: %v, %v", bindErr, recipientErr)
			}
			if tc.wantAccount && ids[bookkeeperSandboxName] != "sandbox-id" {
				t.Fatal("the declared sandbox account was not recognized")
			}
		})
	}
}

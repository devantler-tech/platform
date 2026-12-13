package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"reflect"
	"testing"
)

func TestPortalBookingAccountPlan(t *testing.T) {
	const name = "portal-booking"
	v := fixture()
	v.RuntimeVersion = "1.2.1"
	baseline, err := render(v)
	if err != nil || bytes.Contains(baseline, []byte(name)) {
		t.Fatal("the current mail deployment unexpectedly gained a booking account")
	}
	f := flag.NewFlagSet("fixture", flag.ContinueOnError)
	var names deploymentNames
	names.register(f)
	if err := f.Parse([]string{"--portal-booking-account"}); err != nil {
		t.Fatal(err)
	}
	names.apply(&v)
	for _, id := range []string{"", "bookings"} {
		v.accountIDs = map[string]string{name: id}
		raw, err := render(v)
		if err != nil {
			t.Fatal(err)
		}
		ops, err := planOperations(raw)
		if err != nil {
			t.Fatal(err)
		}
		var booking map[string]any
		for _, op := range ops {
			if op.Object != "Account" {
				continue
			}
			if id == "" && op.Type == "create" {
				booking, _ = op.Value["portalBooking"].(map[string]any)
			}
			if id != "" && op.Type == "update" && op.ID == id {
				booking = op.Value
			}
		}
		if booking["name"] != name || booking["@type"] != "User" || booking["domainId"] != "#domain" {
			t.Fatal("the plan did not bind the booking service to the managed domain")
		}
		if _, ok := booking["credentials"]; ok {
			t.Fatal("the plan replaced separately enrolled booking credentials")
		}
		want := map[string]any{
			"@type": "Replace",
			"enabledPermissions": map[string]any{
				"authenticate": true, "jmapPrincipalGetAvailability": true,
				"davCalPropFind": true, "davCalGet": true, "davCalPut": true, "davCalDelete": true,
			},
		}
		if !reflect.DeepEqual(booking["permissions"], want) {
			t.Fatal("the booking account did not have exactly the declared calendar permissions")
		}
	}
	collision := v
	collision.AgentAliases = []string{name}
	if _, err := render(collision); err == nil {
		t.Fatal("an existing alias could take the dedicated booking name")
	}
	v.RuntimeVersion = "0.16.27"
	if _, err := render(v); err == nil {
		t.Fatal("an older runtime accepted the unaudited booking account")
	}
}

func TestPortalBookingAccountInventoryOwnership(t *testing.T) {
	v := fixture()
	v.RuntimeVersion = "1.2.1"
	v.portalBookingAccount = true
	for _, tc := range []struct {
		name        string
		description string
		aliases     map[string]any
		wantOwned   bool
	}{
		{name: "owned", description: portalBookingDescription, aliases: map[string]any{}, wantOwned: true},
		{name: "unrelated identity", aliases: map[string]any{}},
		{name: "unexpected alias", description: portalBookingDescription, aliases: map[string]any{
			"0": map[string]any{"name": "private-inbox", "domainId": "domain", "enable": true, "description": nil},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			booking := receivingOwner("booking-id", portalBookingName, tc.aliases)
			booking["description"] = tc.description
			raw, err := json.Marshal(receivingInventory([]map[string]any{booking}, nil))
			if err != nil {
				t.Fatal(err)
			}
			ids, _, err := managedAccountIDs(raw, v)
			if tc.wantOwned {
				if err != nil || ids[portalBookingName] != "booking-id" {
					t.Fatal("the declared service was not recognized")
				}
			} else if err == nil {
				t.Fatal("an existing account could be adopted without matching the declaration")
			}
		})
	}
}

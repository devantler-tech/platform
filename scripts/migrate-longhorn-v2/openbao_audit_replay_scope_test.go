package main

import "testing"

func TestOpenBaoAuditReplayScopeBlocksPriorAllocations(t *testing.T) {
	const old = "openbao-audit-restore-12345678901"
	for _, tt := range []struct {
		name     string
		group    int
		resource object
		want     bool
	}{
		{name: "clean", want: true},
		{name: "active namespace", group: 0, resource: object{"metadata": object{"name": old}}},
		{name: "released retained disk", group: 1, resource: object{"spec": object{"claimRef": object{"namespace": old}}}},
		{name: "active restore", group: 2, resource: object{"spec": object{"namespaceMapping": object{"openbao": old}}, "status": object{"phase": "InProgress"}}},
		{name: "completed restore metadata", group: 2, resource: object{"spec": object{"namespaceMapping": object{"openbao": old}}, "status": object{"phase": "Completed"}}, want: true},
		{name: "active transfer", group: 3, resource: object{"spec": object{"pod": object{"namespace": old}}, "status": object{"phase": "InProgress"}}},
		{name: "unrelated transfer", group: 3, resource: object{"spec": object{"pod": object{"namespace": "other"}}, "status": object{"phase": "InProgress"}}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inventory := [4][]object{}
			if tt.resource != nil {
				inventory[tt.group] = []object{tt.resource}
			}
			if got := openBaoAuditReplayScopeClear(inventory[0], inventory[1], inventory[2], inventory[3]); got != tt.want {
				t.Fatalf("unexpected replay scope admission: %t", got)
			}
		})
	}
}

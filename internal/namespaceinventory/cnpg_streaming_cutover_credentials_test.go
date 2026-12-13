package namespaceinventory

import (
	"net/netip"
	"strings"
	"testing"
)

func TestCNPGV1NameRecoveryAdmissionIsBoundToItsPausedReplacement(t *testing.T) {
	const operation = "recover-cnpg-v1-standby-name"
	const journalUID = "b286e4f7-51db-4bc1-aa4d-000000000001"
	const joinUID = "b286e4f7-51db-4bc1-aa4d-000000000002"
	for _, test := range []struct {
		name, database, target, original, originalInput string
		want                                            bool
	}{
		{name: "Substrate", database: "substrate-db", target: "substrate-db-2", original: "89", originalInput: "89", want: true},
		{name: "kagent", database: "kagent-db", target: "kagent-db-2", original: "89", originalInput: "89", want: true},
		{name: "wrong journal", database: "substrate-db", target: "substrate-db-2", original: "88", originalInput: "89"},
		{name: "other database", database: "substrate-db", target: "kagent-db-2", original: "89", originalInput: "89"},
		{name: "unsupported database", database: "umami-db", target: "umami-db-2", original: "89", originalInput: "89"},
		{name: "current invocation", database: "substrate-db", target: "substrate-db-2", original: "1234", originalInput: "1234"},
		{name: "no prior run", database: "substrate-db", target: "substrate-db-2", originalInput: "89"},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := nativeSeedAdmissionDispatch()
			env["LONGHORN_V2_OPERATION"] = operation
			env["LONGHORN_V2_DATABASE"] = test.database
			env["LONGHORN_V2_CONFIRM"] = strings.Join([]string{operation, test.target, test.originalInput, strings.Repeat("1", 40), journalUID,
				"90", strings.Repeat("2", 40), joinUID}, ":")
			client, endpoint, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] }, netip.MustParseAddr("203.0.113.10"), test.original)
			reached := err != nil && err.Error() == "fixed benchmark admission credentials and direct IPv4 peer are required"
			if client != nil || endpoint != nil || reached != test.want {
				t.Fatalf("reached the credential boundary = %t, want %t: %v", reached, test.want, err)
			}
		})
	}
}

func TestCNPGV1NameRecoveryAdmissionUsesOnlyTheSelectedNamespace(t *testing.T) {
	for _, test := range []struct {
		scope     directCreateScope
		namespace string
		other     string
	}{
		{"ate-system", "ate-system", "kagent"},
		{"kagent", "kagent", "ate-system"},
	} {
		t.Run(test.namespace, func(t *testing.T) {
			for _, resource := range []string{"pods", "persistentvolumeclaims"} {
				if !test.scope.permits("/api/v1/namespaces/"+test.namespace+"/"+resource) ||
					test.scope.permits("/api/v1/namespaces/"+test.other+"/"+resource) {
					t.Errorf("incorrect %s namespace scope", resource)
				}
			}
			if !test.scope.permits("/apis/batch/v1/namespaces/"+test.namespace+"/jobs") ||
				test.scope.permits("/apis/batch/v1/namespaces/"+test.other+"/jobs") ||
				test.scope.permits("/api/v1/persistentvolumes") ||
				test.scope.permits("/api/v1/namespaces/"+test.namespace+"/secrets") {
				t.Fatal("the admission scope did not isolate the standby recovery probes")
			}
		})
	}
}

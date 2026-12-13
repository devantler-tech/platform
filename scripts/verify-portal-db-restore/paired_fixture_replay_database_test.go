package main

import (
	"encoding/base64"
	"net/url"
	"testing"
)

func TestFixtureReplayUsesItsExactDatabaseAndPublicAuthority(t *testing.T) {
	for _, fault := range []string{"", "short name only", "foreign CA", "invalid CA", "private key in CA projection", "elevated role", "stale database"} {
		t.Run(fault, func(t *testing.T) {
			f := newPairedReplayEvidenceFixture(t)
			binding := f.proof.Binding
			host := "portal-restore-rw." + fixturePairedNamespace + ".svc.cluster.local"
			expectedCA, password := addFixtureReplayDatabaseTestInputs(t, f)
			cluster := f.resources[portalKey]
			certificates := cluster["status"].(object)["certificates"].(object)
			ca := f.resources["secrets/portal-restore-ca"]
			switch fault {
			case "short name only":
				certificates["serverAltDNSNames"] = []any{"portal-restore-rw"}
			case "foreign CA":
				value(ca, "metadata", "ownerReferences").([]any)[0].(object)["uid"] = brokerTestUID(99)
			case "invalid CA":
				ca["data"].(object)["ca.crt"] = base64.StdEncoding.EncodeToString([]byte("not a certificate"))
			case "private key in CA projection":
				ca["data"].(object)["ca.crt"] = base64.StdEncoding.EncodeToString([]byte(expectedCA +
					"-----BEGIN PRIVATE KEY-----\nZmljdGlvbmFs\n-----END PRIVATE KEY-----\n"))
			case "elevated role":
				f.resources["secrets/"+pairedFixtureRuntimeSecret]["data"].(object)["username"] = "cG9ydGFsX21pZ3JhdG9y"
			case "stale database":
				cluster["metadata"].(object)["generation"] = binding.Portal.Generation + 1
			}
			database, err := f.client.fixtureReplayDatabase(binding)
			if (err == nil) != (fault == "") {
				t.Fatalf("unexpected database qualification: %v", err)
			}
			if fault != "" {
				return
			}
			connection, err := url.Parse(database.connection)
			if err != nil {
				t.Fatal("invalid replay connection")
			}
			gotPassword, set := connection.User.Password()
			query := connection.Query()
			if connection.Scheme != "postgres" || connection.Host != host+":5432" || connection.Path != "/portal" ||
				connection.User.Username() != "portal_runtime" || !set || gotPassword != password || len(query) != 2 ||
				query.Get("sslmode") != "verify-full" || query.Get("sslrootcert") != "/run/customer-removal/database-ca.crt" ||
				database.ca != expectedCA {
				t.Fatal("the replay projection changed the database, runtime principal, or generated trust")
			}
		})
	}
}

func addFixtureReplayDatabaseTestInputs(t *testing.T, f *pairedReplayEvidenceFixture) (string, string) {
	t.Helper()
	binding := f.proof.Binding
	host := "portal-restore-rw." + fixturePairedNamespace + ".svc.cluster.local"
	cluster := f.resources[portalKey]
	cluster["status"].(object)["certificates"] = object{
		"serverCASecret": "portal-restore-ca", "serverAltDNSNames": []any{"portal-restore-rw", host},
	}
	cluster["spec"] = object{"managed": object{"roles": []any{object{
		"name": "portal_runtime", "ensure": "present", "login": true, "inherit": false,
		"passwordSecret": object{"name": pairedFixtureRuntimeSecret},
	}}}}
	ca, _, servingKey, err := generateFixtureServingTLS(host, "Fictional CNPG root")
	if err != nil {
		t.Fatal(err)
	}
	f.resources["secrets/portal-restore-ca"] = object{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": object{"namespace": fixturePairedNamespace, "name": "portal-restore-ca", "uid": brokerTestUID(42),
			"resourceVersion": "200", "ownerReferences": []any{object{"apiVersion": "postgresql.cnpg.io/v1",
				"kind": "Cluster", "name": "portal-restore", "uid": binding.Portal.UID, "controller": true}}},
		"data": object{
			"ca.crt": base64.StdEncoding.EncodeToString([]byte(ca)),
			"ca.key": base64.StdEncoding.EncodeToString([]byte(servingKey)),
		},
	}
	const password = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	source := pairedFixtureSecret(binding, fixturePairedNamespace, pairedFixtureRuntimeSecret,
		"kubernetes.io/basic-auth", map[string]string{"username": "portal_runtime", "password": password})
	source["metadata"].(object)["uid"] = brokerTestUID(41)
	source["metadata"].(object)["labels"].(object)["cnpg.io/reload"] = "true"
	f.resources["secrets/"+pairedFixtureRuntimeSecret] = source
	return ca, password
}

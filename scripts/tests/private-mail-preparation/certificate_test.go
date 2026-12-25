package preparation_test

import (
	"strings"
	"testing"
)

// The server reads its certificate only when it starts, so a renewal must restart
// it. Only the certificate may: any other secret it mounts takes effect at a
// restart that is announced first.
func TestRenewedCertificateRestartsTheServer(t *testing.T) {
	for _, path := range []string{"k8s/bases/infrastructure/stalwart/administration", productionInfrastructure} {
		t.Run(path, func(t *testing.T) {
			objects := render(t, path)
			written := mapping(t, object(t, objects, "Certificate", "private-mail")["spec"])["secretName"]
			sts := object(t, objects, "StatefulSet", "private-mail")
			template := mapping(t, mapping(t, sts["spec"])["template"])

			reloads := map[string]any{}
			for _, metadata := range []any{sts["metadata"], template["metadata"]} {
				annotations, _ := mapping(t, metadata)["annotations"].(map[string]any)
				for name, value := range annotations {
					if strings.Contains(name, "reloader.stakater.com") {
						reloads[name] = value
					}
				}
			}
			if len(reloads) != 1 || written == "" || reloads["secret.reloader.stakater.com/reload"] != written {
				t.Fatalf("a renewed %v, and nothing else, must restart the server: %v", written, reloads)
			}

			mounted := false
			for _, value := range sequence(t, mapping(t, template["spec"])["volumes"]) {
				volume := mapping(t, value)
				secret, _ := volume["secret"].(map[string]any)
				mounted = mounted || volume["name"] == "tls" && secret["secretName"] == written
			}
			if !mounted {
				t.Fatalf("the server must mount the certificate that restarts it, %v", written)
			}
		})
	}
}

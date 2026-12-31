// Compiled inside Substrate v1.1.0 by test-client-work-egress.sh.
package dns

import (
	"encoding/json"
	"os"
	"testing"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/internal/egresspolicy"
	"go.ate.dev/substrate/internal/proto/ateletpb"
)

func TestClientWorkEgress(t *testing.T) {
	// No origins on the standalone guest. Trusted services mediate all effects.
	var grants []json.RawMessage
	if err := json.NewDecoder(os.Stdin).Decode(&grants); err != nil || grants == nil || len(grants) != 0 {
		t.Fatal("expected the rendered empty grant list")
	}
	for _, authority := range []string{
		"kubernetes.default.svc:443", "kubernetes.default.svc.cluster.local:443", "10.96.0.1:443",
		"10.0.0.2:10250", "172.16.0.2:80", "192.168.1.1:443", "100.64.0.1:443",
		"169.254.169.254:80", "[fd00::1]:443", "[fe80::1]:80", "203.0.113.1:443",
		"cluster-reader.agentic-engineer.svc.cluster.local:8001", "kagent-controller.kagent.svc:8083",
		"agentic-engineer-lane-store.agentic-engineer.svc.cluster.local:8080",
		"github-upstream.kagent-credentials.svc.cluster.local:8082", "other.client-work.svc:8080",
		"api.github.com:443", "github.com:443", "raw.githubusercontent.com:443",
		"portal.devantler.tech:443", "registry.npmjs.org:443", "proxy.golang.org:443",
		"api.anthropic.com:443", "api.openai.com:443", "outside.example:443",
	} {
		t.Run(authority, func(t *testing.T) {
			dst, err := egresspolicy.NormalizeAuthority(authority)
			if err != nil {
				t.Fatal(err)
			}
			// Relax only this in-memory policy. In Substrate a literal IP
			// requires "*", never permitted in the real template.
			pattern := dst.Hostname
			if dst.IP.IsValid() {
				pattern = "*"
			}
			names := []string{pattern}
			ports := &ateapi.Ports{Numbers: []int32{int32(dst.Port)}}
			for _, allow := range []bool{false, true} {
				http := &ateapi.EgressPolicy{}
				dns := &ateletpb.EgressPolicy{}
				if allow {
					http.Rules = []*ateapi.EgressRule{
						{Http: &ateapi.HttpRule{Hostnames: names, Ports: ports}},
						{Https: &ateapi.HttpsRule{Hostnames: names, Ports: ports}},
					}
					dns.Rules = []*ateletpb.EgressRule{{Https: &ateletpb.EgressDestinations{Hostnames: names}}}
				}
				policy, errs := egresspolicy.Compile(http)
				if len(errs) != 0 {
					t.Fatal(errs)
				}
				for _, tls := range []bool{false, true} {
					if policy.EvaluateRequest(dst, tls).Allowed != allow {
						t.Errorf("TLS=%t expected allowed=%t", tls, allow)
					}
				}
				if dst.Hostname != "" && newEvaluator(dns).allowsHostname(dst.Hostname+".") != allow {
					t.Errorf("DNS expected allowed=%t", allow)
				}
			}
		})
	}
}

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

const oidcPodPublicEnvironment = `[{"name": "STALWART_PUBLIC_URL", "value": "https://stalwart.platform.devantler.tech"}]`

const oidcPodFixture = `{
  "metadata": {
    "name": "private-mail-0", "namespace": "private-mail",
    "uid": "11111111-1111-1111-1111-111111111111",
    "ownerReferences": [{"apiVersion": "apps/v1", "kind": "StatefulSet", "name": "private-mail", "uid": "22222222-2222-2222-2222-222222222222", "controller": true}]
  },
  "spec": {
    "nodeName": "worker-1",
    "containers": [{
      "name": "private-mail",
      "image": "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:6f39eb84735067410912a5b4871552ce24fcd8533e22f64ce1b27ebc4de8f0c8",
      "command": ["/usr/local/bin/stalwart"], "args": ["--config", "/etc/stalwart/config.json"],
      "env": ` + oidcPodPublicEnvironment + `
    }],
    "initContainers": [{"name": "configure", "args": ["--oidc-issuer=https://dex.platform.devantler.tech"]}]
  },
  "status": {"containerStatuses": [{
    "name": "private-mail", "ready": true,
    "containerID": "containerd://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "imageID": "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:6f39eb84735067410912a5b4871552ce24fcd8533e22f64ce1b27ebc4de8f0c8",
    "state": {"running": {"startedAt": "2026-12-04T22:00:00Z"}}
  }]}
}`

func TestOIDCObservationReportsServingPodNetworkFailure(t *testing.T) {
	env := map[string]string{
		"GITHUB_REPOSITORY":   "devantler-tech/platform",
		"GITHUB_EVENT_NAME":   "workflow_dispatch",
		"GITHUB_REF":          "refs/heads/main",
		"GITHUB_RUN_ATTEMPT":  "1",
		"MAIL_ACCESS_CONFIRM": "read-email-oidc-provider",
	}
	var log bytes.Buffer
	var reads, probes int
	run := func(_ context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args[3:7], " ") {
		case "get pod private-mail-0 -n":
			reads++
			return []byte(oidcPodFixture), nil
		case "exec -n private-mail private-mail-0":
			probes++
			if !strings.Contains(args[len(args)-1], "https://dex.platform.devantler.tech/.well-known/openid-configuration") {
				t.Fatal("network probe did not target the declared issuer")
			}
			return []byte(`{"oauth":"HTTP_404","openid":"TCP_TIMEOUT","ipv4":"HTTP_200","keys":"HTTP_200"}`), nil
		default:
			t.Fatalf("unexpected Kubernetes operation: %v", args[:7])
			return nil, nil
		}
	}
	code := runAccessEntry(t.Context(), func(key string) string { return env[key] }, run, nil, nil, &log)
	const want = "MAIL_OIDC_PROVIDER=UNREACHABLE oauth=HTTP_404 openid=TCP_TIMEOUT ipv4=HTTP_200 keys=HTTP_200\n"
	if code != 1 || log.String() != want || reads != 2 || probes != 1 {
		t.Fatalf("expected a bound provider failure, got %d %q with %d reads and %d probes", code, log.String(), reads, probes)
	}
}

func TestOIDCObservationBindsTheAdministrationBootstrap(t *testing.T) {
	const published = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:87ec7817e05d4f658daf0a60a77d653181fcbb1ac4c724830a3e0077fcd92cd9"
	raw := strings.ReplaceAll(oidcPodFixture, mailOIDCImage, published)
	bound, err := bindMailOIDCPod([]byte(raw))
	if err != nil || bound.ImageID != published {
		t.Fatal("the read-only probe did not bind the reviewed administration bootstrap")
	}
}

func TestOIDCObservationRejectsAnUnreviewedContainerBeforeExec(t *testing.T) {
	fixtures := map[string]string{
		"different image": strings.ReplaceAll(oidcPodFixture, "6f39eb84735067410912a5b4871552ce24fcd8533e22f64ce1b27ebc4de8f0c8",
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		"absent URL": strings.Replace(oidcPodFixture, oidcPodPublicEnvironment, `[]`, 1),
		"wrong URL":  strings.Replace(oidcPodFixture, "https://stalwart.platform.devantler.tech", "https://unreviewed.example.test", 1),
		"source reference": strings.Replace(oidcPodFixture, oidcPodPublicEnvironment,
			`[{"name":"STALWART_PUBLIC_URL","valueFrom":{"secretKeyRef":{"name":"unreviewed","key":"url"}}}]`, 1),
		"additional variable": strings.Replace(oidcPodFixture, oidcPodPublicEnvironment,
			strings.TrimSuffix(oidcPodPublicEnvironment, "]")+`,{"name":"UNREVIEWED","value":"sentinel"}]`, 1),
	}
	for name, raw := range fixtures {
		t.Run(name, func(t *testing.T) {
			run := func(_ context.Context, args ...string) ([]byte, error) {
				if args[3] != "get" {
					t.Fatalf("execution against the unreviewed container: %v", args[:7])
				}
				return []byte(raw), nil
			}
			var log bytes.Buffer
			if code := observeMailOIDC(t.Context(), run, &log); code != 3 || log.String() != "MAIL_OIDC_PROVIDER=INCONCLUSIVE stage=pod-before-probe\n" {
				t.Fatalf("unreviewed container produced %d %q", code, log.String())
			}
		})
	}
}

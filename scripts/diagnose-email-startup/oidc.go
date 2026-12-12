package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

const mailOIDCConfirm = "read-email-oidc-provider"
const mailOIDCDexHost = "dex.platform.devantler.tech"
const mailOIDCIssuer = "https://" + mailOIDCDexHost
const mailOIDCPublicURL = "https://stalwart.platform.devantler.tech"
const mailOIDCImage = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:6f39eb84735067410912a5b4871552ce24fcd8533e22f64ce1b27ebc4de8f0c8"
const mailOIDCRenameImage = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:f9993032c9be2a246e5bca4259b3ba2a9e3b09282d824429161b9622be865daf"
const mailOIDCAdministrationImage = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate@sha256:87ec7817e05d4f658daf0a60a77d653181fcbb1ac4c724830a3e0077fcd92cd9"

// Keep the target and arguments fixed. The serving container makes anonymous
// GETs with its ordinary trust store. Neither response bodies nor URLs go to
// stdout, even when the provider returns an error.
const mailOIDCProbe = `
probe() {
  local result code=0 _http dns tcp tls
  result=$(/usr/bin/curl --disable --noproxy '*' --proto '=https' --silent \
      --connect-timeout 1.5 --max-time 2 --max-filesize 32768 --output /dev/null \
      --write-out 'HTTP_%{http_code}|%{time_namelookup}|%{time_connect}|%{time_appconnect}' \
      --user-agent 'Stalwart/1.0' "$@") || code=$?
  if (( code == 0 )); then
    printf '%s' "${result%%|*}"
  elif (( code == 28 )); then
    IFS='|' read -r _http dns tcp tls <<<"$result"
    if [[ "$dns" == 0.000000 ]]; then printf DNS_TIMEOUT
    elif [[ "$tcp" == 0.000000 ]]; then printf TCP_TIMEOUT
    elif [[ "$tls" == 0.000000 ]]; then printf TLS_TIMEOUT
    else printf HTTP_TIMEOUT
    fi
  else
    printf 'CURL_%d' "$code"
  fi
}
oauth=$(probe https://dex.platform.devantler.tech/.well-known/oauth-authorization-server)
openid=$(probe https://dex.platform.devantler.tech/.well-known/openid-configuration)
ipv4=$(probe --ipv4 https://dex.platform.devantler.tech/.well-known/openid-configuration)
keys=$(probe https://dex.platform.devantler.tech/keys)
printf '{"oauth":"%s","openid":"%s","ipv4":"%s","keys":"%s"}\n' "$oauth" "$openid" "$ipv4" "$keys"
`

func bindMailOIDCPod(raw []byte) (binding, error) {
	var p struct {
		pod
		Metadata struct {
			metadata
			OwnerReferences []struct {
				APIVersion, Kind, Name, UID string
				Controller                  bool
			}
		}
	}
	invalid := errors.New("unverified mail pod identity")
	if uniqueJSON(raw) != nil || json.Unmarshal(raw, &p) != nil ||
		p.Metadata.Name != "private-mail-0" || p.Metadata.Namespace != "private-mail" ||
		!uuidPattern.MatchString(p.Metadata.UID) || !nodeName.MatchString(p.Spec.NodeName) ||
		p.Spec.ShareProcessNamespace || len(p.Metadata.OwnerReferences) != 1 {
		return binding{}, invalid
	}
	owner := p.Metadata.OwnerReferences[0]
	if owner.APIVersion != "apps/v1" || owner.Kind != "StatefulSet" || owner.Name != "private-mail" ||
		!owner.Controller || !uuidPattern.MatchString(owner.UID) {
		return binding{}, invalid
	}
	var main []container
	for _, c := range p.Spec.Containers {
		if c.Name == "private-mail" {
			main = append(main, c)
		}
	}
	if len(main) != 1 {
		return binding{}, invalid
	}
	c := main[0]
	if !slices.Contains([]string{mailOIDCImage, mailOIDCRenameImage, mailOIDCAdministrationImage}, c.Image) ||
		!slices.Equal(c.Command, []string{"/usr/local/bin/stalwart"}) ||
		!slices.Equal(c.Args, []string{"--config", "/etc/stalwart/config.json"}) ||
		len(c.Env) != 1 || len(c.EnvFrom) != 0 {
		return binding{}, invalid
	}
	var publicURL struct{ Name, Value string }
	if strictJSON(c.Env[0], &publicURL) != nil || publicURL.Name != "STALWART_PUBLIC_URL" || publicURL.Value != mailOIDCPublicURL {
		return binding{}, invalid
	}
	oidcConfigured := false
	for _, init := range p.Spec.InitContainers {
		if init.Name == "configure" && slices.Contains(init.Args, "--oidc-issuer="+mailOIDCIssuer) {
			oidcConfigured = true
		}
	}
	s, ok := statusFor(p.pod, c.Name)
	if !oidcConfigured || !ok || !s.Ready || s.State.Running == nil || s.ImageID != c.Image ||
		!strings.HasPrefix(s.ContainerID, "containerd://") ||
		!digestPattern.MatchString(strings.TrimPrefix(s.ContainerID, "containerd://")) || s.RestartCount < 0 {
		return binding{}, invalid
	}
	if _, err := time.Parse(time.RFC3339, s.State.Running.StartedAt); err != nil {
		return binding{}, invalid
	}
	return binding{UID: p.Metadata.UID, Node: p.Spec.NodeName, ContainerID: s.ContainerID,
		ImageID: s.ImageID, StartedAt: s.State.Running.StartedAt, Restarts: s.RestartCount}, nil
}

func mailOIDCClassification(value string) bool {
	switch value {
	case "DNS_TIMEOUT", "TCP_TIMEOUT", "TLS_TIMEOUT", "HTTP_TIMEOUT",
		"HTTP_000", "CURL_6", "CURL_7", "CURL_35",
		"CURL_51", "CURL_52", "CURL_55", "CURL_56", "CURL_60", "CURL_63":
		return true
	default:
		return len(value) == 8 && strings.HasPrefix(value, "HTTP_") &&
			value[5] >= '1' && value[5] <= '5' && value[6] >= '0' && value[6] <= '9' &&
			value[7] >= '0' && value[7] <= '9'
	}
}

func observeMailOIDC(ctx context.Context, run executor, out io.Writer) int {
	unknown := func(stage string) int {
		_, _ = fmt.Fprintf(out, "MAIL_OIDC_PROVIDER=INCONCLUSIVE stage=%s\n", stage)
		return 3
	}
	readPod := func() (binding, error) {
		raw, err := request(ctx, run, "get", "pod", "private-mail-0", "-n", "private-mail", "-o", "json")
		if err != nil {
			return binding{}, err
		}
		return bindMailOIDCPod(raw)
	}
	before, err := readPod()
	if err != nil {
		return unknown("pod-before-probe")
	}
	raw, err := request(ctx, run, "exec", "-n", "private-mail", "private-mail-0", "-c", "private-mail",
		"--", "/bin/bash", "--noprofile", "--norc", "-euo", "pipefail", "-c", mailOIDCProbe)
	if err != nil {
		return unknown("probe-execution")
	}
	var report struct{ OAuth, OpenID, IPv4, Keys string }
	if strictJSON(raw, &report) != nil || !mailOIDCClassification(report.OAuth) ||
		!mailOIDCClassification(report.OpenID) || !mailOIDCClassification(report.IPv4) || !mailOIDCClassification(report.Keys) {
		return unknown("probe-receipt")
	}
	after, err := readPod()
	if err != nil || before != after {
		return unknown("pod-after-probe")
	}
	verdict, code := "UNREACHABLE", 1
	if (report.OAuth == "HTTP_200" || report.OAuth == "HTTP_404") &&
		report.OpenID == "HTTP_200" && report.Keys == "HTTP_200" {
		verdict, code = "REACHABLE", 0
	}
	if _, err := fmt.Fprintf(out, "MAIL_OIDC_PROVIDER=%s oauth=%s openid=%s ipv4=%s keys=%s\n",
		verdict, report.OAuth, report.OpenID, report.IPv4, report.Keys); err != nil {
		return 3
	}
	return code
}

// runOIDCEntry checks the dispatch before reading the serving pod.
func runOIDCEntry(ctx context.Context, env func(string) string, run executor, out io.Writer) int {
	if env("GITHUB_REPOSITORY") == "devantler-tech/platform" && env("GITHUB_EVENT_NAME") == "workflow_dispatch" && env("GITHUB_REF") == "refs/heads/main" && env("GITHUB_RUN_ATTEMPT") == "1" && run != nil {
		switch env("MAIL_ACCESS_CONFIRM") {
		case mailOIDCConfirm:
			return observeMailOIDC(ctx, run, out)
		case mailOIDCEgressConfirm:
			return observeMailOIDCEgress(ctx, run, out)
		}
	}
	_, _ = io.WriteString(out, "MAIL_PROBE_STATE=INCONCLUSIVE\n")
	return 3
}

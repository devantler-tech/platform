package main

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

const oidcSYNFixture = `{"flow":{"time":"2026-12-05T02:51:09Z","node_name":"worker-1","traffic_direction":"EGRESS","verdict":"DROPPED","drop_reason_desc":"POLICY_DENIED","source":{"namespace":"private-mail","pod_name":"private-mail-0"},"IP":{"source":"10.0.0.5","destination":"203.0.113.8"},"l4":{"TCP":{"destination_port":443,"flags":{"SYN":true}}}}}`

func TestOIDCEgressCountsOnlyBoundSYNs(t *testing.T) {
	since := time.Date(2026, 12, 5, 2, 51, 8, 0, time.UTC)
	until := since.Add(2 * time.Second)
	source := netip.MustParseAddr("10.0.0.5")
	destinations := []netip.Addr{netip.MustParseAddr("203.0.113.8")}
	proxied := strings.Replace(oidcSYNFixture, `"verdict":"DROPPED","drop_reason_desc":"POLICY_DENIED"`, `"verdict":"FORWARDED","trace_observation_point":"TO_PROXY"`, 1)
	onWire := strings.Replace(proxied, "TO_PROXY", "TO_NETWORK", 1)
	explicitDeny := strings.Replace(oidcSYNFixture, "POLICY_DENIED", "POLICY_DENY", 1)
	got, err := classifyOIDCEgress([]byte(oidcSYNFixture+"\n"+explicitDeny+"\n"+proxied+"\n"+onWire), source, destinations, "worker-1", since, until)
	if err != nil || got != (oidcEgressCounts{PolicyDenied: 2, Proxy: 1, Network: 1}) {
		t.Fatalf("expected bounded counts, got %+v and %v", got, err)
	}
	for _, fixture := range []string{
		strings.Replace(oidcSYNFixture, "private-mail-0", "other-mail-0", 1),
		strings.Replace(oidcSYNFixture, "203.0.113.8", "203.0.113.9", 1),
		strings.Replace(oidcSYNFixture, "02:51:09Z", "02:51:11Z", 1),
		strings.Replace(oidcSYNFixture, `"SYN":true`, `"SYN":true,"ACK":true`, 1),
		`{"lost_events":{"num_events_lost":1}}`,
	} {
		if counts, err := classifyOIDCEgress([]byte(proxied+"\n"+fixture), source, destinations, "worker-1", since, until); err == nil || counts != (oidcEgressCounts{}) {
			t.Fatal("mismatched or incomplete flow produced a partial receipt")
		}
	}
}

func TestOIDCEgressResolverKeepsUniqueIPv4Targets(t *testing.T) {
	raw := []byte("203.0.113.8 STREAM dex.platform.devantler.tech\n203.0.113.8 DGRAM\n203.0.113.9 STREAM\n")
	want := []netip.Addr{netip.MustParseAddr("203.0.113.8"), netip.MustParseAddr("203.0.113.9")}
	if got, err := oidcResolvedIPv4(raw); err != nil || !slices.Equal(got, want) {
		t.Fatal("resolver answers did not produce the exact two IPv4 targets")
	}
	for _, raw := range []string{"", "2001:db8::8 STREAM", "127.0.0.1 STREAM", "not-an-address STREAM"} {
		if got, err := oidcResolvedIPv4([]byte(raw)); err == nil || got != nil {
			t.Fatal("an unusable resolver answer produced a target")
		}
	}
}

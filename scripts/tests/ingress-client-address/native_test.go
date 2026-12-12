package clientaddress_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type nativePins struct{ Cilium, Image string }

type headerPatch struct {
	Op, Path string
	Value    struct {
		Type                  string
		RequestHeaderModifier struct {
			Set    []struct{ Name, Value string }
			Remove []string
		} `yaml:"requestHeaderModifier"`
	}
}

func fixtureConfiguration(t *testing.T, listenerPort, backendPort int) []byte {
	return fixtureConfigurationFor(t, "../../../k8s/bases/infrastructure/stalwart/client-identity/direct/patches/trusted-client-header.yaml", listenerPort, backendPort)
}

func fixturePhysicalPeerConfiguration(t *testing.T, policyPath string, listenerPort, backendPort int, fenced bool) []byte {
	raw := fixtureConfigurationFor(t, policyPath, listenerPort, backendPort)
	if !fenced {
		return raw
	}
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	listener := config["static_resources"].(map[string]any)["listeners"].([]any)[0].(map[string]any)
	chain := listener["filter_chains"].([]any)[0].(map[string]any)
	// This field matches the physical socket peer, before trusting any source
	// claimed by the PROXY envelope. The claimed-source matcher is insufficient.
	chain["filter_chain_match"] = map[string]any{"direct_source_prefix_ranges": []any{map[string]any{"address_prefix": "127.0.0.1", "prefix_len": 32}}}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPhysicalPeerFixtureSelectsConnectionPeer(t *testing.T) {
	const policy = "../../../k8s/bases/infrastructure/stalwart/client-identity/proxy/patches/trusted-client-header.yaml"
	for _, fenced := range []bool{false, true} {
		var config map[string]any
		if err := json.Unmarshal(fixturePhysicalPeerConfiguration(t, policy, 11080, 18080, fenced), &config); err != nil {
			t.Fatal(err)
		}
		listener := config["static_resources"].(map[string]any)["listeners"].([]any)[0].(map[string]any)
		chain := listener["filter_chains"].([]any)[0].(map[string]any)
		match, present := chain["filter_chain_match"].(map[string]any)
		if !fenced {
			if present {
				t.Fatal("the unfenced negative control is no longer independent")
			}
			continue
		}
		prefixes, valid := match["direct_source_prefix_ranges"].([]any)
		if !present || !valid || len(prefixes) != 1 {
			t.Fatal("fixture does not bind the physical connection peer")
		}
		prefix := prefixes[0].(map[string]any)
		if prefix["address_prefix"] != "127.0.0.1" || prefix["prefix_len"] != float64(32) || match["source_prefix_ranges"] != nil {
			t.Fatal("fixture matches a claimed address or a wider physical range")
		}
	}
}

func fixtureConfigurationFor(t *testing.T, policyPath string, listenerPort, backendPort int) []byte {
	t.Helper()
	var data []byte
	var err error
	switch policyPath {
	case "../../../k8s/bases/infrastructure/stalwart/client-identity/direct/patches/trusted-client-header.yaml":
		data, err = os.ReadFile("../../../k8s/bases/infrastructure/stalwart/client-identity/direct/patches/trusted-client-header.yaml")
	case "../../../k8s/bases/infrastructure/stalwart/client-identity/proxy/patches/trusted-client-header.yaml":
		data, err = os.ReadFile("../../../k8s/bases/infrastructure/stalwart/client-identity/proxy/patches/trusted-client-header.yaml")
	default:
		t.Fatal("unreviewed client identity policy")
	}
	if err != nil {
		t.Fatal(err)
	}
	var patches []headerPatch
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&patches); err != nil {
		t.Fatal(err)
	}
	if len(patches) != 2 || patches[0].Op != "add" || patches[0].Path != "/spec/rules/0/filters/-" || patches[0].Value.Type != "RequestHeaderModifier" ||
		patches[1].Op != "add" || patches[1].Path != "/spec/rules/1/filters/-" || !reflect.DeepEqual(patches[0].Value, patches[1].Value) {
		t.Fatal("unsupported client identity patch")
	}
	policy := patches[0].Value.RequestHeaderModifier
	var added []any
	for _, h := range policy.Set {
		// Cilium 1.20.5 translates HTTPRoute set with this exact Envoy action.
		added = append(added, map[string]any{"header": map[string]any{"key": h.Name, "value": h.Value}, "append_action": "OVERWRITE_IF_EXISTS_OR_ADD"})
	}
	socket := func(port int) map[string]any {
		return map[string]any{"socket_address": map[string]any{"address": "127.0.0.1", "port_value": port}}
	}
	config := map[string]any{"static_resources": map[string]any{
		"listeners": []any{map[string]any{
			"name": "client-identity", "address": socket(listenerPort),
			"listener_filters": []any{map[string]any{"name": "envoy.filters.listener.proxy_protocol", "typed_config": map[string]any{"@type": "type.googleapis.com/envoy.extensions.filters.listener.proxy_protocol.v3.ProxyProtocol", "allow_requests_without_proxy_protocol": false}}},
			"filter_chains": []any{map[string]any{"filters": []any{map[string]any{
				"name": "envoy.filters.network.http_connection_manager", "typed_config": map[string]any{
					"@type":       "type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager",
					"stat_prefix": "identity", "use_remote_address": true, "skip_xff_append": false, "xff_num_trusted_hops": 0,
					"route_config": map[string]any{"name": "email", "virtual_hosts": []any{map[string]any{"name": "email", "domains": []string{"*"}, "routes": []any{map[string]any{
						"match": map[string]any{"prefix": "/"}, "route": map[string]any{"cluster": "backend"},
						"request_headers_to_add": added, "request_headers_to_remove": policy.Remove,
					}}}}},
					"http_filters": []any{map[string]any{"name": "envoy.filters.http.router", "typed_config": map[string]any{"@type": "type.googleapis.com/envoy.extensions.filters.http.router.v3.Router"}}},
				},
			}}}},
		}},
		"clusters": []any{map[string]any{"name": "backend", "connect_timeout": "1s", "type": "STATIC", "load_assignment": map[string]any{"cluster_name": "backend", "endpoints": []any{map[string]any{"lb_endpoints": []any{map[string]any{"endpoint": map[string]any{"address": socket(backendPort)}}}}}}}},
	}}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestClientIdentityFixtureUsesTheAuditedControllerRelease(t *testing.T) {
	data, err := os.ReadFile("../../../k8s/bases/infrastructure/controllers/cilium/helm-release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var release struct {
		Spec struct {
			Chart struct {
				Spec struct{ Version string }
			}
			ValuesFrom []any `yaml:"valuesFrom"`
			Values     struct {
				Envoy      struct{ Image any }
				GatewayAPI struct {
					XffNumTrustedHops *uint32 `yaml:"xffNumTrustedHops"`
				} `yaml:"gatewayAPI"`
			}
		}
	}
	if err := yaml.Unmarshal(data, &release); err != nil || release.Spec.Chart.Spec.Version != "1.20.5" {
		t.Fatal("reaudit controller header translation and Envoy pin before updating this proof")
	}
	if len(release.Spec.ValuesFrom) != 0 || release.Spec.Values.Envoy.Image != nil || (release.Spec.Values.GatewayAPI.XffNumTrustedHops != nil && *release.Spec.Values.GatewayAPI.XffNumTrustedHops != 0) {
		t.Fatal("reaudit effective image and HTTP trust settings before changing the native proof")
	}
	var configuration map[string]any
	if err := json.Unmarshal(fixtureConfiguration(t, 11080, 18080), &configuration); err != nil {
		t.Fatal(err)
	}
}

func TestNativeGatewayReplacesSpoofedClientIdentity(t *testing.T) {
	testNativeGatewayIdentity(t, "../../../k8s/bases/infrastructure/stalwart/client-identity/direct/patches/trusted-client-header.yaml", "Forwarded", false)
}

func TestNativeProxyGatewayReplacesSpoofedClientIdentity(t *testing.T) {
	testNativeGatewayIdentity(t, "../../../k8s/bases/infrastructure/stalwart/client-identity/proxy/patches/trusted-client-header.yaml", "X-Forwarded-For", false)
}

func TestNativeGatewayPhysicalPeerFenceRejectsForgedTransport(t *testing.T) {
	testNativeGatewayIdentity(t, "../../../k8s/bases/infrastructure/stalwart/client-identity/proxy/patches/trusted-client-header.yaml", "X-Forwarded-For", true)
}

func testNativeGatewayIdentity(t *testing.T, policyPath, identityHeader string, fenced bool) {
	t.Helper()
	if os.Getenv("EMAIL_CLIENT_IDENTITY_NATIVE_TEST") != "1" {
		t.Skip("opt-in native Linux container proof")
	}
	if runtime.GOOS != "linux" {
		t.Fatal("native proof requires a Linux host, not only a Linux Docker daemon")
	}
	if os.Getuid() <= 0 || os.Getgid() < 0 {
		t.Fatal("native proof requires an unprivileged fixture user")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	run := func(args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("native Envoy fixture failed: %v: %.4000s", err, out)
		}
		return out
	}
	var pins nativePins
	data, err := os.ReadFile("pins.json")
	if err != nil || json.Unmarshal(data, &pins) != nil || pins.Cilium != "1.20.5" || pins.Image != "quay.io/cilium/cilium-envoy@sha256:bdef13043ebaa7b9dcd8e3a86be41080bb5369e017cd759a12daf89e2b8fafe7" {
		t.Fatal("native proof must use the audited Cilium Envoy pin")
	}
	if got := strings.TrimSpace(string(run("info", "--format", "{{.OSType}}"))); got != "linux" {
		t.Fatal("native fixture requires Linux host networking")
	}
	var hits atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(r.Header)
	}))
	defer backend.Close()
	backendPort, err := strconv.Atoi(strings.Split(backend.Listener.Addr().String(), ":")[1])
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "envoy.json")
	if err := os.WriteFile(config, fixturePhysicalPeerConfiguration(t, policyPath, port, backendPort, fenced), 0o600); err != nil {
		t.Fatal(err)
	}
	run("pull", pins.Image)
	name := fmt.Sprintf("email-client-identity-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if out, err := exec.CommandContext(cleanup, "docker", "rm", "--force", name).CombinedOutput(); err != nil {
			t.Errorf("owned native fixture cleanup failed: %v: %.1000s", err, out)
		}
	})
	run("run", "--detach", "--name", name, "--network", "host", "--read-only", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--cpus", "1", "--memory", "256m", "--tmpfs", "/tmp:rw,noexec,nosuid,size=16m", "--mount", "type=bind,source="+config+",target=/fixture.json,readonly", "--entrypoint", "/usr/bin/cilium-envoy", pins.Image, "-c", "/fixture.json", "--concurrency", "1", "--disable-hot-restart", "--log-level", "error")
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(20 * time.Second)
	for {
		conn, dialErr := net.DialTimeout("tcp", address, 250*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("native Envoy did not start: %.2000s", run("logs", name))
		}
		time.Sleep(100 * time.Millisecond)
	}
	requestFrom := func(prefix, physicalPeer string) (*http.Response, error) {
		t.Helper()
		dialer := net.Dialer{Timeout: time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(physicalPeer)}}
		conn, err := dialer.DialContext(ctx, "tcp4", address)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = conn.Close() })
		peer, ok := conn.LocalAddr().(*net.TCPAddr)
		if !ok || !peer.IP.Equal(net.ParseIP(physicalPeer)) {
			return nil, fmt.Errorf("native fixture did not use the selected physical source")
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		_, err = fmt.Fprintf(conn, "%sGET /admin/ HTTP/1.1\r\nHost: mail.example.test\r\nConnection: close\r\nForwarded: for=203.0.113.20\r\nForwarded: for=203.0.113.21\r\nX-Forwarded-For: 203.0.113.22, 203.0.113.23\r\nX-Forwarded-For: invalid-source\r\nX-Real-IP: 203.0.113.24\r\nX-Envoy-External-Address: 203.0.113.25\r\n\r\n", prefix)
		if err != nil {
			return nil, err
		}
		return http.ReadResponse(bufio.NewReader(conn), nil)
	}
	request := func(prefix string) (*http.Response, error) { return requestFrom(prefix, "127.0.0.1") }
	for _, tc := range []struct{ version, protocol, source, destination string }{
		{"v1", "TCP4", "198.51.100.9", "192.0.2.9"},
		{"v1", "TCP6", "2001:db8::9", "2001:db8::10"},
		{"v2", "TCP4", "198.51.100.9", "192.0.2.9"},
		{"v2", "TCP6", "2001:db8::9", "2001:db8::10"},
		{"v1", "TCP4", "10.20.30.40", "192.0.2.9"},
		{"v1", "TCP6", "fd00::9", "2001:db8::10"},
		{"v2", "TCP4", "10.20.30.40", "192.0.2.9"},
		{"v2", "TCP6", "fd00::9", "2001:db8::10"},
	} {
		t.Run(tc.version+"/"+tc.protocol, func(t *testing.T) {
			prefix := fmt.Sprintf("PROXY %s %s %s 4242 443\r\n", tc.protocol, tc.source, tc.destination)
			if tc.version == "v2" {
				source, destination, family := net.ParseIP(tc.source).To16(), net.ParseIP(tc.destination).To16(), byte(0x21)
				payloadLength := uint16(36)
				if tc.protocol == "TCP4" {
					source, destination, family = source.To4(), destination.To4(), 0x11
					payloadLength = 12
				}
				payload := append(append([]byte{}, source...), destination...)
				payload = binary.BigEndian.AppendUint16(payload, 4242)
				payload = binary.BigEndian.AppendUint16(payload, 443)
				header := append([]byte("\r\n\r\n\x00\r\nQUIT\n"), 0x21, family)
				header = binary.BigEndian.AppendUint16(header, payloadLength)
				prefix = string(append(header, payload...))
			}
			response, err := request(prefix)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := response.Body.Close(); err != nil {
					t.Error(err)
				}
			}()
			var headers http.Header
			if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&headers) != nil {
				t.Fatal("trusted transport did not reach the synthetic backend")
			}
			otherHeader, wanted := "Forwarded", tc.source
			if identityHeader == "Forwarded" {
				otherHeader, wanted = "X-Forwarded-For", `for="`+tc.source+`"`
			}
			values := headers.Values(identityHeader)
			if len(values) != 1 || values[0] != wanted || headers.Get(otherHeader) != "" || headers.Get("X-Real-IP") != "" {
				t.Fatal("untrusted forwarding metadata changed the canonical client identity")
			}
		})
	}
	for _, version := range []string{"v1", "v2"} {
		t.Run("physical-peer/"+version, func(t *testing.T) {
			prefix := "PROXY TCP4 127.0.0.1 192.0.2.9 4242 443\r\n"
			if version == "v2" {
				payload := append([]byte{127, 0, 0, 1}, 192, 0, 2, 9)
				payload = binary.BigEndian.AppendUint16(payload, 4242)
				payload = binary.BigEndian.AppendUint16(payload, 443)
				header := append([]byte("\r\n\r\n\x00\r\nQUIT\n"), 0x21, 0x11)
				header = binary.BigEndian.AppendUint16(header, uint16(len(payload)))
				prefix = string(append(header, payload...))
			}
			// Validate this exact envelope on the allowed physical connection.
			allowed, err := request(prefix)
			if err != nil {
				t.Fatal("valid envelope from the allowed physical peer was refused")
			}
			if err := allowed.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if allowed.StatusCode != http.StatusOK {
				t.Fatal("allowed physical peer did not reach the backend")
			}
			before := hits.Load()
			response, denied := requestFrom(prefix, "127.0.0.2")
			if denied == nil {
				if err := response.Body.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if fenced {
				if denied == nil || hits.Load() != before {
					t.Fatal("a forged allowed source bypassed the physical peer fence")
				}
			} else if denied != nil || response.StatusCode != http.StatusOK || hits.Load() != before+1 {
				t.Fatal("unfenced negative control did not accept the same forged transport")
			}
		})
	}
	if fenced {
		t.Log("EMAIL_RECEIVER_PHYSICAL_FENCE_NATIVE=PASS allowed=VERIFIED forged_v1=REFUSED forged_v2=REFUSED")
	} else {
		t.Log("EMAIL_RECEIVER_PHYSICAL_FENCE_CONTROL=PASS unfenced=ACCEPTED")
	}
	before := hits.Load()
	response, err := request("")
	if err == nil {
		defer func() {
			if err := response.Body.Close(); err != nil {
				t.Error(err)
			}
		}()
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			t.Fatal("a direct request without the transport envelope was accepted")
		}
	}
	if hits.Load() != before {
		t.Fatal("a direct request reached the backend")
	}
}

package clientaddress_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const annotationPrefix = "load-balancer.hetzner.cloud/"

// checkTimeout is the provider's default. The Gateway has no annotation left to set it.
const checkTimeout = 10 * time.Second

// healthCheck is what the load balancer is told to do on every server.
type healthCheck struct {
	path        string
	statusCodes []string
}

func readYAML(t *testing.T, file string, into any) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

func gatewayHealthCheck(t *testing.T) healthCheck {
	t.Helper()
	var gateway struct {
		Spec struct {
			Infrastructure struct{ Annotations map[string]string }
		}
	}
	readYAML(t, "../../../k8s/providers/hetzner/infrastructure/patches/attach-hcloud-load-balancer.yaml", &gateway)
	value := func(name string) string {
		t.Helper()
		v, ok := gateway.Spec.Infrastructure.Annotations[annotationPrefix+name]
		if !ok || v == "" {
			t.Fatalf("the Gateway does not set %s", name)
		}
		return v
	}
	switch value("health-check-protocol") {
	case "http":
	case "tcp":
		// The way back. It must stay possible without a change to this test.
		t.Skip("the Gateway is on the TCP health check")
	default:
		t.Fatal("the health check must be http, or tcp as the way back")
	}
	// Without a port the check goes to each listener's own port. A fixed port
	// would name a generated node port, which changes when the Service does.
	if _, set := gateway.Spec.Infrastructure.Annotations[annotationPrefix+"health-check-port"]; set {
		t.Fatal("the health check must follow each listener's own port")
	}
	if n := len(gateway.Spec.Infrastructure.Annotations); n > 8 {
		t.Fatalf("the installed Gateway API refuses more than 8 infrastructure annotations, got %d", n)
	}
	if value("uses-proxyprotocol") != "true" {
		t.Fatal("the health check can only carry the PROXY header while the service does")
	}
	return healthCheck{path: value("health-check-http-path"), statusCodes: strings.Split(value("http-status-codes"), ",")}
}

func (c healthCheck) accepts(status int) bool {
	for _, pattern := range c.statusCodes {
		// The provider's wildcards, ? and *, mean the same here.
		if ok, err := path.Match(strings.TrimSpace(pattern), strconv.Itoa(status)); err == nil && ok {
			return true
		}
	}
	return false
}

func TestGatewayHealthCheckSettings(t *testing.T) {
	check := gatewayHealthCheck(t)
	for _, status := range []int{200, 301, 308, 400, 404, 426} {
		if !check.accepts(status) {
			t.Fatalf("status %d proves that Envoy answers, but would take every server out", status)
		}
	}
	if check.accepts(503) {
		t.Fatal("a server error must not count as healthy")
	}
}

// redirectStatus returns the status of the redirect that answers the check. It
// must match every request, or the answer would depend on an app.
func redirectStatus(t *testing.T) int {
	t.Helper()
	var route struct {
		Spec struct {
			ParentRefs []struct {
				SectionName string `yaml:"sectionName"`
			} `yaml:"parentRefs"`
			Hostnames []string
			Rules     []struct {
				Matches, BackendRefs []any
				Filters              []struct {
					Type            string
					RequestRedirect struct {
						Scheme     string
						StatusCode int `yaml:"statusCode"`
					} `yaml:"requestRedirect"`
				}
			}
		}
	}
	readYAML(t, "../../../k8s/bases/infrastructure/gateway/http-route.yaml", &route)
	spec := route.Spec
	if len(spec.ParentRefs) != 1 || spec.ParentRefs[0].SectionName != "http" || len(spec.Hostnames) != 0 || len(spec.Rules) != 1 ||
		len(spec.Rules[0].Matches) != 0 || len(spec.Rules[0].BackendRefs) != 0 || len(spec.Rules[0].Filters) != 1 ||
		spec.Rules[0].Filters[0].Type != "RequestRedirect" || spec.Rules[0].Filters[0].RequestRedirect.Scheme != "https" {
		t.Fatal("the load balancer's health check relies on one redirect that answers every plain HTTP request")
	}
	return spec.Rules[0].Filters[0].RequestRedirect.StatusCode
}

func TestGatewayHealthCheckIsAnsweredByTheRedirect(t *testing.T) {
	if status := redirectStatus(t); !gatewayHealthCheck(t).accepts(status) {
		t.Fatalf("the redirect answers %d, which the load balancer would count as unhealthy", status)
	}
}

// redirectConfiguration mirrors the part of Cilium's generated listener that
// plain HTTP takes on both Gateway ports.
func redirectConfiguration(t *testing.T, port int) string {
	t.Helper()
	codes := map[int]string{301: "MOVED_PERMANENTLY", 302: "FOUND", 303: "SEE_OTHER", 307: "TEMPORARY_REDIRECT", 308: "PERMANENT_REDIRECT"}
	code, known := codes[redirectStatus(t)]
	if !known {
		t.Fatal("the redirect uses a status Envoy cannot send")
	}
	filter := func(name, message string, extra map[string]any) map[string]any {
		typed := map[string]any{"@type": "type.googleapis.com/envoy.extensions.filters." + message}
		for k, v := range extra {
			typed[k] = v
		}
		return map[string]any{"name": name, "typed_config": typed}
	}
	encoded, err := json.Marshal(map[string]any{"static_resources": map[string]any{"listeners": []any{map[string]any{
		"name":    "listener",
		"address": map[string]any{"socket_address": map[string]any{"address": "127.0.0.1", "port_value": port}},
		"listener_filters": []any{
			filter("envoy.filters.listener.proxy_protocol", "listener.proxy_protocol.v3.ProxyProtocol", nil),
			filter("envoy.filters.listener.tls_inspector", "listener.tls_inspector.v3.TlsInspector", nil),
		},
		"filter_chains": []any{map[string]any{
			"filter_chain_match": map[string]any{"transport_protocol": "raw_buffer"},
			"filters": []any{filter("envoy.filters.network.http_connection_manager", "network.http_connection_manager.v3.HttpConnectionManager", map[string]any{
				"stat_prefix": "listener-insecure",
				"route_config": map[string]any{"virtual_hosts": []any{map[string]any{"name": "any", "domains": []string{"*"}, "routes": []any{map[string]any{
					"match": map[string]any{"prefix": "/"}, "redirect": map[string]any{"scheme_redirect": "https", "port_redirect": 443, "response_code": code},
				}}}}},
				"http_filters": []any{filter("envoy.filters.http.router", "http.router.v3.Router", nil)},
			})},
		}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// connects is the provider's default check, which only opens the port.
func connects(address string) error {
	conn, err := net.DialTimeout("tcp4", address, 2*time.Second)
	if err != nil {
		return err
	}
	return conn.Close()
}

// Without a domain the provider documents that it sends no host name. The HTTP
// version isn't documented, so each of these must count as healthy.
const (
	proxied  = "PROXY TCP4 192.0.2.7 192.0.2.9 4242 80\r\n"
	withHost = " HTTP/1.1\r\nHost: 192.0.2.9\r\nConnection: close\r\n\r\n"
	noHost   = " HTTP/1.1\r\nConnection: close\r\n\r\n"
	oldHTTP  = " HTTP/1.0\r\n\r\n"
)

// status sends one check and returns the answer's status.
func (c healthCheck) status(address, header, rest string) (int, error) {
	conn, err := net.DialTimeout("tcp4", address, checkTimeout)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(checkTimeout)); err != nil {
		return 0, err
	}
	if _, err := fmt.Fprintf(conn, "%sGET %s%s", header, c.path, rest); err != nil {
		return 0, err
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, err
	}
	return response.StatusCode, response.Body.Close()
}

// answers runs the check that the annotations configure.
func (c healthCheck) answers(address, header, rest string) error {
	status, err := c.status(address, header, rest)
	if err == nil && !c.accepts(status) {
		err = fmt.Errorf("unhealthy status %d", status)
	}
	return err
}
func TestNativeHealthCheckNoticesAFrozenProxy(t *testing.T) {
	if os.Getenv("EMAIL_CLIENT_IDENTITY_NATIVE_TEST") != "1" {
		t.Skip("opt-in native Linux container proof")
	}
	if runtime.GOOS != "linux" {
		t.Fatal("native proof requires a Linux host, not only a Linux Docker daemon")
	}
	check := gatewayHealthCheck(t)
	var pins nativePins
	if data, err := os.ReadFile("pins.json"); err != nil || json.Unmarshal(data, &pins) != nil {
		t.Fatal("the audited Envoy pin is not readable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	docker := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %s: %v: %.2000s", args[0], err, out)
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("gateway-health-check-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if out, err := exec.CommandContext(cleanup, "docker", "rm", "--force", name).CombinedOutput(); err != nil {
			t.Errorf("owned fixture cleanup failed: %v: %.1000s", err, out)
		}
	})
	docker("run", "--detach", "--name", name, "--network", "host", "--read-only", "--user", "65532:65532", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true", "--cpus", "1", "--memory", "256m", "--tmpfs", "/tmp:rw,noexec,nosuid,size=16m",
		"--entrypoint", "/usr/bin/cilium-envoy", pins.Image, "--config-yaml", redirectConfiguration(t, port),
		"--concurrency", "1", "--disable-hot-restart", "--log-level", "error")

	for deadline := time.Now().Add(20 * time.Second); connects(address) != nil; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			out, _ := exec.CommandContext(ctx, "docker", "logs", name).CombinedOutput()
			t.Fatalf("Envoy did not start: %.2000s", out)
		}
	}
	if status, err := check.status(address, proxied, withHost); err != nil || status != redirectStatus(t) {
		t.Fatalf("a check with a host name got %d instead of the redirect: %v", status, err)
	}
	for _, rest := range []string{withHost, noHost, oldHTTP} {
		if err := check.answers(address, proxied, rest); err != nil {
			t.Fatalf("a healthy server would be taken out after %q: %v", rest, err)
		}
		status, _ := check.status(address, proxied, rest)
		t.Logf("%q is answered with %d", rest, status)
	}
	if check.answers(address, "", noHost) == nil {
		t.Fatal("Envoy answered without the PROXY header, so this fixture does not match the Gateway")
	}

	docker("pause", name)
	if err := connects(address); err != nil {
		t.Fatalf("a frozen server no longer accepts connections, so this test proves nothing: %v", err)
	}
	if check.answers(address, proxied, noHost) == nil {
		t.Fatal("a frozen server would keep receiving requests")
	}

	docker("unpause", name)
	if err := check.answers(address, proxied, noHost); err != nil {
		t.Fatalf("a recovered server would stay out: %v", err)
	}
}

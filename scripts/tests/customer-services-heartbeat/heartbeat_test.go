// Package heartbeat_test runs the customer-services-heartbeat script as it is
// deployed, with the real curl, against local stand-ins for the four public
// addresses and for Healthchecks.
package heartbeat_test

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const dir = "../../../k8s/providers/hetzner/infrastructure/services/customer-services-heartbeat/"

// The part each address's log line names, by host.
var parts = map[string]string{
	"devantler.tech":          "The website",
	"portal.devantler.tech":   "The portal",
	"login.devantler.tech":    "The customers' sign-in page",
	"accounts.devantler.tech": "The accounts service",
}

const pingHost = "hc-ping.com"

type cronJob struct {
	Spec struct {
		JobTemplate struct {
			Spec struct {
				ActiveDeadlineSeconds int
				Template              struct {
					Spec struct {
						Containers []struct{ Command []string }
					}
				}
			}
		}
	}
}

func load(t *testing.T, file string, into any) {
	t.Helper()
	data, err := os.ReadFile(dir + file)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

// world is the public internet as the job sees it.
type world struct {
	mu       sync.Mutex
	requests []string
	// answer replaces the healthy answer of one host. try counts from 1.
	answer map[string]func(w http.ResponseWriter, r *http.Request, try int)
	// refused hosts have no listener.
	refused string
}

func (o *world) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	seen := r.Method + " " + r.Host + r.URL.Path
	o.requests = append(o.requests, seen)
	try := o.count(seen)
	o.mu.Unlock()
	if answer := o.answer[r.Host]; answer != nil {
		answer(w, r, try)
		return
	}
	switch seen {
	case "GET portal.devantler.tech/statusz":
		_, _ = w.Write([]byte("ok"))
	case "GET devantler.tech/", "GET login.devantler.tech/healthz", "GET accounts.devantler.tech/debug/ready", "GET hc-ping.com/fixture":
		_, _ = w.Write([]byte("some page\n"))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (o *world) count(request string) int {
	n := 0
	for _, seen := range o.requests {
		if seen == request {
			n++
		}
	}
	return n
}

func (o *world) pings() int { return o.count("GET " + pingHost + "/fixture") }

// run runs the script and returns its log and exit code.
func (o *world) run(t *testing.T, pingURL string) (string, int) {
	t.Helper()
	server := httptest.NewTLSServer(o)
	defer server.Close()
	unused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := unused.Addr().String()
	_ = unused.Close()

	real, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	// The stand-in only sends the connections to this test, trusts its
	// certificate and waits less long. The last --max-time counts.
	curl := fmt.Sprintf("#!/bin/sh\nexec '%s' \"$@\" --insecure --max-time 1", real)
	for _, host := range append([]string{pingHost}, hosts()...) {
		to := server.Listener.Addr().String()
		if host == o.refused {
			to = closed
		}
		curl += fmt.Sprintf(" --connect-to '%s:443:%s'", host, to)
	}
	// Any other host must stay unreachable.
	curl += fmt.Sprintf(" --connect-to '::%s'\n", closed)
	for name, content := range map[string]string{"curl": curl, "sleep": "#!/bin/sh\necho \"$1\" >> '" + tmp + "/slept'\n"} {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if pingURL != "" {
		if err := os.WriteFile(filepath.Join(tmp, "url"), []byte(pingURL), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var job cronJob
	load(t, "cron-job.yaml", &job)
	script := strings.ReplaceAll(job.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Command[2], "/etc/customer-services-heartbeat/", tmp+"/")
	command := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	command.Env = append(os.Environ(), "PATH="+tmp+":"+os.Getenv("PATH"))
	log, err := command.CombinedOutput()
	if _, failed := err.(*exec.ExitError); err != nil && !failed {
		t.Fatal(err)
	}
	return string(log), command.ProcessState.ExitCode()
}

func hosts() []string {
	var all []string
	for host := range parts {
		all = append(all, host)
	}
	slices.Sort(all)
	return all
}

const ping = "https://" + pingHost + "/fixture"

func TestPingsOnceWhenEverythingAnswers(t *testing.T) {
	t.Parallel()
	o := &world{}
	if log, code := o.run(t, ping); code != 0 || o.pings() != 1 || len(o.requests) != 5 {
		t.Fatalf("exit %d, requests %v, log %s", code, o.requests, log)
	}
}

func TestDoesNotPingWhenOneAddressFails(t *testing.T) {
	t.Parallel()
	type answer = func(http.ResponseWriter, *http.Request, int)
	broken := map[string]answer{
		"error": func(w http.ResponseWriter, _ *http.Request, _ int) { w.WriteHeader(http.StatusInternalServerError) },
		"redirect": func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Location", ping)
			w.WriteHeader(http.StatusFound)
		},
		"silence": func(_ http.ResponseWriter, r *http.Request, _ int) { <-r.Context().Done() },
		"refused": nil,
	}
	for host, part := range parts {
		for name, how := range broken {
			t.Run(host+" "+name, func(t *testing.T) {
				t.Parallel()
				o := &world{answer: map[string]answer{host: how}}
				if how == nil {
					o.refused = host
				}
				log, code := o.run(t, ping)
				if code != 0 || o.pings() != 0 {
					t.Fatalf("exit %d, %d pings, log %s", code, o.pings(), log)
				}
				if want := part + " did not answer as it should, twice.\nNo ping.\n"; log != want {
					t.Fatalf("log %q, want %q", log, want)
				}
			})
		}
	}
}

func TestSecondTryCounts(t *testing.T) {
	t.Parallel()
	for host := range parts {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			o := &world{}
			o.answer = map[string]func(http.ResponseWriter, *http.Request, int){host: func(w http.ResponseWriter, r *http.Request, try int) {
				if try == 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_, _ = w.Write([]byte("ok"))
			}}
			if log, code := o.run(t, ping); code != 0 || o.pings() != 1 {
				t.Fatalf("exit %d, %d pings, log %s", code, o.pings(), log)
			}
		})
	}
}

func TestPortalMustSayExactlyOK(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "not ok", "ok\n", "OK", "ok ok", "<html>ok</html>"} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			o := &world{answer: map[string]func(http.ResponseWriter, *http.Request, int){
				"portal.devantler.tech": func(w http.ResponseWriter, _ *http.Request, _ int) { _, _ = w.Write([]byte(body)) },
			}}
			if log, code := o.run(t, ping); code != 0 || o.pings() != 0 || !strings.HasPrefix(log, "The portal ") {
				t.Fatalf("exit %d, %d pings, log %s", code, o.pings(), log)
			}
		})
	}
}

func TestPingURL(t *testing.T) {
	t.Parallel()
	o := &world{}
	if log, code := o.run(t, ""); code != 0 || len(o.requests) != 0 {
		t.Errorf("without a ping URL: exit %d, requests %v, log %s", code, o.requests, log)
	}
	o = &world{}
	if log, code := o.run(t, ping+"\noutput = /tmp/canary"); code != 1 || len(o.requests) != 0 {
		t.Errorf("with a second line: exit %d, requests %v, log %s", code, o.requests, log)
	}
	o = &world{refused: pingHost}
	if log, code := o.run(t, ping); code != 0 || !strings.HasSuffix(log, "but the ping failed.\n") {
		t.Errorf("with a ping that fails: exit %d, log %s", code, log)
	}
}

// The network policy must allow, and resolve, exactly the hosts the script uses.
func TestNetworkPolicyMatchesTheScript(t *testing.T) {
	t.Parallel()
	type names []struct{ MatchName, MatchPattern string }
	var policy struct {
		Spec struct {
			Egress []struct {
				ToFQDNs     names
				ToEntities  []string
				ToEndpoints []struct{ MatchLabels map[string]string }
				ToPorts     []struct{ Rules struct{ DNS names } }
			}
		}
	}
	load(t, "cilium-network-policy.yaml", &policy)
	want := append(hosts(), pingHost)
	slices.Sort(want)
	list := func(n names) (all []string) {
		for _, one := range n {
			all = append(all, one.MatchName+one.MatchPattern)
		}
		slices.Sort(all)
		return all
	}
	if egress := policy.Spec.Egress; len(egress) != 2 || !slices.Equal(list(egress[0].ToFQDNs), want) || !slices.Equal(list(egress[1].ToPorts[0].Rules.DNS), want) ||
		len(egress[0].ToEntities)+len(egress[1].ToEntities) != 0 || egress[1].ToEndpoints[0].MatchLabels["k8s-app"] != "kube-dns" {
		t.Fatalf("egress %+v, want only %v", egress, want)
	}
}

// Both tries of every address, the pause between them and the ping with its
// retries must fit in the Job's deadline.
func TestDeadlineCoversTheSlowestRun(t *testing.T) {
	t.Parallel()
	var job cronJob
	load(t, "cron-job.yaml", &job)
	slowest := time.Duration(len(parts))*(10+5+10)*time.Second + (4*10+3*2)*time.Second
	if deadline := time.Duration(job.Spec.JobTemplate.Spec.ActiveDeadlineSeconds) * time.Second; deadline <= slowest {
		t.Fatalf("the deadline is %s, the slowest run takes %s", deadline, slowest)
	}
}

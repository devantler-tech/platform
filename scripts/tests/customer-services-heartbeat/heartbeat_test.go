// Package heartbeat_test runs the customer-services-heartbeat script as it is
// deployed, with the real curl, against local stand-ins for the four public
// addresses and for Healthchecks.
package heartbeat_test

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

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
	Metadata struct {
		Namespace   string
		Annotations map[string]string
	}
	Spec struct {
		JobTemplate struct {
			Spec struct {
				ActiveDeadlineSeconds int
				Template              struct {
					Metadata struct{ Labels map[string]string }
					Spec     struct {
						Containers []struct {
							Command      []string
							VolumeMounts []struct{ Name, MountPath string }
						}
						Volumes []struct {
							Name   string
							Secret struct {
								SecretName string
								Optional   bool
								Items      []struct{ Key, Path string }
							}
						}
					}
				}
			}
		}
	}
}

func (j *cronJob) script() string {
	return j.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Command[2]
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
	// silent marks a world where one host never answers, so curl waits less long.
	silent bool
	// An existing directory at the log path rejects writes even when tests run as root.
	terminationLogBlocked bool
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

// run runs the script, checks the termination log when wantOutcome is set, and returns its log and exit code.
func (o *world) run(t *testing.T, pingURL, wantOutcome string) (string, int) {
	t.Helper()
	server := httptest.NewTLSServer(o)
	defer server.Close()
	// Nothing listens on port 1.
	const closed = "127.0.0.1:1"
	curlPath, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	terminationLog := filepath.Join(tmp, "termination-log")
	if o.terminationLogBlocked {
		if err := os.Mkdir(terminationLog, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The stand-in only sends the connections to this test and trusts its
	// certificate. The last --max-time counts.
	curl := fmt.Sprintf("#!/bin/sh\nexec '%s' \"$@\" --insecure", curlPath)
	if o.silent {
		curl += " --max-time 3"
	}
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
	script := strings.NewReplacer(
		"/etc/customer-services-heartbeat/", tmp+"/",
		"/dev/termination-log", terminationLog,
	).Replace(job.script())
	command := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	command.Env = append(os.Environ(), "PATH="+tmp+":"+os.Getenv("PATH"))
	log, err := command.CombinedOutput()
	if _, failed := err.(*exec.ExitError); err != nil && !failed {
		t.Fatal(err)
	}
	if wantOutcome != "" {
		outcome, err := os.ReadFile(terminationLog)
		if err != nil {
			t.Fatalf("read termination log: %v (exit %d, log %q)", err, command.ProcessState.ExitCode(), log)
		}
		if want := wantOutcome + "\n"; string(outcome) != want {
			t.Fatalf("termination log %q, want %q", outcome, want)
		}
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
	if log, code := o.run(t, ping, "pinged"); code != 0 || o.pings() != 1 || len(o.requests) != 5 {
		t.Fatalf("exit %d, requests %v, log %s", code, o.requests, log)
	}
}

func TestTerminationLogFailureDoesNotPreventPing(t *testing.T) {
	t.Parallel()
	o := &world{terminationLogBlocked: true}
	if log, code := o.run(t, ping, ""); code != 0 || o.pings() != 1 || len(o.requests) != 5 {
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
				o := &world{answer: map[string]answer{host: how}, silent: name == "silence"}
				if how == nil {
					o.refused = host
				}
				log, code := o.run(t, ping, "service-check-failed")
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
			o.answer = map[string]func(http.ResponseWriter, *http.Request, int){host: func(w http.ResponseWriter, _ *http.Request, try int) {
				if try == 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_, _ = w.Write([]byte("ok"))
			}}
			if log, code := o.run(t, ping, "pinged"); code != 0 || o.pings() != 1 {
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
			if log, code := o.run(t, ping, "service-check-failed"); code != 0 || o.pings() != 0 || !strings.HasPrefix(log, "The portal ") {
				t.Fatalf("exit %d, %d pings, log %s", code, o.pings(), log)
			}
		})
	}
}

func TestPingURL(t *testing.T) {
	t.Parallel()
	o := &world{}
	if log, code := o.run(t, "", "not-configured"); code != 0 || len(o.requests) != 0 {
		t.Errorf("without a ping URL: exit %d, requests %v, log %s", code, o.requests, log)
	}
	o = &world{}
	if log, code := o.run(t, ping+"\noutput = /tmp/canary", ""); code != 1 || len(o.requests) != 0 {
		t.Errorf("with a second line: exit %d, requests %v, log %s", code, o.requests, log)
	}
	o = &world{refused: pingHost}
	if log, code := o.run(t, ping, "ping-failed"); code != 0 || !strings.HasSuffix(log, "but the ping failed.\n") {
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

// limits reads every time limit the script sets, so the deadline follows them.
var limits = regexp.MustCompile(`--max-time (\d+)|sleep (\d+)|--retry (\d+) --retry-delay (\d+)`)

// Both tries of every address, the pause between them and the ping with its
// retries must fit in the Job's deadline.
func TestDeadlineCoversTheSlowestRun(t *testing.T) {
	t.Parallel()
	var job cronJob
	load(t, "cron-job.yaml", &job)
	var found []int
	for _, match := range limits.FindAllStringSubmatch(job.script(), -1) {
		for _, group := range match[1:] {
			if group != "" {
				n, err := strconv.Atoi(group)
				if err != nil {
					t.Fatal(err)
				}
				found = append(found, n)
			}
		}
	}
	if len(found) != 5 {
		t.Fatalf("limits %v, want one try, the pause, the ping, its retries and their delay", found)
	}
	try, pause, ping, retries, delay := found[0], found[1], found[2], found[3], found[4]
	slowest := len(parts)*(2*try+pause) + (retries+1)*ping + retries*delay
	if deadline := job.Spec.JobTemplate.Spec.ActiveDeadlineSeconds; deadline <= slowest {
		t.Fatalf("the deadline is %d seconds, the slowest run takes %d", deadline, slowest)
	}
}

// A wrong name here would look like a check that is not declared yet, or like
// four addresses that never answer.
func TestJobReadsItsPingURLAndGetsItsPolicy(t *testing.T) {
	t.Parallel()
	var job cronJob
	load(t, "cron-job.yaml", &job)
	template := job.Spec.JobTemplate.Spec.Template
	if len(template.Spec.Volumes) != 1 || len(template.Spec.Containers[0].VolumeMounts) != 1 {
		t.Fatal("want one volume, mounted once")
	}
	volume, mount := template.Spec.Volumes[0], template.Spec.Containers[0].VolumeMounts[0]
	if volume.Name != mount.Name || mount.MountPath != "/etc/customer-services-heartbeat" ||
		volume.Secret.SecretName != "customer-services-heartbeat-ping" || !volume.Secret.Optional ||
		len(volume.Secret.Items) != 1 || volume.Secret.Items[0].Key != "pingURL" || volume.Secret.Items[0].Path != "url" {
		t.Fatalf("volume %+v, mount %+v", volume, mount)
	}
	var policy struct {
		Metadata struct{ Namespace string }
		Spec     struct {
			EndpointSelector struct{ MatchLabels map[string]string }
		}
	}
	load(t, "cilium-network-policy.yaml", &policy)
	if !maps.Equal(policy.Spec.EndpointSelector.MatchLabels, template.Metadata.Labels) || policy.Metadata.Namespace != job.Metadata.Namespace {
		t.Fatalf("the policy selects %v, the pod has %v", policy.Spec.EndpointSelector.MatchLabels, template.Metadata.Labels)
	}
	if job.Metadata.Annotations["kustomize.toolkit.fluxcd.io/substitute"] != "disabled" {
		t.Fatal("Flux must not substitute the script")
	}
}

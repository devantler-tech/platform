// prove-harbour-recovery removes one of the two copies of the public Harbour
// sample once and proves that visitors keep getting the same answers while
// Kubernetes puts a new copy in place (platform#4890).
//
// observe reads only. prove evicts one named Pod through the Eviction API, so
// the API server refuses it when the disruption budget does not allow it. The
// program never retries the eviction and never touches the second copy.
// Harbour stores no data and its Deployment replaces the copy by itself, so an
// interrupted run leaves nothing to restore.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	namespace = "data-product-controller"
	name      = "data-product-controller-harbour"
	release   = "data-product-controller"
	selector  = "app.kubernetes.io/name=data-product-controller," +
		"app.kubernetes.io/instance=data-product-controller," +
		"app.kubernetes.io/component=harbour-product"

	copies = 2
	// settleLimit is when the test stops waiting for the new copy.
	settleLimit = 5 * time.Minute
	// expectedRecovery is how soon the new copy should be ready.
	expectedRecovery = 2 * time.Minute
	// calmPeriod is how long requests go on after both copies are ready.
	calmPeriod = 2 * time.Minute
	// allowedFailures is how many requests may fail while the copy shuts down.
	allowedFailures = 1
	maxBody         = 1 << 20
)

// notBefore keeps the test out of the launch days.
var notBefore = time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)

var paths = []string{"/healthz", "/api/observations"}

var hostname = regexp.MustCompile(`^harbour-data(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// world is everything the test reads or changes, so tests can replace it.
type world struct {
	kubectl func(ctx context.Context, stdin string, args ...string) ([]byte, error)
	fetch   func(ctx context.Context, url string) (int, []byte, error)
	now     func() time.Time
	sleep   func(context.Context, time.Duration)
	out     io.Writer
}

func (w *world) printf(format string, a ...any) {
	_, _ = fmt.Fprintf(w.out, format+"\n", a...)
}

func (w *world) read(ctx context.Context, into any, args ...string) error {
	raw, err := w.kubectl(ctx, "", append(args, "-n", namespace, "-o", "json")...)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

type pod struct {
	Metadata struct {
		Name, UID         string
		DeletionTimestamp *time.Time
	}
	Spec struct {
		NodeName   string
		Containers []struct{ Image string }
	}
	Status struct {
		Conditions []condition
	}
}

type condition struct {
	Type, Status       string
	ObservedGeneration int64
}

func isTrue(conditions []condition, kind string) bool {
	return slices.ContainsFunc(conditions, func(c condition) bool { return c.Type == kind && c.Status == "True" })
}

func (p pod) image() string {
	if len(p.Spec.Containers) != 1 {
		return ""
	}
	return p.Spec.Containers[0].Image
}

// healthy returns Harbour's Pods, or why it is not fully running.
func (w *world) healthy(ctx context.Context) ([]pod, error) {
	var d struct {
		Metadata struct{ Generation int64 }
		Spec     struct{ Replicas int32 }
		Status   struct {
			ObservedGeneration                                          int64
			Replicas, UpdatedReplicas, ReadyReplicas, AvailableReplicas int32
		}
	}
	if err := w.read(ctx, &d, "get", "deployment", name); err != nil {
		return nil, fmt.Errorf("read the Deployment: %w", err)
	}
	s := d.Status
	if d.Spec.Replicas != copies || s.ObservedGeneration != d.Metadata.Generation ||
		s.Replicas != copies || s.UpdatedReplicas != copies || s.ReadyReplicas != copies || s.AvailableReplicas != copies {
		return nil, fmt.Errorf("%d of %d copies ready, %d wanted", s.ReadyReplicas, s.Replicas, copies)
	}
	var list struct{ Items []pod }
	if err := w.read(ctx, &list, "get", "pods", "-l", selector); err != nil {
		return nil, fmt.Errorf("read the Pods: %w", err)
	}
	pods := slices.DeleteFunc(list.Items, func(p pod) bool { return p.Metadata.DeletionTimestamp != nil })
	if len(pods) != copies {
		return nil, fmt.Errorf("found %d Pods, want %d", len(pods), copies)
	}
	for _, p := range pods {
		if p.Metadata.Name == "" || p.Metadata.UID == "" || p.image() == "" || !isTrue(p.Status.Conditions, "Ready") {
			return nil, fmt.Errorf("the Pod %q is not ready or not readable", p.Metadata.Name)
		}
	}
	return pods, nil
}

// precheck refuses unless losing one copy is safe right now.
func (w *world) precheck(ctx context.Context) ([]pod, error) {
	pods, err := w.healthy(ctx)
	if err != nil {
		return nil, err
	}
	if pods[0].Spec.NodeName == "" || pods[0].Spec.NodeName == pods[1].Spec.NodeName {
		return nil, errors.New("both copies run on the same server")
	}
	if pods[0].image() != pods[1].image() {
		return nil, errors.New("the copies run different images")
	}
	var budget struct {
		Metadata struct{ Generation int64 }
		Status   struct {
			ObservedGeneration int64
			DisruptionsAllowed int32
		}
	}
	if err := w.read(ctx, &budget, "get", "poddisruptionbudget", name); err != nil {
		return nil, fmt.Errorf("read the disruption budget: %w", err)
	}
	if budget.Status.ObservedGeneration != budget.Metadata.Generation || budget.Status.DisruptionsAllowed != 1 {
		return nil, errors.New("the disruption budget does not allow exactly one copy to go")
	}
	// KHoist releases itself, outside the queue this operation shares with deploys.
	var hr struct {
		Metadata struct{ Generation int64 }
		Status   struct {
			ObservedGeneration int64
			Conditions         []condition
		}
	}
	if err := w.read(ctx, &hr, "get", "helmreleases.helm.toolkit.fluxcd.io", release); err != nil {
		return nil, fmt.Errorf("read the KHoist release: %w", err)
	}
	if hr.Status.ObservedGeneration != hr.Metadata.Generation || !isTrue(hr.Status.Conditions, "Ready") ||
		isTrue(hr.Status.Conditions, "Reconciling") {
		return nil, errors.New("a KHoist release is in progress or not healthy")
	}
	return pods, nil
}

// visitor sends the requests a visitor would and keeps the score.
type visitor struct {
	w          *world
	base       string
	want       map[string][32]byte
	sent, lost int
}

func (v *visitor) request(ctx context.Context, path string) ([32]byte, error) {
	status, body, err := v.w.fetch(ctx, v.base+path)
	if err != nil {
		return [32]byte{}, err
	}
	if status != http.StatusOK {
		return [32]byte{}, fmt.Errorf("status %d", status)
	}
	return sha256.Sum256(body), nil
}

// learn records the answers from before the test. They must already be stable.
func (v *visitor) learn(ctx context.Context) error {
	v.want = map[string][32]byte{}
	for range 5 {
		for _, path := range paths {
			got, err := v.request(ctx, path)
			if err != nil {
				return fmt.Errorf("%s does not answer: %w", path, err)
			}
			if known, ok := v.want[path]; ok && known != got {
				return fmt.Errorf("%s gives changing answers, so they cannot be compared", path)
			}
			v.want[path] = got
		}
		v.w.sleep(ctx, time.Second)
	}
	return nil
}

func (v *visitor) visit(ctx context.Context) {
	for _, path := range paths {
		v.sent++
		got, err := v.request(ctx, path)
		if err == nil && got != v.want[path] {
			err = errors.New("a different answer than before")
		}
		if err != nil {
			v.lost++
			v.w.printf("%s FAILED %s: %v", v.w.now().UTC().Format(time.TimeOnly), path, err)
		}
	}
}

// allowedNow keeps the test to working hours after the launch.
func allowedNow(t time.Time) error {
	t = t.UTC()
	if t.Before(notBefore) {
		return errors.New("the test waits until 2 January 2027, after the launch")
	}
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday || t.Hour() < 8 || t.Hour() >= 14 {
		return errors.New("the test runs only Monday to Friday, 08:00-14:00 UTC")
	}
	return nil
}

func run(ctx context.Context, w *world, mode string) error {
	if mode != "observe" && mode != "prove" {
		return errors.New("expected observe or prove")
	}
	if mode == "prove" {
		if err := allowedNow(w.now()); err != nil {
			return err
		}
	}
	if _, err := w.precheck(ctx); err != nil {
		return fmt.Errorf("not safe to test: %w", err)
	}
	var route struct{ Spec struct{ Hostnames []string } }
	if err := w.read(ctx, &route, "get", "httproutes.gateway.networking.k8s.io", name); err != nil {
		return fmt.Errorf("read the public address: %w", err)
	}
	if len(route.Spec.Hostnames) != 1 || !hostname.MatchString(route.Spec.Hostnames[0]) {
		return errors.New("the public address is not the expected one")
	}
	v := &visitor{w: w, base: "https://" + route.Spec.Hostnames[0]}
	if err := v.learn(ctx); err != nil {
		return fmt.Errorf("not safe to test: %w", err)
	}
	w.printf("OK two ready copies on two servers, one may go, and the answers are stable")
	if mode == "observe" {
		w.printf("HARBOUR_RECOVERY=OBSERVED")
		return nil
	}

	// Learning took a few seconds, so look again right before the change.
	pods, err := w.precheck(ctx)
	if err != nil {
		return fmt.Errorf("not safe to test: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	gone := pods[0]
	eviction, err := json.Marshal(map[string]any{
		"apiVersion": "policy/v1", "kind": "Eviction",
		"metadata":      map[string]string{"name": gone.Metadata.Name, "namespace": namespace},
		"deleteOptions": map[string]any{"preconditions": map[string]string{"uid": gone.Metadata.UID}},
	})
	if err != nil {
		return err
	}
	started := w.now()
	if _, err := w.kubectl(ctx, string(eviction), "create", "--raw",
		"/api/v1/namespaces/"+namespace+"/pods/"+gone.Metadata.Name+"/eviction", "-f", "-"); err != nil {
		return fmt.Errorf("the eviction failed or its answer was lost; run observe before anything else: %w", err)
	}
	w.printf("%s removed the copy %s", started.UTC().Format(time.TimeOnly), gone.Metadata.Name)

	recovered, last := time.Duration(0), error(nil)
	for recovered == 0 {
		v.visit(ctx)
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("interrupted; Kubernetes still replaces the copy: %w", err)
		}
		now, err := w.healthy(ctx)
		switch {
		case err != nil:
			last = err
		case slices.ContainsFunc(now, func(p pod) bool { return p.Metadata.UID == gone.Metadata.UID }):
			last = errors.New("the removed copy is still listed")
		case slices.ContainsFunc(now, func(p pod) bool { return p.image() != gone.image() }):
			return errors.New("the new copy runs another image; a release ran during the test")
		default:
			recovered = max(w.now().Sub(started), 1)
			continue
		}
		if w.now().Sub(started) > settleLimit {
			return fmt.Errorf("no second copy after %s (%w); %d of %d requests failed; read the new copy's events and do not remove the other one",
				settleLimit, last, v.lost, v.sent)
		}
		w.sleep(ctx, time.Second)
	}
	w.printf("%s two copies ready again after %s", w.now().UTC().Format(time.TimeOnly), recovered.Round(time.Second))

	for calm := w.now(); w.now().Sub(calm) < calmPeriod; {
		v.visit(ctx)
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("interrupted after the recovery: %w", err)
		}
		w.sleep(ctx, time.Second)
	}
	if _, err := w.precheck(ctx); err != nil {
		return fmt.Errorf("not healthy at the end: %w", err)
	}
	w.printf("%d requests, %d failed", v.sent, v.lost)
	if v.lost > allowedFailures {
		return fmt.Errorf("visitors noticed: %d requests failed, at most %d may", v.lost, allowedFailures)
	}
	if recovered > expectedRecovery {
		return fmt.Errorf("the new copy took %s, longer than %s", recovered.Round(time.Second), expectedRecovery)
	}
	w.printf("HARBOUR_RECOVERY=PROVED")
	return nil
}

func native(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--request-timeout=10s"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

// client opens a new connection for each request, as separate visitors do.
var client = &http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true, Proxy: http.ProxyFromEnvironment},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func fetch(ctx context.Context, url string) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	return response.StatusCode, body, err
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func main() {
	if len(os.Args) != 2 {
		_, _ = fmt.Fprintln(os.Stderr, "expected observe or prove")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	w := &world{kubectl: native, fetch: fetch, now: time.Now, sleep: pause, out: os.Stdout}
	if err := run(ctx, w, os.Args[1]); err != nil {
		w.printf("HARBOUR_RECOVERY=UNVERIFIED")
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

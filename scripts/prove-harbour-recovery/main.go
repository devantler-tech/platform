// prove-harbour-recovery removes one of the two copies of the public Harbour
// sample once and proves that visitors keep getting the same answers while
// Kubernetes puts a new copy in place (platform#4890).
//
// observe reads only. prove evicts one named Pod through the Eviction API, so
// the API server refuses it when the disruption budget does not allow it. The
// program asks once. kubectl may resend that request if the API server tells it
// to, but the request names one Pod and its UID, so it cannot reach another copy.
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
	"sync"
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
	// finalLimit is how long the last look may wait for one clean reading.
	finalLimit = time.Minute
	// pace is the time between two requests; longestPause is the largest gap that
	// still counts as measured.
	pace         = 250 * time.Millisecond
	longestPause = time.Second
	// warmUp is how long the requests run before anything is removed.
	warmUp = 20 * time.Second
	// requestLimit is how long a visitor waits; a slower answer counts as failed.
	requestLimit = 2 * time.Second
	// allowedOutage is how long requests may fail while the copy shuts down.
	allowedOutage = time.Second

	maxBody = 1 << 20
	clock   = "15:04:05.000"
)

// notBefore keeps the test out of the launch days. It is a Monday.
var notBefore = time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)

var paths = []string{"/healthz", "/api/observations"}

var hostname = regexp.MustCompile(`^harbour-data(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// world is everything the test reads or changes, so tests can replace it.
type world struct {
	kubectl func(ctx context.Context, stdin string, args ...string) ([]byte, error)
	fetch   func(ctx context.Context, url string) (int, []byte, error)
	out     io.Writer
	mu      sync.Mutex
}

func (w *world) printf(format string, a ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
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

// errUnread marks a reading that failed, which says nothing about Harbour.
var errUnread = errors.New("could not read")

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
		return nil, fmt.Errorf("%w: the Deployment: %w", errUnread, err)
	}
	s := d.Status
	if d.Spec.Replicas != copies || s.ObservedGeneration != d.Metadata.Generation ||
		s.Replicas != copies || s.UpdatedReplicas != copies || s.ReadyReplicas != copies || s.AvailableReplicas != copies {
		return nil, fmt.Errorf("%d of %d copies ready, %d wanted", s.ReadyReplicas, s.Replicas, copies)
	}
	var list struct{ Items []pod }
	if err := w.read(ctx, &list, "get", "pods", "-l", selector); err != nil {
		return nil, fmt.Errorf("%w: the Pods: %w", errUnread, err)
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

// visitor asks the public addresses at a steady pace, apart from the reads of
// the cluster, so a short outage cannot fall between two requests.
type visitor struct {
	w    *world
	base string
	want map[string][32]byte

	stopped, done chan struct{}
	requests      sync.WaitGroup

	mu           sync.Mutex
	sent         int
	lost         int
	wrong        int
	lastSent     time.Time
	longestPause time.Duration
	failedFrom   time.Time
	failedUntil  time.Time
}

// request asks for one path. The number makes each address unique, so no cache
// can answer for Harbour; Harbour ignores it.
func (v *visitor) request(ctx context.Context, path string, number int) ([32]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestLimit)
	defer cancel()
	status, body, err := v.w.fetch(ctx, fmt.Sprintf("%s%s?check=%d-%d", v.base, path, time.Now().UnixNano(), number))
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
	for number := range 5 {
		for _, path := range paths {
			got, err := v.request(ctx, path, number)
			if err != nil {
				return fmt.Errorf("%s does not answer: %w", path, err)
			}
			if known, ok := v.want[path]; ok && known != got {
				return fmt.Errorf("%s gives changing answers, so they cannot be compared", path)
			}
			v.want[path] = got
		}
		pause(ctx, time.Second)
	}
	return ctx.Err()
}

// start sends one request every pace, without waiting for earlier answers.
func (v *visitor) start(ctx context.Context) {
	v.stopped, v.done = make(chan struct{}), make(chan struct{})
	v.lastSent = time.Now()
	go func() {
		defer close(v.done)
		ticker := time.NewTicker(pace)
		defer ticker.Stop()
		for number := 0; ; number++ {
			select {
			case <-v.stopped:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			path, sent := paths[number%len(paths)], time.Now()
			v.mu.Lock()
			v.sent++
			v.longestPause = max(v.longestPause, sent.Sub(v.lastSent))
			v.lastSent = sent
			v.mu.Unlock()
			v.requests.Go(func() {
				got, err := v.request(ctx, path, number)
				v.record(path, sent, got == v.want[path], err)
			})
		}
	}()
}

func (v *visitor) record(path string, sent time.Time, same bool, err error) {
	if err == nil && same {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err == nil {
		v.wrong++
		v.w.printf("%s WRONG %s: a different answer than before", sent.UTC().Format(clock), path)
		return
	}
	v.lost++
	if v.failedFrom.IsZero() || sent.Before(v.failedFrom) {
		v.failedFrom = sent
	}
	if now := time.Now(); now.After(v.failedUntil) {
		v.failedUntil = now
	}
	v.w.printf("%s FAILED %s: %v", sent.UTC().Format(clock), path, err)
}

// stop ends the requests, waits for the last answers and prints the score.
func (v *visitor) stop() {
	close(v.stopped)
	<-v.done
	pause := time.Since(v.lastSent)
	v.requests.Wait()
	v.longestPause = max(v.longestPause, pause)
	v.w.printf("%d requests: %d failed over %s, %d wrong; longest pause between requests %s",
		v.sent, v.lost, v.outage().Round(time.Millisecond), v.wrong, v.longestPause.Round(time.Millisecond))
}

// outage is the time from the first failed request to the last failed answer.
func (v *visitor) outage() time.Duration { return v.failedUntil.Sub(v.failedFrom) }

// verdict judges a stopped visitor's score.
func (v *visitor) verdict(allowed time.Duration) error {
	switch {
	case v.wrong > 0:
		return fmt.Errorf("visitors got %d different answers", v.wrong)
	case v.lost > 0 && v.outage() > allowed:
		return fmt.Errorf("visitors noticed: requests failed over %s, longer than %s", v.outage().Round(time.Millisecond), allowed)
	case v.sent == 0 || v.longestPause > longestPause:
		return fmt.Errorf("not measured: up to %s passed without a request", v.longestPause.Round(time.Millisecond))
	}
	return nil
}

// allowedNow keeps the test to working hours after the launch.
func allowedNow(t time.Time) error {
	t = t.UTC()
	if t.Before(notBefore) {
		return errors.New("the test waits until Monday 4 January 2027, after the launch")
	}
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday || t.Hour() < 8 || t.Hour() >= 14 {
		return errors.New("the test runs only Monday to Friday, 08:00-14:00 UTC")
	}
	return nil
}

// errSecondCopy ends the test: something else replaced the copy it left alone.
var errSecondCopy = errors.New("not proved: the other copy was replaced too, by something else than this test")

// replaced reports whether a new copy stands beside the untouched one.
func (w *world) replaced(ctx context.Context, gone, kept pod) ([]pod, error) {
	pods, err := w.healthy(ctx)
	if err != nil {
		return nil, err
	}
	has := func(uid string) bool {
		return slices.ContainsFunc(pods, func(p pod) bool { return p.Metadata.UID == uid })
	}
	switch {
	case !has(kept.Metadata.UID):
		return nil, errSecondCopy
	case has(gone.Metadata.UID):
		return nil, errors.New("the removed copy is still listed")
	case pods[0].image() != gone.image() || pods[1].image() != gone.image():
		return nil, errNewImage
	}
	return pods, nil
}

var errNewImage = errors.New("not proved: the new copy runs another image, so a release ran during the test")

// await repeats replaced until it succeeds, the limit passes or the test is void.
func (w *world) await(ctx context.Context, gone, kept pod, limit time.Duration) ([]pod, error) {
	for deadline := time.Now().Add(limit); ; {
		pods, err := w.replaced(ctx, gone, kept)
		if ctx.Err() != nil {
			return nil, fmt.Errorf("interrupted; Kubernetes still replaces the copy: %w", ctx.Err())
		}
		if err == nil || errors.Is(err, errSecondCopy) || errors.Is(err, errNewImage) {
			return pods, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("no healthy second copy within %s: %w; read its events and do not remove the other one", limit, err)
		}
		pause(ctx, time.Second)
	}
}

// stays requires the same two copies to be ready through the calm period and in
// one clean reading after it. Readings that fail are skipped.
func (w *world) stays(ctx context.Context, pair []pod) error {
	for started := time.Now(); ; {
		pods, err := w.healthy(ctx)
		calm := time.Since(started)
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("interrupted after the recovery: %w", ctx.Err())
		case errors.Is(err, errUnread) && calm < calmPeriod+finalLimit:
		case err != nil:
			return fmt.Errorf("not proved: the copies did not stay ready: %w", err)
		case !sameCopies(pods, pair):
			return errors.New("not proved: a copy was replaced again after the recovery")
		case calm >= calmPeriod:
			return nil
		}
		pause(ctx, time.Second)
	}
}

func sameCopies(a, b []pod) bool {
	return !slices.ContainsFunc(a, func(p pod) bool {
		return !slices.ContainsFunc(b, func(q pod) bool { return p.Metadata.UID == q.Metadata.UID })
	})
}

func run(ctx context.Context, w *world, mode string) error {
	if mode != "observe" && mode != "prove" {
		return errors.New("expected observe or prove")
	}
	if mode == "prove" {
		if err := allowedNow(time.Now()); err != nil {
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

	// The same pace as the real test, so a limit on requests shows up here.
	v.start(ctx)
	pause(ctx, warmUp)
	v.stop()
	if err := errors.Join(ctx.Err(), v.verdict(0)); err != nil {
		return fmt.Errorf("not safe to test: %w", err)
	}
	w.printf("OK two ready copies on two servers, one may go, and the answers are stable")
	if mode == "observe" {
		w.printf("HARBOUR_RECOVERY=OBSERVED")
		return nil
	}
	return w.prove(ctx, &visitor{w: w, base: v.base, want: v.want})
}

// prove removes one copy, once, while v keeps asking.
func (w *world) prove(ctx context.Context, v *visitor) error {
	v.start(ctx)
	recovered, err := w.replaceOne(ctx)
	v.stop()
	if err != nil {
		return err
	}
	if err := v.verdict(allowedOutage); err != nil {
		return err
	}
	if recovered > expectedRecovery {
		return fmt.Errorf("the new copy took %s, longer than %s", recovered.Round(time.Second), expectedRecovery)
	}
	w.printf("HARBOUR_RECOVERY=PROVED")
	return nil
}

func (w *world) replaceOne(ctx context.Context) (time.Duration, error) {
	// The preparation took a while, so look again right before the change.
	pods, err := w.precheck(ctx)
	if err := errors.Join(err, allowedNow(time.Now()), ctx.Err()); err != nil {
		return 0, fmt.Errorf("not safe to test: %w", err)
	}
	gone, kept := pods[0], pods[1]
	eviction, err := json.Marshal(map[string]any{
		"apiVersion": "policy/v1", "kind": "Eviction",
		"metadata":      map[string]string{"name": gone.Metadata.Name, "namespace": namespace},
		"deleteOptions": map[string]any{"preconditions": map[string]string{"uid": gone.Metadata.UID}},
	})
	if err != nil {
		return 0, err
	}
	started := time.Now()
	if _, err := w.kubectl(ctx, string(eviction), "create", "--raw",
		"/api/v1/namespaces/"+namespace+"/pods/"+gone.Metadata.Name+"/eviction", "-f", "-"); err != nil {
		return 0, fmt.Errorf("the eviction failed or its answer was lost; run observe before anything else: %w", err)
	}
	w.printf("%s removed the copy %s", started.UTC().Format(clock), gone.Metadata.Name)

	pair, err := w.await(ctx, gone, kept, settleLimit)
	if err != nil {
		return 0, err
	}
	recovered := time.Since(started)
	w.printf("%s two copies ready again after %s", time.Now().UTC().Format(clock), recovered.Round(time.Second))

	if err := w.stays(ctx, pair); err != nil {
		return 0, err
	}
	if pair[0].Spec.NodeName == pair[1].Spec.NodeName {
		w.printf("NOTE both copies now run on one server; Harbour prefers two servers but does not require it")
	}
	return recovered, nil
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
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err == nil && len(body) > maxBody {
		err = errors.New("the answer is too long to compare")
	}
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
	ctx, cancel := context.WithTimeout(ctx, 14*time.Minute)
	defer cancel()
	w := &world{kubectl: native, fetch: fetch, out: os.Stdout}
	if err := run(ctx, w, os.Args[1]); err != nil {
		w.printf("HARBOUR_RECOVERY=UNVERIFIED")
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

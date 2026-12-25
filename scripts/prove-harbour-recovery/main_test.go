package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Reading the cluster is slow and answering a visitor is fast, as in production.
const (
	readTime   = 700 * time.Millisecond
	answerTime = 100 * time.Millisecond
	image      = "khoist@sha256:a"
)

var monday = time.Date(2027, 1, 4, 9, 0, 0, 0, time.UTC)

// cluster is a small Harbour: evicting a copy brings a new one after a delay.
type cluster struct {
	mu        sync.Mutex
	start     time.Time
	evictions []string
	evictedAt time.Time
	reads     map[string]int

	returnsAfter time.Duration
	ready        int
	allowed      int
	firstReady   string
	secondImage  string
	secondNode   string
	newImage     string
	newNode      string
	secondUID    string // replaces the untouched copy's UID after the eviction
	host         string
	refuse       bool
	staleFor     time.Duration // how long old readings stay after the eviction
	podReadFails time.Duration // how long Pod reads fail after the eviction
	thirdAfter   time.Duration // when another copy replaces the new one
	unreadyFrom  time.Duration // when the new copy stops being ready
	unreadyTo    time.Duration
	calmReadFail bool // one Pod read in ten fails
	slowAnswers  bool // after the eviction

	staleDeployment, staleBudget, staleRelease bool
	releaseReady, reconciling                  string
	unsafeFromRead                             int // the budget refuses from this read on

	answer func(sinceEviction time.Duration, evicted bool, path string) (int, string)
}

func fresh() *cluster {
	return &cluster{
		start: monday, reads: map[string]int{}, returnsAfter: 20 * time.Second, ready: 2, allowed: 1, firstReady: "True",
		secondImage: image, secondNode: "two", newImage: image, newNode: "one", secondUID: "uid-b",
		host: "harbour-data.example.test", releaseReady: "True", reconciling: "False",
		answer: func(time.Duration, bool, string) (int, string) { return 200, "same" },
	}
}

func generation(stale bool) int {
	if stale {
		return 2
	}
	return 3
}

func (c *cluster) kubectl(_ context.Context, stdin string, args ...string) ([]byte, error) {
	time.Sleep(readTime)
	c.mu.Lock()
	defer c.mu.Unlock()
	kind := args[0] + " " + args[1]
	c.reads[kind]++
	evicted, since := !c.evictedAt.IsZero(), time.Since(c.evictedAt)
	pod := func(id, uid, image, node, ready, deleted string) string {
		return fmt.Sprintf(`{"metadata":{"name":"pod-%s","uid":%q%s},"spec":{"nodeName":%q,"containers":[{"image":%q}]},
			"status":{"conditions":[{"type":"Ready","status":%q}]}}`, id, uid, deleted, node, image, ready)
	}
	switch kind {
	case "create --raw":
		c.evictions = append(c.evictions, strings.Join(args, " ")+"\n"+stdin)
		if c.refuse {
			return nil, errors.New("429 disruption budget")
		}
		c.evictedAt = time.Now()
		return nil, nil
	case "get deployment":
		ready := c.ready
		if evicted && (since >= c.staleFor && since < c.returnsAfter || since >= c.unreadyFrom && since < c.unreadyTo) {
			ready = 1
		}
		return fmt.Appendf(nil, `{"metadata":{"generation":3},"spec":{"replicas":2},"status":{"observedGeneration":%d,
			"replicas":2,"updatedReplicas":2,"readyReplicas":%d,"availableReplicas":%d}}`, generation(c.staleDeployment), ready, ready), nil
	case "get pods":
		if !slices.Contains(args, "app.kubernetes.io/name=data-product-controller,"+
			"app.kubernetes.io/instance=data-product-controller,app.kubernetes.io/component=harbour-product") {
			return []byte(`{"items":[]}`), nil
		}
		if evicted && (since < c.podReadFails || c.calmReadFail && c.reads[kind]%10 == 0) {
			return nil, errors.New("connection reset")
		}
		first := pod("a", "uid-a", image, "one", c.firstReady, "")
		second := pod("b", "uid-b", c.secondImage, c.secondNode, "True", "")
		if evicted {
			second = pod("b", c.secondUID, c.secondImage, c.secondNode, "True", "")
			switch {
			case c.thirdAfter > 0 && since >= c.thirdAfter:
				first = pod("e", "uid-e", image, "one", "True", "")
			case since >= c.returnsAfter:
				first = pod("c", "uid-c", c.newImage, c.newNode, "True", "")
			case since >= c.staleFor:
				first = pod("a", "uid-a", image, "one", "True", `,"deletionTimestamp":"2027-01-04T09:00:00Z"`)
			}
		}
		return fmt.Appendf(nil, `{"items":[%s,%s]}`, first, second), nil
	case "get poddisruptionbudget":
		allowed := c.allowed
		if c.unsafeFromRead > 0 && c.reads[kind] >= c.unsafeFromRead {
			allowed = 0
		}
		return fmt.Appendf(nil, `{"metadata":{"generation":3},"status":{"observedGeneration":%d,"disruptionsAllowed":%d}}`,
			generation(c.staleBudget), allowed), nil
	case "get helmreleases.helm.toolkit.fluxcd.io":
		return fmt.Appendf(nil, `{"metadata":{"generation":3},"status":{"observedGeneration":%d,"conditions":[
			{"type":"Ready","status":%q},{"type":"Reconciling","status":%q}]}}`,
			generation(c.staleRelease), c.releaseReady, c.reconciling), nil
	case "get httproutes.gateway.networking.k8s.io":
		return fmt.Appendf(nil, `{"spec":{"hostnames":[%q]}}`, c.host), nil
	}
	return nil, fmt.Errorf("unexpected call %v", args)
}

func (c *cluster) fetch(ctx context.Context, url string) (int, []byte, error) {
	c.mu.Lock()
	evicted, since := !c.evictedAt.IsZero(), time.Since(c.evictedAt)
	c.mu.Unlock()
	path, query, _ := strings.Cut(strings.TrimPrefix(url, "https://"+c.host), "?")
	status, body := c.answer(since, evicted, path)
	takes := answerTime
	if c.slowAnswers && evicted {
		takes = requestLimit + answerTime
	}
	pause(ctx, takes)
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	if query == "" {
		return 0, nil, errors.New("a cache could answer this address")
	}
	return status, []byte(body), nil
}

// run plays the test on a simulated clock that starts at c.start.
func (c *cluster) run(t *testing.T, mode string, cancelAfter time.Duration) (string, error) {
	t.Helper()
	var out bytes.Buffer
	var err error
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(c.start))
		ctx := t.Context()
		if cancelAfter > 0 {
			limited, cancel := context.WithTimeout(ctx, cancelAfter)
			defer cancel()
			ctx = limited
		}
		err = run(ctx, &world{kubectl: c.kubectl, fetch: c.fetch, out: &out}, mode)
	})
	return out.String(), err
}

func proved(out string, err error) bool {
	return err == nil && strings.HasSuffix(out, "HARBOUR_RECOVERY=PROVED\n")
}

// during fails requests, or changes their answer, for a while after the eviction.
func during(from, to time.Duration, status int, body string) func(time.Duration, bool, string) (int, string) {
	return func(since time.Duration, evicted bool, _ string) (int, string) {
		if evicted && since >= from && since < to {
			return status, body
		}
		return 200, "same"
	}
}

func TestProveRemovesExactlyOneNamedCopy(t *testing.T) {
	c := fresh()
	out, err := c.run(t, "prove", 0)
	if !proved(out, err) {
		t.Fatalf("err=%v out=%s", err, out)
	}
	want := "create --raw /api/v1/namespaces/data-product-controller/pods/pod-a/eviction -f -\n" +
		`{"apiVersion":"policy/v1","deleteOptions":{"preconditions":{"uid":"uid-a"}},"kind":"Eviction",` +
		`"metadata":{"name":"pod-a","namespace":"data-product-controller"}}`
	if len(c.evictions) != 1 || c.evictions[0] != want {
		t.Fatalf("evictions: %v", c.evictions)
	}
	// Four requests a second through the recovery and the calm period.
	var sent int
	if _, err := fmt.Sscanf(out[strings.Index(out, "removed the copy"):], "removed the copy pod-a\n"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if _, err := fmt.Sscanf(lines[len(lines)-2], "%d requests:", &sent); err != nil || sent < int((c.returnsAfter+calmPeriod)/pace) {
		t.Fatalf("sent %d, err=%v, out=%s", sent, err, out)
	}
}

func TestObserveChangesNothingAtAnyTime(t *testing.T) {
	c := fresh()
	c.start = time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC)
	out, err := c.run(t, "observe", 0)
	if err != nil || !strings.HasSuffix(out, "HARBOUR_RECOVERY=OBSERVED\n") || len(c.evictions) != 0 {
		t.Fatalf("err=%v out=%s evictions=%v", err, out, c.evictions)
	}
}

func TestProveRefusesBeforeRemovingAnything(t *testing.T) {
	at := func(year int, month time.Month, day, hour, minute int) func(*cluster) {
		return func(c *cluster) { c.start = time.Date(year, month, day, hour, minute, 0, 0, time.UTC) }
	}
	calls := 0
	for name, change := range map[string]func(*cluster){
		"before the launch":         at(2026, 12, 29, 9, 0),
		"first of January":          at(2027, 1, 1, 9, 0),
		"weekend":                   at(2027, 1, 9, 9, 0),
		"just before eight":         at(2027, 1, 5, 7, 59),
		"two in the afternoon":      at(2027, 1, 5, 14, 0),
		"two passes while it looks": func(c *cluster) { c.start = time.Date(2027, 1, 5, 13, 59, 40, 0, time.UTC) },
		"one copy ready":            func(c *cluster) { c.ready = 1 },
		"a Pod is not ready":        func(c *cluster) { c.firstReady = "False" },
		"old Deployment status":     func(c *cluster) { c.staleDeployment = true },
		"same server":               func(c *cluster) { c.secondNode = "one" },
		"different images":          func(c *cluster) { c.secondImage = "khoist@sha256:b" },
		"budget refuses":            func(c *cluster) { c.allowed = 0 },
		"budget refuses later":      func(c *cluster) { c.unsafeFromRead = 2 },
		"old budget status":         func(c *cluster) { c.staleBudget = true },
		"release not ready":         func(c *cluster) { c.releaseReady = "False" },
		"release in progress":       func(c *cluster) { c.reconciling = "True" },
		"old release status":        func(c *cluster) { c.staleRelease = true },
		"unexpected hostname":       func(c *cluster) { c.host = "example.test" },
		"hostname with a path":      func(c *cluster) { c.host = "harbour-data.example.test/x" },
		"it does not answer": func(c *cluster) {
			c.answer = func(time.Duration, bool, string) (int, string) { return 503, "" }
		},
		"changing answers": func(c *cluster) {
			c.answer = func(time.Duration, bool, string) (int, string) { calls++; return 200, fmt.Sprint(calls) }
		},
		"it fails at the pace of the test": func(c *cluster) {
			c.answer = func(time.Duration, bool, string) (int, string) {
				if time.Since(c.start) > 15*time.Second {
					return 429, ""
				}
				return 200, "same"
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := fresh()
			change(c)
			if out, err := c.run(t, "prove", 0); err == nil || len(c.evictions) != 0 {
				t.Fatalf("err=%v evictions=%v out=%s", err, c.evictions, out)
			}
		})
	}
}

func TestProveReportsWhatWentWrong(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*cluster)
		want   string
	}{
		"refused eviction": {func(c *cluster) { c.refuse = true }, "run observe before"},
		// This outage falls between two readings of the cluster.
		"short outage": {func(c *cluster) {
			c.answer = during(900*time.Millisecond, 2500*time.Millisecond, 503, "")
		}, "visitors noticed"},
		"outage in the calm period": {func(c *cluster) {
			c.answer = during(time.Minute, 62*time.Second, 503, "")
		}, "visitors noticed"},
		"one different answer": {func(c *cluster) {
			c.answer = during(time.Second, time.Second+pace, 200, "other")
		}, "different answers"},
		"slow recovery":             {func(c *cluster) { c.returnsAfter = expectedRecovery + 10*time.Second }, "longer than"},
		"no recovery":               {func(c *cluster) { c.returnsAfter = time.Hour }, "do not remove the other one"},
		"release ran":               {func(c *cluster) { c.newImage = "khoist@sha256:b" }, "another image"},
		"slow answers":              {func(c *cluster) { c.slowAnswers = true }, "visitors noticed"},
		"the new copy was replaced": {func(c *cluster) { c.thirdAfter = time.Minute }, "replaced again"},
		"the new copy did not stay ready": {func(c *cluster) {
			c.unreadyFrom, c.unreadyTo = 30*time.Second, 190*time.Second
		}, "did not stay ready"},
		"the other copy went too": {func(c *cluster) { c.secondUID = "uid-d" }, "other copy was replaced"},
	} {
		t.Run(name, func(t *testing.T) {
			c := fresh()
			test.change(c)
			out, err := c.run(t, "prove", 0)
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(out, "PROVED") {
				t.Fatalf("err=%v out=%s", err, out)
			}
			if len(c.evictions) != 1 || !strings.Contains(out, " requests: ") {
				t.Fatalf("evictions=%v out=%s", c.evictions, out)
			}
		})
	}
}

func TestProveAcceptsWhatVisitorsWouldNotNotice(t *testing.T) {
	for name, change := range map[string]func(*cluster){
		"a blip under a second":   func(c *cluster) { c.answer = during(time.Second, 1600*time.Millisecond, 503, "") },
		"failed cluster readings": func(c *cluster) { c.podReadFails = 10 * time.Second },
		"some failed readings":    func(c *cluster) { c.calmReadFail = true },
		"both on one server":      func(c *cluster) { c.newNode = "two" },
	} {
		t.Run(name, func(t *testing.T) {
			c := fresh()
			change(c)
			if out, err := c.run(t, "prove", 0); !proved(out, err) {
				t.Fatalf("err=%v out=%s", err, out)
			}
		})
	}
}

// Right after the eviction the cluster can still show the old, healthy picture,
// and then the removed copy while it shuts down.
func TestProveWaitsForTheNewCopy(t *testing.T) {
	for name, stale := range map[string]time.Duration{"old picture": 10 * time.Second, "shutting down": 0} {
		t.Run(name, func(t *testing.T) {
			c := fresh()
			c.staleFor = stale
			if stale == 0 {
				c.ready = 2
			}
			out, err := c.run(t, "prove", 0)
			if !proved(out, err) || !strings.Contains(out, "ready again after 22s") && !strings.Contains(out, "ready again after 23s") {
				t.Fatalf("err=%v out=%s", err, out)
			}
		})
	}
}

func TestTerminatingCopyDoesNotCount(t *testing.T) {
	c := fresh()
	c.evictedAt = time.Now()
	c.staleFor, c.returnsAfter, c.ready = 0, time.Hour, 2
	w := &world{out: &bytes.Buffer{}, kubectl: func(ctx context.Context, in string, args ...string) ([]byte, error) {
		if args[1] == "deployment" { // an old status that still says two of two
			return fresh().kubectl(ctx, in, args...)
		}
		return c.kubectl(ctx, in, args...)
	}}
	if pods, err := w.healthy(t.Context()); err == nil {
		t.Fatalf("a copy that shuts down was counted: %v", pods)
	}
}

func TestCancellationNeverProves(t *testing.T) {
	for name, test := range map[string]struct {
		after     time.Duration
		evictions int
	}{
		"while learning":      {4 * time.Second, 0},
		"while warming up":    {20 * time.Second, 0},
		"before the eviction": {31 * time.Second, 0},
		"while waiting":       {45 * time.Second, 1},
		"in the calm period":  {2 * time.Minute, 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := fresh()
			out, err := c.run(t, "prove", test.after)
			if name == "while waiting" && (err == nil || !strings.Contains(err.Error(), "still replaces the copy")) {
				t.Fatalf("it went on waiting: %v", err)
			}
			if !errors.Is(err, context.DeadlineExceeded) || len(c.evictions) != test.evictions || strings.Contains(out, "PROVED") {
				t.Fatalf("err=%v evictions=%v out=%s", err, c.evictions, out)
			}
		})
	}
}

func TestLearnRefusesChangingAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		v := &visitor{w: &world{fetch: func(context.Context, string) (int, []byte, error) {
			calls++
			return 200, fmt.Append(nil, calls), nil
		}}}
		if err := v.learn(t.Context()); err == nil || !strings.Contains(err.Error(), "changing answers") {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestVerdictNeedsSteadyRequests(t *testing.T) {
	for name, v := range map[string]*visitor{
		"no requests":  {},
		"a long pause": {sent: 100, longestPause: longestPause + time.Millisecond},
	} {
		if err := v.verdict(allowedOutage); err == nil || !strings.Contains(err.Error(), "not measured") {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	if err := (&visitor{sent: 100, longestPause: longestPause}).verdict(0); err != nil {
		t.Error(err)
	}
}

func TestFetchRefusesAnAnswerItCannotCompareWhole(t *testing.T) {
	size := maxBody
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, size))
	}))
	defer server.Close()
	if status, body, err := fetch(t.Context(), server.URL); err != nil || status != 200 || len(body) != maxBody {
		t.Fatalf("status=%d length=%d err=%v", status, len(body), err)
	}
	size++
	if _, _, err := fetch(t.Context(), server.URL); err == nil {
		t.Fatal("a longer answer was accepted")
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v88/github"
)

var fixtureInstallationToken = "ghs_" + strings.Repeat("x", 516)

// Exercise the actual SDK through a fake HTTP transport. The fixture never
// uses the real broker or publisher identity.
type fakeGitHubHTTP struct {
	comments                                                    []map[string]any
	mu                                                          sync.Mutex
	issues                                                      []map[string]any
	posts, scopeReads                                           int
	failRepoReads                                               int
	scopeStatus, postStatus                                     int
	scopeHeaders                                                http.Header
	extraRepository, wrongOwner, privateRepo, missingVisibility bool
	copyMarker, onlyForeign, duplicateBot                       bool
	commitThenTimeout                                           bool
	listLags                                                    bool
	newIssue                                                    string // what is wrong with an issue once it is created
	unsafeRequest                                               bool
}

func jsonResponse(req *http.Request, status int, value any) *http.Response {
	b, _ := json.Marshal(value)
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b))), Request: req}
}
func (f *fakeGitHubHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.URL.Host != "api.github.com" || req.URL.Scheme != "https" {
		f.unsafeRequest = true
		return nil, errors.New("private-canary")
	}
	path := req.URL.Path
	if req.Header.Get("Authorization") != "Bearer "+fixtureInstallationToken {
		f.unsafeRequest = true
		return jsonResponse(req, 401, map[string]string{"message": "private-canary"}), nil
	}
	switch {
	case path == "/installation/repositories" && req.Method == "GET":
		f.scopeReads++
		if f.scopeStatus != 0 {
			resp := jsonResponse(req, f.scopeStatus, map[string]string{"message": "private-canary"})
			for name, values := range f.scopeHeaders {
				for _, value := range values {
					resp.Header.Add(name, value)
				}
			}
			return resp, nil
		}
		repositories := []any{f.repository()}
		if f.extraRepository {
			repositories = append(repositories, map[string]any{"id": 1})
		}
		return jsonResponse(req, 200, map[string]any{"total_count": len(repositories), "repositories": repositories}), nil
	case path == "/repos/"+repositoryOwner+"/"+repositoryName:
		if f.failRepoReads > 0 {
			f.failRepoReads--
			return jsonResponse(req, 503, map[string]string{"message": "private-canary"}), nil
		}
		return jsonResponse(req, 200, f.repository()), nil
	case path == "/repos/"+repositoryOwner+"/"+repositoryName+"/issues" && req.Method == "POST":
		f.posts++
		if f.postStatus != 0 {
			return jsonResponse(req, f.postStatus, map[string]string{"message": "private-canary"}), nil
		}
		var body map[string]any
		if json.NewDecoder(req.Body).Decode(&body) != nil || len(body) != 3 || body["title"] != routes["cnpg-degraded"] || body["type"] != "Bug" {
			f.unsafeRequest = true
			return jsonResponse(req, 400, map[string]string{"message": "private-canary"}), nil
		}
		body["number"] = len(f.issues) + 1
		body["type"] = map[string]any{"id": 1, "name": "Bug"}
		body["state"] = "open"
		body["user"] = botUser()
		f.issues = append(f.issues, body)
		switch f.newIssue {
		case "changed text":
			body["body"] = "changed"
		case "another author":
			body["user"] = map[string]any{"id": 9, "login": "untrusted-contributor", "type": "User"}
		}
		if f.commitThenTimeout {
			return nil, errors.New("private-canary timeout after commit")
		}
		return jsonResponse(req, 201, body), nil
	case path == "/repos/"+repositoryOwner+"/"+repositoryName+"/issues" && req.Method == "GET":
		var result []map[string]any
		if !f.onlyForeign && !f.listLags {
			result = append(result, f.issues...)
		}
		if (f.copyMarker || f.onlyForeign) && len(f.issues) > 0 {
			result = append(result, map[string]any{"number": 800, "body": f.issues[0]["body"], "user": map[string]any{"id": 9, "login": "untrusted-contributor", "type": "User"}})
		}
		if f.duplicateBot && len(f.issues) > 0 {
			result = append(result, map[string]any{"number": 801, "body": f.issues[0]["body"], "user": botUser()})
		}
		return jsonResponse(req, 200, result), nil
	case strings.HasPrefix(path, "/repos/"+repositoryOwner+"/"+repositoryName+"/issues/"):
		parts := strings.Split(strings.TrimPrefix(path, "/repos/"+repositoryOwner+"/"+repositoryName+"/issues/"), "/")
		number, err := strconv.Atoi(parts[0])
		if err != nil || number <= 0 || number > len(f.issues) || f.onlyForeign || f.newIssue == "missing" {
			return jsonResponse(req, 404, map[string]string{"message": "missing fixture issue"}), nil
		}
		if len(parts) == 1 && req.Method == "GET" {
			return jsonResponse(req, 200, f.issues[number-1]), nil
		}
		if len(parts) == 2 && parts[1] == "comments" {
			if req.Method == "POST" {
				f.posts++
				if f.postStatus != 0 {
					return jsonResponse(req, f.postStatus, map[string]string{"message": "private-canary"}), nil
				}
				var body map[string]any
				if json.NewDecoder(req.Body).Decode(&body) != nil || len(body) != 1 {
					f.unsafeRequest = true
					return jsonResponse(req, 400, map[string]string{"message": "private-canary"}), nil
				}
				body["id"] = len(f.comments) + 1
				body["user"] = botUser()
				body["fixture_issue"] = number
				f.comments = append(f.comments, body)
				if f.commitThenTimeout {
					return nil, errors.New("private-canary timeout after comment commit")
				}
				return jsonResponse(req, 201, body), nil
			}
			var result []map[string]any
			for _, c := range f.comments {
				if c["fixture_issue"] == number {
					result = append(result, c)
				}
			}
			return jsonResponse(req, 200, result), nil
		}
		f.unsafeRequest = true
		return jsonResponse(req, 404, map[string]string{"message": "private-canary"}), nil
	default:
		f.unsafeRequest = true
		return jsonResponse(req, 404, map[string]string{"message": "private-canary"}), nil
	}
}

func TestSDKCommentTimeoutReconcilesWithoutDuplicate(t *testing.T) {
	f := &fakeGitHubHTTP{}
	now := func() time.Time { return fixtureTime.Add(30 * time.Minute) }
	p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
	if err := p.run(context.Background(), ptr(eventAt("firing", 0))); err != nil {
		t.Fatal(err)
	}
	f.commitThenTimeout = true
	if err := p.run(context.Background(), ptr(eventAt("healthy", 1))); !errors.Is(err, errAmbiguous) || err.Error() != errAmbiguous.Error() {
		t.Fatal("an unconfirmed comment must keep its fixed reconciliation diagnostic")
	}
	f.commitThenTimeout = false
	p.api = testRemote(t, f, now)
	if err := p.run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	s, err := readJournal(p.dir)
	if err != nil {
		t.Fatal(err)
	}
	if f.posts != 2 || len(f.issues) != 1 || len(f.comments) != 1 || len(s.Receipts) != 2 || s.Receipts[1].Comment != 1 {
		t.Fatal("comment was lost or repeated")
	}
}

func TestSDKExpiredTokenRefusalRetainsOperationForNewInvocation(t *testing.T) {
	f := &fakeGitHubHTTP{postStatus: 401}
	clock := fixtureTime.Add(30 * time.Minute)
	now := func() time.Time { return clock }
	p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
	var retry *retryError
	if err := p.run(context.Background(), ptr(eventAt("firing", 0))); !errors.As(err, &retry) ||
		err.Error() != "alert publication deferred: GitHub authentication was refused" || !retry.after.Equal(clock.Add(5*time.Minute)) {
		t.Fatal("a refused write must keep its typed authentication diagnostic and retry deadline")
	}
	if len(f.issues) != 0 {
		t.Fatal("refused request created an issue")
	}
	f.postStatus = 0
	clock = clock.Add(6 * time.Minute)
	p.api = testRemote(t, f, now)
	if err := p.run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if f.scopeReads != 3 || f.posts != 2 || len(f.issues) != 1 {
		t.Fatalf("expired authentication was not renewed safely, scope reads=%d, writes=%d, issues=%d", f.scopeReads, f.posts, len(f.issues))
	}
}
func (f *fakeGitHubHTTP) repository() map[string]any {
	owner := repositoryOwner
	if f.wrongOwner {
		owner = "untrusted-owner"
	}
	r := map[string]any{"id": repositoryID, "name": repositoryName, "full_name": repositoryOwner + "/" + repositoryName, "owner": map[string]any{"login": owner}, "private": f.privateRepo, "archived": false, "has_issues": true}
	if f.missingVisibility {
		delete(r, "private")
	}
	return r
}
func botUser() map[string]any {
	return map[string]any{"id": 185060876, "login": "botantler-1[bot]", "type": "Bot"}
}
func testRemote(t *testing.T, server *fakeGitHubHTTP, now func() time.Time) *githubRemote {
	t.Helper()
	remote, err := newGitHubRemote(fixtureInstallationToken, server)
	if err != nil {
		t.Fatal(err)
	}
	remote.now = now
	return remote
}
func TestNativeSDKBrokerTokenAndReceipt(t *testing.T) {
	f := &fakeGitHubHTTP{}
	now := func() time.Time { return fixtureTime.Add(30 * time.Minute) }
	p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
	if err := p.run(context.Background(), ptr(eventAt("firing", 0))); err != nil {
		t.Fatal(err)
	}
	s, err := readJournal(p.dir)
	if err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.scopeReads != 2 || f.unsafeRequest || len(s.Receipts) != 1 || len(s.Pending) != 0 {
		t.Fatalf("broker token scope and receipt were not verified, scope reads=%d, writes=%d, receipts=%d", f.scopeReads, f.posts, len(s.Receipts))
	}
}
func TestPreWriteReadFailureRemainsDefinitelyUnsent(t *testing.T) {
	f := &fakeGitHubHTTP{failRepoReads: 1}
	clock := fixtureTime.Add(30 * time.Minute)
	now := func() time.Time { return clock }
	dir := t.TempDir() + "/state"
	p := publisher{dir: dir, api: testRemote(t, f, now), now: now}
	err := p.run(context.Background(), ptr(eventAt("firing", 0)))
	if !errors.As(err, new(*retryError)) {
		t.Fatal(err)
	}
	s, err := readJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if f.posts != 0 || len(s.Pending) != 1 || s.Pending[0].Sent {
		t.Fatal("a failed read was treated as a possible POST")
	}
	clock = clock.Add(6 * time.Minute)
	p.api = testRemote(t, f, now)
	if err = p.run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 {
		t.Fatal("unsent operation did not retry exactly once")
	}
}
func TestTokenScopeReadsRetryWithoutPublishingOrLeaking(t *testing.T) {
	const (
		deferred       = "alert publication deferred"
		authentication = deferred + ": GitHub authentication was refused"
		forbidden      = deferred + ": GitHub refused publication"
		rateLimited    = deferred + ": GitHub rate limit"
		unavailable    = deferred + ": publication read could not be confirmed"
		scheduled      = deferred + ": retry scheduled"
	)
	started := fixtureTime.Add(30 * time.Minute)
	reset := strconv.FormatInt(started.Add(15*time.Minute).Unix(), 10)
	for _, tc := range []struct {
		name, diagnostic string
		status           int
		headers          http.Header
		delay            time.Duration
	}{
		{"unauthorized", authentication, http.StatusUnauthorized, http.Header{"Retry-After": {"600"}}, 10 * time.Minute},
		{"forbidden", forbidden, http.StatusForbidden, nil, 5 * time.Minute},
		{"forbidden with quota left", forbidden, http.StatusForbidden, http.Header{"X-RateLimit-Remaining": {"1"}, "X-RateLimit-Reset": {reset}}, 15 * time.Minute},
		{"too many requests", rateLimited, http.StatusTooManyRequests, nil, 5 * time.Minute},
		{"retry after", rateLimited, http.StatusForbidden, http.Header{"Retry-After": {"420"}}, 7 * time.Minute},
		{"exhausted quota", rateLimited, http.StatusForbidden, http.Header{"X-RateLimit-Remaining": {"0"}, "X-RateLimit-Reset": {reset}}, 15 * time.Minute},
		{"unavailable", unavailable, http.StatusServiceUnavailable, http.Header{"Retry-After": {"600"}}, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGitHubHTTP{scopeStatus: tc.status, scopeHeaders: tc.headers}
			clock := started
			now := func() time.Time { return clock }
			p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
			err := p.run(context.Background(), ptr(eventAt("firing", 0)))
			var retry *retryError
			deadline := started.Add(tc.delay)
			if !errors.As(err, &retry) || err.Error() != tc.diagnostic || !retry.after.Equal(deadline) || f.posts != 0 {
				t.Fatal("scope read failure was not safely deferred")
			}
			f.scopeStatus = 0
			clock = deadline.Add(-time.Second)
			reads := f.scopeReads
			if err = p.run(context.Background(), nil); !errors.As(err, &retry) || err.Error() != scheduled ||
				!retry.after.Equal(deadline) || f.posts != 0 || f.scopeReads != reads {
				t.Fatal("a pending retry must keep its deadline without making requests or guessing the cause")
			}
			clock = deadline.Add(time.Second)
			p.api = testRemote(t, f, now)
			if err = p.run(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			if f.posts != 1 {
				t.Fatal("deferred scope check lost or repeated publication")
			}
		})
	}
}
func TestScopeAndVisibilityMismatchPreventAllPosts(t *testing.T) {
	for name, f := range map[string]*fakeGitHubHTTP{"extra-repository": {extraRepository: true}, "wrong-owner": {wrongOwner: true}, "private": {privateRepo: true}, "unknown-visibility": {missingVisibility: true}} {
		t.Run(name, func(t *testing.T) {
			now := func() time.Time { return fixtureTime.Add(30 * time.Minute) }
			p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
			if err := p.run(context.Background(), ptr(eventAt("firing", 0))); !errors.Is(err, errQuarantined) {
				t.Fatal("unsafe target accepted", err)
			}
			if f.posts != 0 {
				t.Fatal("unsafe target was published")
			}
		})
	}
}

// On 24 December 2026 both runs that opened an issue failed: GitHub's list did
// not show the new issue yet, and only the next run could confirm it (#7969).
func TestANewIssueIsConfirmedWhileTheListLags(t *testing.T) {
	f := &fakeGitHubHTTP{listLags: true}
	now := func() time.Time { return fixtureTime.Add(30 * time.Minute) }
	p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
	if err := p.run(context.Background(), ptr(eventAt("firing", 0))); err != nil {
		t.Fatal(err)
	}
	s, err := readJournal(p.dir)
	if err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || len(s.Receipts) != 1 || s.Receipts[0].Issue != 1 || len(s.Pending) != 0 || f.unsafeRequest {
		t.Fatal("the new issue was not confirmed in the same run")
	}
}

// The number from our own write is only where to look: an issue with another text or author is
// never a receipt, and one that is still missing stays unconfirmed for the next run.
func TestANewIssueThatDoesNotMatchIsNoReceipt(t *testing.T) {
	for problem, want := range map[string]error{
		"changed text":   errQuarantined,
		"another author": errQuarantined,
		"missing":        errAmbiguous,
	} {
		t.Run(problem, func(t *testing.T) {
			f := &fakeGitHubHTTP{listLags: true, newIssue: problem}
			now := func() time.Time { return fixtureTime.Add(30 * time.Minute) }
			p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
			if err := p.run(context.Background(), ptr(eventAt("firing", 0))); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}

// An issue this run opened for another alert says nothing about this one.
func TestANewIssueBelongsToItsOwnOperation(t *testing.T) {
	f := &fakeGitHubHTTP{listLags: true}
	remote := testRemote(t, f, func() time.Time { return fixtureTime })
	remote.verified = true
	remote.created.operation, remote.created.number = "another operation", 1
	f.issues = append(f.issues, map[string]any{"number": 1, "body": "another alert", "user": botUser()})
	got, err := remote.find(context.Background(), operation{ID: "this operation"})
	if err != nil || got != (receipt{}) {
		t.Fatalf("got %v, %v; want no receipt and no error", got, err)
	}
}

func TestCopiedPublicMarkersHaveNoAuthority(t *testing.T) {
	for _, onlyForeign := range []bool{false, true} {
		t.Run(strconv.FormatBool(onlyForeign), func(t *testing.T) {
			f := &fakeGitHubHTTP{copyMarker: true, onlyForeign: onlyForeign, commitThenTimeout: true}
			now := func() time.Time { return fixtureTime.Add(30 * time.Minute) }
			p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
			if err := p.run(context.Background(), ptr(eventAt("firing", 0))); !errors.Is(err, errAmbiguous) {
				t.Fatal(err)
			}
			f.commitThenTimeout = false
			p.api = testRemote(t, f, now)
			err := p.run(context.Background(), nil)
			if onlyForeign {
				if !errors.Is(err, errAmbiguous) {
					t.Fatal("foreign marker became a receipt", err)
				}
			} else if err != nil {
				t.Fatal("foreign marker blocked a legitimate receipt", err)
			}
			if f.posts != 1 {
				t.Fatal("copied marker caused another POST")
			}
		})
	}
}
func TestDuplicateAuthenticatedMarkersRequireReconciliation(t *testing.T) {
	f := &fakeGitHubHTTP{duplicateBot: true}
	now := func() time.Time { return fixtureTime.Add(30 * time.Minute) }
	p := publisher{dir: t.TempDir() + "/state", api: testRemote(t, f, now), now: now}
	if err := p.run(context.Background(), ptr(eventAt("firing", 0))); !errors.Is(err, errQuarantined) {
		t.Fatal("duplicate bot receipts were accepted", err)
	}
}

func TestBrokerReceiptActors(t *testing.T) {
	for _, test := range []struct {
		name string
		id   int64
		kind string
		want bool
	}{
		{"botantler-1[bot]", 185060876, "Bot", true},
		{"botantler-2[bot]", 296234498, "Bot", true},
		{"botantler-1[bot]", 296234498, "Bot", false},
		{"botantler-2[bot]", 296234498, "User", false},
		{"provider-upjet-github[bot]", 159719236, "Bot", false},
	} {
		user := &github.User{Login: github.Ptr(test.name), ID: github.Ptr(test.id), Type: github.Ptr(test.kind)}
		issue := &github.Issue{Number: github.Ptr(1), User: user}
		comment := &github.IssueComment{ID: github.Ptr(int64(1)), User: user}
		if trustedIssue(issue) != test.want || trustedComment(comment) != test.want {
			t.Errorf("unexpected receipt authority for %s, %d, %s", test.name, test.id, test.kind)
		}
	}
}

func TestBrokerCredentialStaysOnReviewedEndpoints(t *testing.T) {
	fixture := &fakeGitHubHTTP{}
	transport := scopedTransport{base: fixture, token: fixtureInstallationToken}
	for _, test := range []struct {
		method, target string
	}{
		{http.MethodGet, "https://api.example.invalid/installation/repositories"},
		{http.MethodGet, "https://api.github.com/repos/devantler-tech/another-repo"},
		{http.MethodGet, "https://api.github.com" + repositoryAPI + "/actions/runs"},
		{http.MethodPost, "https://api.github.com" + repositoryAPI + "/issues/1"},
		{http.MethodPost, "https://api.github.com" + repositoryAPI + "/issues/%31/comments"},
		{http.MethodPatch, "https://api.github.com" + repositoryAPI + "/issues/1/comments"},
	} {
		request, err := http.NewRequest(test.method, test.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := transport.RoundTrip(request); resp != nil || !errors.Is(err, errQuarantined) {
			t.Errorf("passed an unreviewed route to the transport: %s %s", test.method, test.target)
		}
	}
	if fixture.unsafeRequest || fixture.posts != 0 || fixture.scopeReads != 0 {
		t.Fatal("an unreviewed request reached the underlying transport")
	}
}

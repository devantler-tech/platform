package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
)

const (
	repositoryOwner       = "devantler-tech"
	repositoryName        = "platform"
	repositoryID    int64 = 494599576
	repositoryAPI         = "/repos/" + repositoryOwner + "/" + repositoryName
	maxTokenBytes         = 1024
)

var installationTokenPattern = regexp.MustCompile(`\Aghs_[A-Za-z0-9._-]{20,}\z`)
var issueEndpoint = regexp.MustCompile(`\A` + repositoryAPI + `/issues(/[1-9][0-9]*(/comments)?)?\z`)

func validInstallationToken(token string) bool {
	return len(token) <= maxTokenBytes && installationTokenPattern.MatchString(token)
}

type scopedTransport struct {
	token string
	base  http.RoundTripper
}

func (t *scopedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !allowsPublisherRequest(req) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errQuarantined
	}
	// Scope verification and writes must use the same token for this invocation.
	request := req.Clone(req.Context())
	request.Header.Set("Authorization", "Bearer "+t.token)
	resp, err := t.base.RoundTrip(request)
	if resp != nil && resp.Body != nil {
		resp.Body = &boundedBody{Reader: io.LimitReader(resp.Body, 8*1024*1024), closer: resp.Body}
	}
	return resp, err
}

func allowsPublisherRequest(req *http.Request) bool {
	u := req.URL
	if u.Scheme != "https" || u.Host != "api.github.com" || u.User != nil || u.Opaque != "" ||
		u.RawPath != "" || (req.Host != "" && req.Host != "api.github.com") {
		return false
	}
	switch req.Method {
	case http.MethodGet:
		return u.Path == "/installation/repositories" || u.Path == repositoryAPI || issueEndpoint.MatchString(u.Path)
	case http.MethodPost:
		return u.Path == repositoryAPI+"/issues" ||
			(issueEndpoint.MatchString(u.Path) && strings.HasSuffix(u.Path, "/comments"))
	default:
		return false
	}
}

type boundedBody struct {
	io.Reader
	closer io.Closer
}

func (b *boundedBody) Close() error { return b.closer.Close() }

type githubRemote struct {
	client   *github.Client
	now      func() time.Time
	verified bool
	// created is the issue this run opened for one operation. GitHub's issue list
	// can lag behind a new issue, so find reads that issue directly.
	created struct {
		operation string
		number    int
	}
}

func newGitHubRemote(token string, base http.RoundTripper) (*githubRemote, error) {
	if !validInstallationToken(token) {
		return nil, errQuarantined
	}
	if base == nil {
		defaultTransport, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, errQuarantined
		}
		direct := defaultTransport.Clone()
		direct.Proxy = nil
		base = direct
	}
	client, err := github.NewClient(github.WithHTTPClient(&http.Client{
		Transport: &scopedTransport{token: token, base: base}, Timeout: 15 * time.Second, CheckRedirect: noRedirect,
	}))
	if err != nil {
		return nil, errQuarantined
	}
	return &githubRemote{client: client, now: time.Now}, nil
}
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (a *githubRemote) verify(ctx context.Context) error {
	a.verified = false
	repos, response, err := a.client.Apps.ListRepos(ctx, &github.ListOptions{PerPage: 2})
	if err != nil {
		return a.apiError(err, false)
	}
	if repos == nil || repos.GetTotalCount() != 1 || len(repos.Repositories) != 1 || response == nil || response.NextPage != 0 ||
		!isPublisherRepository(repos.Repositories[0]) {
		return errQuarantined
	}
	r, _, err := a.client.Repositories.Get(ctx, repositoryOwner, repositoryName)
	if err != nil {
		return a.apiError(err, false)
	}
	if !isPublisherRepository(r) || r.Archived == nil || r.HasIssues == nil || r.GetArchived() || !r.GetHasIssues() {
		return errQuarantined
	}
	a.verified = true
	return nil
}
func isPublisherRepository(r *github.Repository) bool {
	return r != nil && r.GetID() == repositoryID && r.GetFullName() == repositoryOwner+"/"+repositoryName &&
		r.GetOwner().GetLogin() == repositoryOwner && r.Private != nil && !r.GetPrivate()
}
func trustedPublisher(user *github.User) bool {
	return user.GetType() == "Bot" &&
		((user.GetID() == 185060876 && user.GetLogin() == "botantler-1[bot]") ||
			(user.GetID() == 296234498 && user.GetLogin() == "botantler-2[bot]"))
}
func trustedIssue(i *github.Issue) bool {
	return i != nil && !i.IsPullRequest() && i.GetNumber() > 0 && trustedPublisher(i.GetUser())
}
func trustedComment(c *github.IssueComment) bool {
	return c != nil && c.GetID() > 0 && trustedPublisher(c.GetUser())
}
func (a *githubRemote) isOpen(ctx context.Context, number int) (bool, error) {
	i, _, err := a.client.Issues.Get(ctx, repositoryOwner, repositoryName, number)
	if err != nil {
		return false, a.apiError(err, false)
	}
	if !trustedIssue(i) || i.GetNumber() != number || (i.GetState() != "open" && i.GetState() != "closed") {
		return false, errQuarantined
	}
	return i.GetState() == "open", nil
}

func (a *githubRemote) find(ctx context.Context, op operation) (receipt, error) {
	var result receipt
	since := op.CreatedAt.Add(-5 * time.Minute)
	for page := 1; page <= 20; page++ {
		var response *github.Response
		var err error
		if op.Issue == 0 {
			var issues []*github.Issue
			issues, response, err = a.client.Issues.ListByRepo(ctx, repositoryOwner, repositoryName, &github.IssueListByRepoOptions{State: "all", Sort: "created", Direction: "desc", Since: since, ListOptions: github.ListOptions{Page: page, PerPage: 50}})
			if err == nil {
				for _, i := range issues {
					if trustedIssue(i) && strings.Contains(i.GetBody(), op.marker()) {
						if result.Issue != 0 || i.GetBody() != op.body() {
							return receipt{}, errQuarantined
						}
						result = receipt{Issue: i.GetNumber()}
					}
				}
			}
		} else {
			var comments []*github.IssueComment
			comments, response, err = a.client.Issues.ListComments(ctx, repositoryOwner, repositoryName, op.Issue, &github.IssueListCommentsOptions{Since: &since, ListOptions: github.ListOptions{Page: page, PerPage: 50}})
			if err == nil {
				for _, c := range comments {
					if trustedComment(c) && strings.Contains(c.GetBody(), op.marker()) {
						if result.Issue != 0 || c.GetBody() != op.body() {
							return receipt{}, errQuarantined
						}
						result = receipt{Issue: op.Issue, Comment: int(c.GetID())}
					}
				}
			}
		}
		if err != nil {
			return receipt{}, a.apiError(err, false)
		}
		if response == nil {
			return receipt{}, errQuarantined
		}
		if response.NextPage == 0 {
			if result.Issue == 0 && op.Issue == 0 && a.created.number > 0 && a.created.operation == op.ID {
				return a.findCreated(ctx, op)
			}
			return result, nil
		}
		if response.NextPage != page+1 {
			return receipt{}, errQuarantined
		}
	}
	return receipt{}, errQuarantined
}

// findCreated reads the issue this run just opened. The number is only where to
// look: the author and the exact body still have to match.
func (a *githubRemote) findCreated(ctx context.Context, op operation) (receipt, error) {
	i, _, err := a.client.Issues.Get(ctx, repositoryOwner, repositoryName, a.created.number)
	var missing *github.ErrorResponse
	if errors.As(err, &missing) && missing.Response != nil && missing.Response.StatusCode == http.StatusNotFound {
		return receipt{}, nil // still unconfirmed; the next run reconciles it
	}
	if err != nil {
		return receipt{}, a.apiError(err, false)
	}
	if !trustedIssue(i) || i.GetNumber() != a.created.number || i.GetBody() != op.body() {
		return receipt{}, errQuarantined
	}
	return receipt{Issue: i.GetNumber()}, nil
}

func (a *githubRemote) write(ctx context.Context, op operation) error {
	// The engine verifies identity before committing Sent=true. No pre-write
	// GET belongs after that commit: its failure cannot make an unsent POST
	// ambiguous. Consume the preceding verification once.
	if !a.verified {
		return errQuarantined
	}
	a.verified = false
	var response *github.Response
	var err error
	if op.Issue == 0 {
		var issue *github.Issue
		issue, response, err = a.client.Issues.Create(ctx, repositoryOwner, repositoryName, &github.IssueRequest{Title: github.Ptr(routes[op.Route]), Body: github.Ptr(op.body()), Type: github.Ptr("Bug")})
		if err == nil {
			a.created.operation, a.created.number = op.ID, issue.GetNumber()
		}
	} else {
		_, response, err = a.client.Issues.CreateComment(ctx, repositoryOwner, repositoryName, op.Issue, &github.IssueComment{Body: github.Ptr(op.body())})
	}
	if err != nil {
		return a.apiError(err, true)
	}
	if response == nil || response.StatusCode != http.StatusCreated {
		return errAmbiguous
	}
	return nil
}
func (a *githubRemote) apiError(err error, writing bool) error {
	if errors.Is(err, errQuarantined) {
		return errQuarantined
	}
	var response *github.ErrorResponse
	var rate *github.RateLimitError
	var abuse *github.AbuseRateLimitError
	status := 0
	var headers http.Header
	if errors.As(err, &response) && response.Response != nil {
		status = response.Response.StatusCode
		headers = response.Response.Header
	}
	if errors.As(err, &rate) {
		status = 403
		if rate.Response != nil {
			headers = rate.Response.Header
		}
	}
	if errors.As(err, &abuse) {
		status = 429
		if abuse.Response != nil {
			headers = abuse.Response.Header
		}
	}
	if status == 401 || status == 403 || status == 429 {
		now := a.now()
		_, hinted := retryAfter(headers, now)
		reason := retryRefused
		switch {
		case status == 401:
			reason = retryAuthentication
		case status == 429 || rate != nil || abuse != nil || hinted || headers.Get("X-RateLimit-Remaining") == "0":
			reason = retryRateLimit
		}
		return &retryError{after: retryDeadline(headers, now), reason: reason}
	}
	if status > 0 && status < 500 {
		return errQuarantined
	}
	if writing {
		return errAmbiguous
	}
	return errors.New("alert GitHub read is unavailable")
}

func retryAfter(headers http.Header, now time.Time) (time.Time, bool) {
	if seconds, err := strconv.Atoi(headers.Get("Retry-After")); err == nil && seconds > 0 {
		return now.Add(time.Duration(min(seconds, 3600)) * time.Second), true
	}
	if date, err := http.ParseTime(headers.Get("Retry-After")); err == nil && date.After(now) {
		return date, true
	}
	return time.Time{}, false
}

func retryDeadline(headers http.Header, now time.Time) time.Time {
	after, valid := retryAfter(headers, now)
	if !valid {
		after = now.Add(5 * time.Minute)
	}
	if reset, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		candidate := time.Unix(reset, 0)
		if candidate.After(after) {
			after = candidate
		}
	}
	if after.After(now.Add(time.Hour)) {
		after = now.Add(time.Hour)
	}
	return after
}

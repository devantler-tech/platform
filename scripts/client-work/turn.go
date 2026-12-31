// Package clientwork binds one trusted caller to a portal lease. It has no
// main, scheduler, agent selection, credential source or default transport.
package clientwork

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v88/github"
)

// Lease is the routing subset of workerapi.Lease. Never use titles, notes,
// customer text or operator instructions to select a destination.
type Lease struct {
	Item, Class, Repository string
	Fence, Event            int64
	Expires, TurnEnds       time.Time
}

// Approval comes from an independent review of this specific request. The
// repository ID, name and starting commit must come from trusted inventory.
type Approval struct {
	Item, Class, Repository string
	RepositoryID            int64
	Commit                  string
	Pull                    int // Zero starts a draft. Otherwise Commit must be that draft’s reviewed head.
}

// Installation is supplied only by the trusted caller after verifying the
// broker's grant, expiry and COMPLETE installation repository listing.
// Only its transport holds a token. Nothing here requests or stores one.
type Installation struct {
	RepositoryIDs []int64
	FullName      string
	Permissions   map[string]string
	Issued, Until time.Time
	Transport     http.RoundTripper
}

var (
	errClosed = errors.New("client turn refused")
	itemID    = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	repoName  = regexp.MustCompile(`^devantler-tech/[a-z0-9][a-z0-9._-]{0,99}$`)
	sha       = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

func (l Lease) valid(now time.Time) bool {
	return itemID.MatchString(l.Item) && (l.Class == "maintenance" || l.Class == "project" || l.Class == "pace") &&
		l.Fence > 0 && l.Event >= 0 && l.Expires.After(now) && !l.Expires.After(l.TurnEnds) &&
		l.Expires.Sub(now) <= 30*time.Minute && l.TurnEnds.Sub(now) <= 4*time.Hour
}

// Turn has one owner. Discard it on any failed operation or lease change.
type Turn struct {
	mu      sync.Mutex
	lease   Lease
	project Approval
	until   time.Time
	client  *github.Client
	files   map[string]string
	head    string
	tip     string
}

// Begin admits no repository solely on the strength of its owner or its name.
func Begin(l Lease, a Approval, g Installation) (*Turn, error) {
	now := time.Now()
	if !l.valid(now) || l.Item != a.Item || l.Class != a.Class || l.Repository != a.Repository ||
		a.Pull < 0 || !repoName.MatchString(a.Repository) || !sha.MatchString(a.Commit) ||
		a.RepositoryID <= 0 || len(g.RepositoryIDs) != 1 || g.RepositoryIDs[0] != a.RepositoryID ||
		g.FullName != a.Repository || g.Transport == nil || g.Issued.After(now) ||
		!g.Until.After(now) || g.Until.Sub(g.Issued) > time.Hour ||
		!maps.Equal(g.Permissions, map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}) {
		return nil, errClosed
	}
	client, err := github.NewClient(github.WithHTTPClient(&http.Client{
		Transport: g.Transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}))
	if err != nil {
		return nil, errClosed
	}
	id := sha256.Sum256([]byte(l.Class + "\x00" + l.Item))
	return &Turn{lease: l, project: a, until: g.Until, client: client,
		head: fmt.Sprintf("kagent/client-%x", id[:16])}, nil
}

func (t *Turn) repo() string { return strings.TrimPrefix(t.project.Repository, "devantler-tech/") }

// Bound each call by the current window as well as credentials. The caller
// also supplies a parent context bounded by actual sandbox expiry.
func (t *Turn) window(ctx context.Context) (context.Context, context.CancelFunc) {
	end := t.lease.Expires
	if t.until.Before(end) {
		end = t.until
	}
	return context.WithDeadline(ctx, end)
}

// Renew invokes work_renew synchronously. An exact retry inside the adapter
// must reuse key. No heartbeat or extension of the original turn is allowed.
type Renew func(ctx context.Context, fence, event int64, key string) (Lease, error)

func (t *Turn) renew(ctx context.Context, call Renew) error {
	old := t.lease
	if call == nil || ctx.Err() != nil || !old.valid(time.Now()) {
		return errClosed
	}
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return errClosed
	}
	next, err := call(ctx, old.Fence, old.Event, base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(key[:]))
	if err != nil || ctx.Err() != nil || !next.valid(time.Now()) ||
		next.Item != old.Item || next.Class != old.Class || next.Repository != old.Repository ||
		next.Expires.Before(old.Expires) || next.Fence <= old.Fence || next.Event < old.Event || !next.TurnEnds.Equal(old.TurnEnds) {
		return errClosed
	}
	t.lease = next
	return nil
}

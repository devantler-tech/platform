package clientwork

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"time"
)

// Sandbox uses kagent 1.1.1's standalone CLI and file service. Supply a
// fresh request ID retained by the trusted caller for ambiguous creates.
// No default endpoint, kubeconfig, login or execution path is installed.
type Sandbox struct {
	RequestID, Revision string
	CLI                 func(context.Context, ...string) ([]byte, error)
	WriteFile           func(context.Context, string, string, []byte) error
	Revoke              func(context.Context) error
}

// Receipt contains no customer identifiers, paths, prompts, tokens or logs.
// A missing bill is unknown. The caller must persist even incomplete receipts
// and reconcile them with provider accounting before admitting further work.
type Receipt struct {
	Started         time.Time `json:"started"`
	InitialFence    int64     `json:"initialFence"`
	Seconds         int64     `json:"seconds"`
	ModelMicroUSD   *int64    `json:"modelMicroUSD"`
	ComputeMicroEUR *int64    `json:"computeMicroEUR"`
	Deleted         bool      `json:"deleted"`
	Revoked         bool      `json:"revoked"`
}

type remote struct {
	ID, State, Operation, PreparedRevision string
	ExpiresAt                              time.Time
	SandboxTemplate                        struct{ Namespace, Name string }
}

var uuid = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func (s Sandbox) call(ctx context.Context, args ...string) (remote, error) {
	var r remote
	argv := append([]string{"--namespace", "client-work", "sandbox"}, args...)
	data, err := s.CLI(ctx, append(argv, "-o", "json")...)
	if err != nil || json.Unmarshal(data, &r) != nil || !uuid.MatchString(r.ID) {
		return remote{}, errClosed
	}
	return r, nil
}

// Task is trusted code outside the guest. Costs must come from the provider
// and the reviewed compute allocation. Only proposed Change data is untrusted.
type Task func(context.Context, string, *Turn) (modelMicroUSD, computeMicroEUR int64, err error)

// Run handles a single already claimed window, never a queue or heartbeat.
// The owner must stop on any error, reconcile unknown creates by the same
// request ID and inputs, and prove backend cleanup separately from deletion.
func Run(ctx context.Context, l Lease, a Approval, g Installation, s Sandbox, task Task) (row Receipt, latest Lease, err error) {
	row.Started, row.InitialFence, latest = time.Now().UTC(), l.Fence, l
	if s.Revoke == nil {
		return row, latest, errClosed
	}
	var id string
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		row.Revoked = s.Revoke(cleanup) == nil
		cancel()
		if id != "" {
			cleanup, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			r, e := s.call(cleanup, "delete", id)
			cancel()
			row.Deleted = e == nil && r.ID == id && r.State == "RUNTIME_STATE_DELETED" && r.Operation == "RUNTIME_OPERATION_NONE"
		}
		row.Seconds = int64(time.Since(row.Started) / time.Second)
		if !row.Revoked || !row.Deleted {
			err = errClosed
		}
	}()
	turn, e := Begin(l, a, g)
	if e != nil || s.CLI == nil || s.WriteFile == nil || task == nil || s.Revision == "" || !uuid.MatchString(s.RequestID) {
		return row, latest, errClosed
	}
	defer func() {
		turn.mu.Lock()
		defer turn.mu.Unlock()
		if turn.client == nil {
			err = errClosed
		}
		latest = turn.lease
		turn.client = nil
	}()
	ctx, cancel := turn.window(ctx)
	defer cancel()
	end, _ := ctx.Deadline()
	// Leave time for startup. Never ask for the default hour or extend the
	// sandbox with a renewal. Keep retries identical by using one fixed TTL.
	if time.Until(end) < 17*time.Minute || ctx.Err() != nil {
		return row, latest, errClosed
	}
	request := fmt.Sprintf("%s-%d", s.RequestID, l.Fence)
	r, e := s.call(ctx, "create", "client-turn", "--request-id", request, "--ttl", "15m")
	if e != nil {
		return row, latest, errClosed
	}
	id = r.ID
	if r.SandboxTemplate.Namespace != "client-work" || r.SandboxTemplate.Name != "client-turn" ||
		r.PreparedRevision != s.Revision || r.State != "RUNTIME_STATE_READY" || r.Operation != "RUNTIME_OPERATION_NONE" ||
		r.ExpiresAt.After(end) || !r.ExpiresAt.After(time.Now()) {
		return row, latest, errClosed
	}
	turn.until = r.ExpiresAt
	ctx, stop := context.WithDeadline(ctx, r.ExpiresAt)
	defer stop()
	if turn.Checkout(ctx, func(c context.Context, path string, b []byte) error { return s.WriteFile(c, id, path, b) }) != nil {
		return row, latest, errClosed
	}
	model, compute, e := task(ctx, id, turn)
	if model >= 0 {
		row.ModelMicroUSD = &model
	}
	if compute >= 0 {
		row.ComputeMicroEUR = &compute
	}
	if e != nil || ctx.Err() != nil || model < 0 || compute < 0 {
		return row, latest, errClosed
	}
	return row, latest, nil
}

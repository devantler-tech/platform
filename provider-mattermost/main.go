// Command provider-mattermost reconciles one namespaced Crossplane managed resource.
// A separate process in the server pod consumes only a short-lived, validated
// plan. It never listens on the network or exports Mattermost admin credentials.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"syscall"
	"time"
)

const (
	resource    = "/apis/mattermost.m.crossplane.io/v1alpha1/namespaces/example/installations/portal"
	core        = "/api/v1/namespaces/example/"
	config      = core + "configmaps/example-plan"
	credentials = core + "secrets/example-connection"
	staff       = core + "secrets/example-onboarding"
	staffIDs    = "_managed_staff"
)

type metadata struct {
	ResourceVersion   string
	UID               string
	Generation        int64
	DeletionTimestamp *time.Time
	Annotations       map[string]string
}
type installation struct {
	Metadata metadata
	Spec     struct {
		ForProvider                desired
		ManagementPolicies         []string
		WriteConnectionSecretToRef struct{ Name string }
	}
	Status struct{ Conditions []condition }
}
type condition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
	ObservedGeneration int64     `json:"observedGeneration"`
}
type plan struct {
	UID        string
	Generation int64
	ValidUntil time.Time
	Desired    desired
}

func (p plan) validAt(now time.Time) bool {
	return p.UID != "" && p.Generation > 0 && p.Desired.valid() &&
		p.ValidUntil.After(now) && !p.ValidUntil.After(now.Add(3*time.Minute))
}

type observation struct {
	UID        string
	Generation int64
	Checked    time.Time
	Ready      bool
}
type configMap struct {
	Metadata metadata
	Data     map[string]string
}
type secret struct {
	Metadata metadata
	Data     map[string][]byte
}

func patch(version string, key string, value any) map[string]any {
	return map[string]any{"metadata": map[string]string{"resourceVersion": version}, key: value}
}

func (k endpoint) control(ctx context.Context, now time.Time) error {
	var cr installation
	err := k.call(ctx, "GET", resource, nil, &cr)
	if err != nil && err != status(404) {
		return err
	}
	var cm configMap
	if err := k.call(ctx, "GET", config, nil, &cm); err != nil {
		return err
	}
	if cm.Metadata.ResourceVersion == "" {
		return errInvalidState
	}
	m := cr.Metadata
	paused := m.Annotations["crossplane.io/paused"] == "true"
	apply := err == nil && m.DeletionTimestamp == nil && !paused && m.UID != "" && m.Generation > 0 && m.ResourceVersion != "" && cr.Spec.ForProvider.valid() &&
		slices.Equal(cr.Spec.ManagementPolicies, []string{"Observe", "Create", "Update"}) && cr.Spec.WriteConnectionSecretToRef.Name == "example-connection"
	if !apply {
		if cm.Data["plan"] != "" || cm.Data["observed"] != "" {
			if err := k.call(ctx, "PATCH", config, patch(cm.Metadata.ResourceVersion, "data", map[string]any{"plan": nil, "observed": nil}), nil); err != nil {
				return err
			}
		}
		if err != nil || m.DeletionTimestamp != nil || m.UID == "" || m.Generation <= 0 || m.ResourceVersion == "" {
			return nil
		}
		reason := "InvalidConfiguration"
		if paused {
			reason = "ReconcilePaused"
		}
		return k.reportConditions(ctx, cr, []condition{{"Ready", "False", "Unavailable", now, m.Generation}, {"Synced", "False", reason, now, m.Generation}})
	}
	var p plan
	current := json.Unmarshal([]byte(cm.Data["plan"]), &p) == nil && p.validAt(now) &&
		p.UID == m.UID && p.Generation == m.Generation && reflect.DeepEqual(p.Desired, cr.Spec.ForProvider)
	if !current || p.ValidUntil.Before(now.Add(time.Minute)) {
		p = plan{m.UID, m.Generation, now.Add(2 * time.Minute), cr.Spec.ForProvider}
		data, err := json.Marshal(p)
		if err != nil {
			return errInvalidState
		}
		updates := map[string]any{"plan": string(data)}
		if !current {
			updates["observed"] = nil
		}
		if err = k.call(ctx, "PATCH", config, patch(cm.Metadata.ResourceVersion, "data", updates), nil); err != nil {
			return err
		}
	}
	var o observation
	ready := current && json.Unmarshal([]byte(cm.Data["observed"]), &o) == nil && o.Ready &&
		o.UID == m.UID && o.Generation == m.Generation && !o.Checked.After(now) && now.Sub(o.Checked) < 90*time.Second
	conditions := []condition{{"Ready", "False", "Unavailable", now, m.Generation}, {"Synced", "False", "ReconcileError", now, m.Generation}}
	if ready {
		conditions[0].Status, conditions[0].Reason = "True", "Available"
		conditions[1].Status, conditions[1].Reason = "True", "ReconcileSuccess"
	}
	return k.reportConditions(ctx, cr, conditions)
}

func (k endpoint) reportConditions(ctx context.Context, cr installation, conditions []condition) error {
	for i, c := range conditions {
		for _, prev := range cr.Status.Conditions {
			if c.Type == prev.Type && c.Status == prev.Status {
				conditions[i].LastTransitionTime = prev.LastTransitionTime
			}
		}
	}
	if slices.Equal(cr.Status.Conditions, conditions) {
		return nil
	}
	return k.call(ctx, "PATCH", resource+"/status", patch(cr.Metadata.ResourceVersion, "status", map[string]any{"conditions": conditions}), nil)
}

func (k endpoint) actuate(ctx context.Context, mm endpoint, now time.Time) error {
	var cm configMap
	if err := k.call(ctx, "GET", config, nil, &cm); err != nil {
		return err
	}
	issued := cm.Data["plan"]
	if issued == "" {
		return nil
	}
	var p plan
	if cm.Metadata.ResourceVersion == "" || json.Unmarshal([]byte(issued), &p) != nil || !p.validAt(now) {
		return errInvalidState
	}
	current := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var latest configMap
		if err := k.call(ctx, "GET", config, nil, &latest); err != nil {
			return err
		}
		if !time.Now().Before(p.ValidUntil) || latest.Metadata.ResourceVersion == "" || latest.Data["plan"] != issued {
			return status(409)
		}
		return nil
	}
	err := k.install(ctx, mm, p, current)
	data, _ := json.Marshal(observation{p.UID, p.Generation, now, err == nil})
	// The plan can be superseded mid-pass. Report only against its original version.
	report := k.call(ctx, "PATCH", config, patch(cm.Metadata.ResourceVersion, "data", map[string]string{"observed": string(data)}), nil)
	return errors.Join(err, report)
}

func (k endpoint) install(ctx context.Context, mm endpoint, p plan, current func(context.Context) error) error {
	d := p.Desired
	var out, initial secret
	if err := k.call(ctx, "GET", credentials, nil, &out); err != nil {
		return err
	}
	if err := k.call(ctx, "GET", staff, nil, &initial); err != nil {
		return err
	}
	if out.Metadata.ResourceVersion == "" || initial.Metadata.ResourceVersion == "" {
		return errInvalidState
	}
	var old connection
	if b := out.Data["connection"]; len(b) > 0 && json.Unmarshal(b, &old) != nil {
		return errInvalidState
	}
	previous, err := managedStaff(initial, d)
	if err != nil {
		return err
	}
	if err := current(ctx); err != nil {
		return err
	}
	passwords, version, err := k.staffPasswords(ctx, d, initial)
	if err != nil {
		return err
	}
	if err := current(ctx); err != nil {
		return err
	}
	// Each Mattermost mutation rechecks the plan at dispatch. A supersession
	// can still race the single call already in flight.
	mm.beforeWrite = current
	mutationCtx, cancel := context.WithDeadline(ctx, p.ValidUntil)
	defer cancel()
	c, verified, reconcileErr := mm.reconcile(mutationCtx, d, passwords, old, previous)
	// Retain verified additions even when the pass was interrupted. Only this
	// private checkpoint can outlast the pass, and it still uses the original Secret version.
	managed := maps.Clone(previous)
	maps.Copy(managed, verified)
	if !maps.Equal(managed, previous) {
		checkpoint, stopCheckpoint := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := k.saveManagedStaff(checkpoint, version, managed)
		stopCheckpoint()
		if err != nil {
			return errors.Join(reconcileErr, err)
		}
	}
	if err := current(ctx); err != nil {
		return errors.Join(reconcileErr, err)
	}
	if reconcileErr != nil {
		return reconcileErr
	}
	if c != old {
		data, err := json.Marshal(c)
		if err != nil {
			return errInvalidState
		}
		if err := current(ctx); err != nil {
			return err
		}
		if err := k.call(ctx, "PATCH", credentials, patch(out.Metadata.ResourceVersion, "data", map[string][]byte{"connection": data}), nil); err != nil {
			return err
		}
	}
	for name, accountID := range managed {
		if _, active := verified[name]; !active && name != ownerCustody && name != bridgeCustody {
			if err := mm.retire(mutationCtx, name, accountID); err != nil {
				return err
			}
		}
	}
	return nil
}

func managedStaff(initial secret, d desired) (map[string]string, error) {
	managed := map[string]string{}
	if raw, exists := initial.Data[staffIDs]; exists && (json.Unmarshal(raw, &managed) != nil || managed == nil) {
		return nil, errInvalidState
	}
	seen := map[string]bool{}
	for name, accountID := range managed {
		staffName := name != d.Owner && name != d.Bridge && username.MatchString(name)
		if (!staffName && name != ownerCustody && name != bridgeCustody) || !id.MatchString(accountID) || seen[accountID] {
			return nil, errInvalidState
		}
		seen[accountID] = true
	}
	return managed, nil
}

func (k endpoint) saveManagedStaff(ctx context.Context, version string, managed map[string]string) error {
	data, err := json.Marshal(managed)
	if err != nil {
		return errInvalidState
	}
	return k.call(ctx, "PATCH", staff, patch(version, "data", map[string][]byte{staffIDs: data}), nil)
}

func (k endpoint) staffPasswords(ctx context.Context, d desired, initial secret) (map[string]string, string, error) {
	// Save a unique onboarding password before creation so a restart never loses
	// the credential. Password changes made by people are never overwritten.
	passwords := map[string]string{}
	missing := map[string][]byte{}
	for _, name := range append([]string{d.Owner}, d.Employees...) {
		pw := string(initial.Data[name])
		if pw == "" {
			pw = rand.Text() + "!3Aa"
			missing[name] = []byte(pw)
		}
		passwords[name] = pw
	}
	if len(missing) == 0 {
		return passwords, initial.Metadata.ResourceVersion, nil
	}
	if err := k.call(ctx, "PATCH", staff, patch(initial.Metadata.ResourceVersion, "data", missing), nil); err != nil {
		return nil, "", err
	}
	var saved secret
	if err := k.call(ctx, "GET", staff, nil, &saved); err != nil {
		return nil, "", err
	}
	if saved.Metadata.ResourceVersion == "" || !bytes.Equal(initial.Data[staffIDs], saved.Data[staffIDs]) {
		return nil, "", status(409)
	}
	for name, password := range passwords {
		if string(saved.Data[name]) != password {
			return nil, "", status(409)
		}
	}
	return passwords, saved.Metadata.ResourceVersion, nil
}

const mount = "/var/run/secrets/kubernetes.io/serviceaccount/"

func kubernetes(host, port, trustDirectory string) (endpoint, error) {
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if net.ParseIP(host) == nil || portErr != nil || portNumber == 0 {
		return endpoint{}, errInvalidState
	}
	ca, err := os.ReadFile(filepath.Join(trustDirectory, "ca.crt"))
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(ca) {
		return endpoint{}, errInvalidState
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirect, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	return endpoint{client: client, base: "https://" + net.JoinHostPort(host, port), auth: func() (string, error) {
		data, err := os.ReadFile(filepath.Join(trustDirectory, "token"))
		return string(data), err
	}}, nil
}

func main() {
	k, err := kubernetes(os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"), mount)
	if err != nil {
		log.Fatal("Kubernetes trust unavailable")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	local := slices.Equal(os.Args[1:], []string{"--local"})
	mm := socket("/var/tmp/mattermost_local.socket")
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		pass, cancel := context.WithTimeout(ctx, 25*time.Second)
		now := time.Now().UTC().Truncate(time.Second)
		if local {
			err = k.actuate(pass, mm, now)
		} else {
			err = k.control(pass, now)
		}
		cancel()
		if err != nil {
			log.Print("reconciliation incomplete: ", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

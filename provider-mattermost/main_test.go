package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise the Crossplane and local loops without a cluster or external network.
type handler func(*http.Request) (int, any)

func (h handler) RoundTrip(req *http.Request) (*http.Response, error) {
	code, body := h(req)
	data, _ := json.Marshal(body)
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
}

func api(h handler) endpoint {
	return endpoint{base: "https://fixture.invalid", client: &http.Client{Transport: h}}
}

func example() desired {
	return desired{Owner: "owner", Bridge: "bridge", Internal: "internal", Announcements: "announcements", Workspaces: "ActivePortalWorkspaces", Employees: []string{"colleague"}, TokenRevision: 1}
}

func TestKubernetesConnectsToTheClusterServiceWithMountedTrust(t *testing.T) {
	const fixtureToken = "fictional-service-account"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != config || r.Header.Get("Authorization") != "Bearer "+fixtureToken {
			t.Error("the client did not use the fixed API path and mounted service account")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"metadata":{"resourceVersion":"5"}}`))
	}))
	defer server.Close()
	trustDirectory := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for name, data := range map[string][]byte{"ca.crt": ca, "token": []byte(fixtureToken)} {
		if err := os.WriteFile(filepath.Join(trustDirectory, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	client, err := kubernetes(host, port, trustDirectory)
	if err != nil {
		t.Fatal(err)
	}
	var observed configMap
	if err := client.call(t.Context(), http.MethodGet, config, nil, &observed); err != nil || observed.Metadata.ResourceVersion != "5" {
		t.Fatalf("the in-cluster configuration did not reach the API: %v", err)
	}
	if _, err := kubernetes("", port, trustDirectory); err == nil {
		t.Fatal("an absent cluster service address was accepted")
	}
}

func TestControl(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	var cr installation
	cr.Metadata = metadata{UID: "instance", Generation: 3, ResourceVersion: "1"}
	cr.Spec.ForProvider = example()
	cr.Spec.ManagementPolicies = []string{"Observe", "Create", "Update"}
	cr.Spec.WriteConnectionSecretToRef.Name = "example-connection"
	cm := configMap{Metadata: metadata{ResourceVersion: "23"}, Data: map[string]string{}}
	var conditions []condition
	k := api(func(r *http.Request) (int, any) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + resource:
			return 200, cr
		case "GET " + config:
			return 200, cm
		case "PATCH " + config:
			var change struct {
				Metadata metadata
				Data     map[string]*string
			}
			if json.NewDecoder(r.Body).Decode(&change) != nil || change.Metadata.ResourceVersion != "23" {
				t.Fatal("unconditional change")
			}
			for key, value := range change.Data {
				if value == nil {
					delete(cm.Data, key)
				} else {
					cm.Data[key] = *value
				}
			}
		case "PATCH " + resource + "/status":
			var change installation
			if json.NewDecoder(r.Body).Decode(&change) != nil || change.Metadata.ResourceVersion != "1" {
				t.Fatal("unconditional status")
			}
			conditions = change.Status.Conditions
		default:
			t.Fatalf("unexpected API %s", r.URL.Path)
		}
		return 200, nil
	})
	check := func(expected string) {
		t.Helper()
		if err := k.control(t.Context(), now); err != nil || len(conditions) != 2 || conditions[0].Status != expected {
			t.Fatal("wrong readiness", err)
		}
	}
	check("False")
	var p plan
	if json.Unmarshal([]byte(cm.Data["plan"]), &p) != nil || p.Generation != 3 || !p.Desired.valid() {
		t.Fatal("no plan")
	}
	for _, obs := range []observation{{"instance", 3, now.Add(-3 * time.Minute), true}, {"instance", 2, now, true}, {"other", 3, now, true}, {"instance", 3, now, false}, {"instance", 3, now, true}} {
		raw, _ := json.Marshal(obs)
		cm.Data["observed"] = string(raw)
		if obs == (observation{"instance", 3, now, true}) {
			check("True")
		} else {
			check("False")
		}
	}
	good := cm.Data["observed"]
	cm.Data["observed"] = strings.TrimSuffix(good, "}") + `,"Ready":"true"}`
	check("False")
	cm.Data["observed"] = good
	check("True")
	p.ValidUntil = now.Add(30 * time.Second)
	raw, _ := json.Marshal(p)
	cm.Data["plan"] = string(raw)
	check("True")
	if cm.Data["plan"] == string(raw) || cm.Data["observed"] != good {
		t.Fatal("renewing a current plan lost its observation")
	}
	for _, changed := range []plan{
		{p.UID, p.Generation, now.Add(-time.Second), p.Desired},
		{p.UID, p.Generation, now.Add(2 * time.Minute), desired{}},
	} {
		raw, _ := json.Marshal(changed)
		cm.Data["plan"], cm.Data["observed"] = string(raw), good
		check("False")
		if cm.Data["observed"] != "" {
			t.Fatal("a replacement plan kept an old observation")
		}
	}
	cm.Data["observed"] = good
	check("True")
	cr.Metadata.Annotations = map[string]string{"crossplane.io/paused": "true"}
	check("False")
	if conditions[1].Reason != "ReconcilePaused" || cm.Data["plan"] != "" || cm.Data["observed"] != "" {
		t.Fatal("pause left an active plan, observation or readiness condition")
	}
	cr.Metadata.Annotations = nil
	check("False")
	cm.Metadata.ResourceVersion = ""
	if !errors.Is(k.control(t.Context(), now), errInvalidState) {
		t.Fatal("the controller accepted a ConfigMap with no resource version")
	}
}

func TestRefuseInvalidPlan(t *testing.T) {
	for _, change := range []func(*desired){
		func(d *desired) { d.Owner = d.Bridge }, func(d *desired) { d.Employees = []string{d.Bridge} },
		func(d *desired) { d.Employees = []string{"../owner"} }, func(d *desired) { d.Internal = "customers" },
		func(d *desired) { d.Workspaces = "all" }, func(d *desired) { d.TokenRevision = 0 },
	} {
		d := example()
		change(&d)
		if d.valid() {
			t.Fatal("invalid configuration accepted")
		}
	}
}

func TestNoAdoptionOrTokenLeak(t *testing.T) {
	ctx := context.Background()
	u := strings.Repeat("u", 26)
	mm := api(func(r *http.Request) (int, any) {
		if r.Method != "GET" {
			t.Fatal("unsafe mutation")
		}
		switch r.URL.Path {
		case "/teams/name/employees":
			return 200, record{ID: u, Name: "employees", Type: "O"}
		case "/users/username/bridge":
			return 200, record{ID: u, Username: "bridge", Email: "bridge\x40staff.invalid", Roles: "system_user system_admin"}
		default:
			return 403, map[string]string{"message": "sensitive"}
		}
	})
	if _, err := mm.reconcileGroup(ctx, "", "employees", "Employees", "", []string{u}, nil); err == nil {
		t.Fatal("open team adopted")
	}
	if _, err := mm.user(ctx, "bridge", "", false, false, ""); err == nil {
		t.Fatal("admin bridge accepted")
	}
	if _, err := mm.ensureToken(ctx, connection{Bridge: u}, connection{}); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("token error disclosed")
	}
}

func TestExpiredPlan(t *testing.T) {
	now := time.Now().UTC()
	raw, _ := json.Marshal(plan{"instance", 1, now.Add(-time.Second), example()})
	k := api(func(r *http.Request) (int, any) {
		if r.URL.Path != config || r.Method != "GET" {
			t.Fatal("expired plan used")
		}
		return 200, configMap{Metadata: metadata{ResourceVersion: "1"}, Data: map[string]string{"plan": string(raw)}}
	})
	if k.actuate(context.Background(), endpoint{}, now) == nil {
		t.Fatal("expired plan")
	}
}

func TestSupersededPlanCannotStartLocalChanges(t *testing.T) {
	now := time.Now().UTC()
	raw, _ := json.Marshal(plan{"instance", 1, now.Add(time.Minute), example()})
	reads := 0
	k := api(func(r *http.Request) (int, any) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + config:
			reads++
			if reads == 1 {
				return 200, configMap{Metadata: metadata{ResourceVersion: "1"}, Data: map[string]string{"plan": string(raw)}}
			}
			return 200, configMap{Metadata: metadata{ResourceVersion: "2"}}
		case "GET " + staff, "GET " + credentials:
			return 200, secret{Metadata: metadata{ResourceVersion: "3"}}
		case "PATCH " + config:
			var change configMap
			if json.NewDecoder(r.Body).Decode(&change) != nil || change.Metadata.ResourceVersion != "1" {
				t.Fatal("a stale pass used the replacement plan's resource version")
			}
			return 409, nil
		default:
			t.Fatal("a stale pass attempted a Kubernetes change")
			return 500, nil
		}
	})
	mm := api(func(*http.Request) (int, any) {
		t.Fatal("a stale pass contacted Mattermost")
		return 500, nil
	})
	if err := k.actuate(t.Context(), mm, now); !errors.Is(err, status(409)) || reads != 2 {
		t.Fatal("a stale plan was not stopped", err)
	}
}

func TestSupersededPlanPreservesVerifiedAccountCustody(t *testing.T) {
	testInterruptedPlanPreservesVerifiedAccountCustody(t, false)
}

func TestCanceledPassPreservesVerifiedAccountCustody(t *testing.T) {
	testInterruptedPlanPreservesVerifiedAccountCustody(t, true)
}

func testInterruptedPlanPreservesVerifiedAccountCustody(t *testing.T, cancelPass bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Now().UTC()
	d := example()
	d.Employees = nil
	issued, err := json.Marshal(plan{"instance", 1, now.Add(time.Minute), d})
	if err != nil {
		t.Fatal(err)
	}
	ownerID := strings.Repeat("o", 26)
	superseded := false
	saved := false
	k := api(func(r *http.Request) (int, any) {
		if r.Context().Err() != nil {
			return http.StatusGatewayTimeout, nil
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + config:
			if superseded {
				return http.StatusOK, configMap{Metadata: metadata{ResourceVersion: "2"}}
			}
			return http.StatusOK, configMap{Metadata: metadata{ResourceVersion: "1"}, Data: map[string]string{"plan": string(issued)}}
		case "GET " + credentials:
			return http.StatusOK, secret{Metadata: metadata{ResourceVersion: "3"}}
		case "GET " + staff:
			return http.StatusOK, secret{Metadata: metadata{ResourceVersion: "4"}, Data: map[string][]byte{d.Owner: []byte("fictional-initial-password")}}
		case "PATCH " + staff:
			var change secret
			var ids map[string]string
			if !superseded || json.NewDecoder(r.Body).Decode(&change) != nil || change.Metadata.ResourceVersion != "4" ||
				json.Unmarshal(change.Data[staffIDs], &ids) != nil || len(ids) != 1 || ids[ownerCustody] != ownerID {
				t.Fatal("the obsolete pass did not save exactly its verified account")
			}
			saved = true
			return http.StatusOK, nil
		case "PATCH " + config:
			return http.StatusConflict, nil
		default:
			t.Fatal("the obsolete pass tried to publish a connection")
			return http.StatusBadRequest, nil
		}
	})
	mm := api(func(r *http.Request) (int, any) {
		switch r.Method + " " + r.URL.Path {
		case "GET /users/username/owner":
			return http.StatusNotFound, nil
		case "POST /users":
			if superseded {
				t.Fatal("the obsolete pass tried to create another user")
			}
			superseded = true
			if cancelPass {
				cancel()
			}
			return http.StatusCreated, record{ID: ownerID, Username: d.Owner, Email: d.Owner + "\x40staff.invalid", Roles: "system_user system_admin"}
		case "GET /users/username/bridge":
			return http.StatusNotFound, nil
		default:
			t.Fatal("the obsolete pass kept reconciling Mattermost")
			return http.StatusBadRequest, nil
		}
	})
	if err := k.actuate(ctx, mm, now); err == nil || !saved {
		t.Fatalf("interruption lost the account that was already created: %v", err)
	}
}

func TestStaffCustodyRequiresRecordedIDs(t *testing.T) {
	d := example()
	account := strings.Repeat("a", 26)
	initial := secret{Data: map[string][]byte{"colleague": []byte("provisional onboarding")}}
	if managed, err := managedStaff(initial, d); err != nil || len(managed) != 0 {
		t.Fatal("an onboarding password became an ownership record", err)
	}
	for _, invalidRecord := range []map[string]string{nil, {"../colleague": account}, {"colleague": "bad"},
		{d.Owner: account}, {d.Bridge: account}, {ownerCustody: account, bridgeCustody: account}} {
		initial.Data[staffIDs], _ = json.Marshal(invalidRecord)
		if _, err := managedStaff(initial, d); !errors.Is(err, errInvalidState) {
			t.Fatal("invalid custody accepted", err)
		}
	}
	initial.Data[staffIDs], _ = json.Marshal(map[string]string{ownerCustody: account, bridgeCustody: strings.Repeat("b", 26)})
	if managed, err := managedStaff(initial, d); err != nil || len(managed) != 2 {
		t.Fatal("valid reserved identities refused", err)
	}
}

func TestOnboardingReadbackUsesTheNewResourceVersion(t *testing.T) {
	d := example()
	initial := secret{Metadata: metadata{ResourceVersion: "1"}, Data: map[string][]byte{d.Owner: []byte("previous onboarding password")}}
	var saved secret
	k := api(func(r *http.Request) (int, any) {
		switch r.Method + " " + r.URL.Path {
		case "PATCH " + staff:
			var change secret
			if json.NewDecoder(r.Body).Decode(&change) != nil || change.Metadata.ResourceVersion != "1" || len(change.Data) != 1 || len(change.Data["colleague"]) < 20 {
				t.Fatal("password patch did not preserve existing onboarding data")
			}
			change.Data[d.Owner] = initial.Data[d.Owner]
			saved = secret{Metadata: metadata{ResourceVersion: "2"}, Data: change.Data}
			return 200, nil
		case "GET " + staff:
			return 200, saved
		default:
			t.Fatal("unexpected Kubernetes operation")
			return 500, nil
		}
	})
	passwords, version, err := k.staffPasswords(t.Context(), d, initial)
	if err != nil || version != "2" || len(passwords) != 2 || passwords["colleague"] != string(saved.Data["colleague"]) {
		t.Fatal("the staff write was not read back for its new resource version", err)
	}
}

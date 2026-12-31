package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const (
	leaving = "harbour"
	staying = "orchard"
	ended   = "2027-02-28"
)

var today = time.Date(2027, 3, 31, 9, 0, 0, 0, time.UTC)

// platform is a small API server. It deletes and patches with the caller's conditions, and
// does what the cluster does next: a namespace takes its contents along, a database takes
// its claim along, and the provisioner removes storage once the policy is Delete.
type platform struct {
	mu          sync.Mutex
	objects     map[string]map[string]any
	writes      int
	failWrite   int    // this write fails
	afterward   bool   // and it takes effect first, as when the answer is lost
	stuck       bool   // the provisioner does nothing
	keepStorage bool   // the volume goes, its storage stays
	stayBound   string // this volume is not released yet
	slow        int    // the provisioner acts after this many reads
	reads       int
	onRead      func(reads int, path string) // what others do meanwhile
	failRead    string
}

func (p *platform) put(path string, fields map[string]any) {
	name := path[strings.LastIndex(path, "/")+1:]
	metadata := map[string]any{"name": name, "uid": "uid-" + strings.NewReplacer("/", "-").Replace(path), "resourceVersion": "1", "creationTimestamp": "2027-01-01T00:00:00Z"}
	if _, rest, ok := strings.Cut(path, "/namespaces/"); ok && strings.Contains(rest, "/") {
		metadata["namespace"], _, _ = strings.Cut(rest, "/")
	}
	object := map[string]any{"metadata": metadata}
	for key, value := range fields {
		if key == "labels" || key == "annotations" || key == "creationTimestamp" {
			metadata[key] = value
			continue
		}
		object[key] = value
	}
	p.objects[path] = object
}

const (
	core     = "/api/v1/"
	database = "/apis/postgresql.cnpg.io/v1/namespaces/%[1]s/clusters/%[1]s-db"
	storage  = "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/volumes/"
	rule     = "/apis/cloudflare.m.crossplane.io/v1alpha1/namespaces/cloudflare/r2bucketlifecycles/"
	velero   = "/apis/velero.io/v1/namespaces/velero/"
	binding  = "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/"
	role     = "/apis/rbac.authorization.k8s.io/v1/namespaces/kube-system/rolebindings/"
	attached = "/apis/storage.k8s.io/v1/volumeattachments/"

	objectStore = "/apis/barmancloud.cnpg.io/v1/namespaces/%[1]s/objectstores/%[1]s-db"
)

func (p *platform) volume(name, project, claim, phase string) {
	p.put(core+"persistentvolumes/"+name, map[string]any{
		"spec": map[string]any{
			reclaimPolicy: "Retain", "csi": map[string]any{"driver": "driver.longhorn.io", "volumeHandle": name},
			"claimRef": map[string]any{"namespace": project, "name": claim},
		},
		"status": map[string]any{"phase": phase},
	})
	p.put(storage+name, map[string]any{"status": map[string]any{
		"state": "detached", "kubernetesStatus": map[string]any{"namespace": project},
	}})
}

// newPlatform holds two complete projects that differ only in name.
func newPlatform() *platform {
	p := &platform{objects: map[string]map[string]any{}}
	for _, project := range []string{leaving, staying} {
		p.put(core+"namespaces/"+project, map[string]any{"labels": map[string]any{"app.kubernetes.io/managed-by": "kro"}})
		p.put(fmt.Sprintf(database, project), map[string]any{"spec": map[string]any{"plugins": []any{map[string]any{"name": "barman-cloud.cloudnative-pg.io"}}}})
		p.put(core+"namespaces/"+project+"/persistentvolumeclaims/"+project+"-db-1", nil)
		p.put(core+"namespaces/"+project+"/persistentvolumeclaims/uploads", nil)
		p.put(core+"namespaces/"+project+"/secrets/"+project+"-db-backup-r2", nil)
		p.put("/apis/apps/v1/namespaces/"+project+"/deployments/web", nil)
		p.volume("pvc-"+project+"-db", project, project+"-db-1", "Bound")
		p.volume("pvc-"+project+"-uploads", project, "uploads", "Bound")
		p.volume("pvc-"+project+"-old", project, project+"-db-0", "Released")
		p.put(storage+"pvc-"+project+"-orphan", map[string]any{"status": map[string]any{
			"state": "detached", "kubernetesStatus": map[string]any{"namespace": project},
		}})
		p.put(role+project+"-external-dns", map[string]any{"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "external-dns", "namespace": project}}})
		p.put(fmt.Sprintf(objectStore, project), map[string]any{"spec": map[string]any{"configuration": map[string]any{"destinationPath": "s3://" + project + "-db-backups/" + project + "-db"}}})
		p.put(binding+project+"-external-dns", map[string]any{"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "external-dns", "namespace": project}}})
		p.put(rule+project+"-db-backups", map[string]any{
			"spec": map[string]any{"forProvider": map[string]any{"bucketName": project + "-db-backups", "rules": []any{map[string]any{
				"id": "expire-backups", "enabled": true,
				"deleteObjectsTransition": map[string]any{"condition": map[string]any{"type": "Age", "maxAge": int64(2505600)}},
			}}}},
			"status": map[string]any{
				"atProvider": map[string]any{"ruleIds": []any{"expire-backups"}},
				"conditions": []any{map[string]any{"type": "Synced", "status": "True"}},
			},
		})
		p.put(velero+"backuprepositories/"+project+"-default-kopia", map[string]any{"spec": map[string]any{"volumeNamespace": project}, "status": map[string]any{"lastMaintenanceTime": "2027-03-31T01:00:00Z"}})
	}
	p.put(velero+"backups/daily", map[string]any{
		"spec":   map[string]any{"includedNamespaces": []any{"*"}},
		"status": map[string]any{"startTimestamp": "2027-03-30T02:17:00Z", "expiration": "2027-04-13T02:17:00Z"},
	})
	return p
}

// follow does what the cluster does after a deletion or a patch.
func (p *platform) follow() {
	for path, object := range p.objects {
		if !strings.HasPrefix(path, core+"namespaces/") || !strings.Contains(path, "/persistentvolumeclaims/") {
			continue
		}
		project, name, _ := strings.Cut(strings.TrimPrefix(path, core+"namespaces/"), "/persistentvolumeclaims/")
		if _, ok := p.objects[fmt.Sprintf(database, project)]; !ok && name == project+"-db-1" {
			delete(p.objects, path)
		}
		_ = object
	}
	for path, object := range p.objects {
		if !strings.HasPrefix(path, core+"persistentvolumes/") {
			continue
		}
		pv := &unstructured.Unstructured{Object: object}
		claim := core + "namespaces/" + text(pv, "spec", "claimRef", "namespace") + "/persistentvolumeclaims/" + text(pv, "spec", "claimRef", "name")
		if _, ok := p.objects[claim]; !ok && (p.stayBound == "" || !strings.HasSuffix(path, p.stayBound)) {
			_ = unstructured.SetNestedField(object, "Released", "status", "phase")
		}
		if text(pv, "status", "phase") == "Released" && text(pv, "spec", reclaimPolicy) == "Delete" && !p.stuck && p.slow == 0 {
			delete(p.objects, path)
			if !p.keepStorage {
				delete(p.objects, storage+text(pv, "spec", "csi", "volumeHandle"))
			}
		}
	}
}

func (p *platform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	answer := func(status int, body map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	refuse := func(status int, reason string) {
		answer(status, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": reason, "message": reason, "code": status})
	}
	path := r.URL.Path
	object, exists := p.objects[path]
	if r.Method == http.MethodGet {
		if p.reads++; p.onRead != nil {
			p.onRead(p.reads, path)
			object, exists = p.objects[path]
		}
		if p.slow > 0 {
			if p.slow--; p.slow == 0 {
				p.follow()
				object, exists = p.objects[path]
			}
		}
		if p.failRead != "" && strings.HasSuffix(path, p.failRead) {
			refuse(http.StatusForbidden, "Forbidden")
			return
		}
		if exists {
			object["kind"], object["apiVersion"] = "Object", "v1"
			answer(http.StatusOK, object)
			return
		}
		// A list: every object of that resource, in one namespace or in all.
		resource := path[strings.LastIndex(path, "/")+1:]
		if strings.HasSuffix(path, "/namespaces/"+resource) {
			refuse(http.StatusNotFound, "NotFound")
			return
		}
		group, scope, _ := strings.Cut(strings.TrimSuffix(path, "/"+resource), "/namespaces/")
		found := []any{}
		for _, key := range slices.Sorted(maps.Keys(p.objects)) {
			parent := key[:strings.LastIndex(key, "/")]
			inside, _, _ := strings.Cut(strings.TrimPrefix(parent, group+"/namespaces/"), "/")
			if strings.HasPrefix(key, group+"/") && strings.HasSuffix(parent, "/"+resource) && (scope == "" || inside == scope) {
				p.objects[key]["kind"], p.objects[key]["apiVersion"] = "Object", "v1"
				found = append(found, p.objects[key])
			}
		}
		if known := regexp.MustCompile(`^(namespaces|rolebindings|objectstores|persistentvolumeclaims|persistentvolumes|volumeattachments|clusterrolebindings|clusters|volumes|tenants|r2bucketlifecycles|backups|backuprepositories|deployments|statefulsets|secrets|configmaps)$`); !known.MatchString(resource) {
			refuse(http.StatusNotFound, "NotFound")
			return
		}
		answer(http.StatusOK, map[string]any{"kind": "List", "apiVersion": "v1", "metadata": map[string]any{}, "items": found})
		return
	}
	body, _ := io.ReadAll(r.Body)
	p.writes++
	fail := p.writes == p.failWrite
	if fail && !p.afterward {
		refuse(http.StatusInternalServerError, "InternalError")
		return
	}
	if !exists {
		refuse(http.StatusNotFound, "NotFound")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		var options struct {
			Preconditions struct{ UID string }
		}
		_ = json.Unmarshal(body, &options)
		if options.Preconditions.UID != text(&unstructured.Unstructured{Object: object}, "metadata", "uid") {
			refuse(http.StatusConflict, "Conflict")
			return
		}
		delete(p.objects, path)
		for key := range p.objects {
			if strings.HasPrefix(path, core+"namespaces/") && strings.Contains(key, "/namespaces/"+strings.TrimPrefix(path, core+"namespaces/")+"/") {
				delete(p.objects, key)
			}
		}
	case http.MethodPatch:
		patch, err := jsonpatch.DecodePatch(body)
		before, _ := json.Marshal(object)
		after, applyErr := patch.Apply(before)
		if err != nil || applyErr != nil {
			refuse(http.StatusConflict, "Conflict")
			return
		}
		var next map[string]any
		_ = json.Unmarshal(after, &next)
		p.objects[path] = next
		object = next
	default:
		refuse(http.StatusMethodNotAllowed, "MethodNotAllowed")
		return
	}
	p.follow()
	if fail {
		refuse(http.StatusInternalServerError, "InternalError")
		return
	}
	object["kind"], object["apiVersion"] = "Object", "v1"
	answer(http.StatusOK, object)
}

// of returns everything that names the project and not the other one, as text to compare.
func (p *platform) of(project string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]any{}
	for path, object := range p.objects {
		if strings.Contains(path, project) {
			copied := maps.Clone(object)
			delete(copied, "kind")
			delete(copied, "apiVersion")
			out[path] = copied
		}
	}
	data, _ := json.MarshalIndent(out, "", " ")
	return string(data)
}

type fixture struct {
	*platform
	t    *testing.T
	root string
	now  func() time.Time
}

func setup(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, "k8s/bases/apps/tenants/kustomization.yaml"), "resources:\n  - "+staying+"/\n")
	write(t, filepath.Join(root, "k8s/bases/apps/tenants", staying, "tenant.yaml"), "name: "+staying+"\n")
	write(t, filepath.Join(root, "scripts/migrate-longhorn-v2/host_reboot.go"), "\""+staying+"/"+staying+"-db\": {},\n")
	f := &fixture{newPlatform(), t, root, func() time.Time { return today }}
	f.end(ended, "")
	return f
}

func (f *fixture) end(lastDay, requested string) {
	f.t.Helper()
	record := "projects:\n  - project: " + leaving + "\n    lastDay: \"" + lastDay + "\"\n    backups:\n      - s3://harbour-db-backups/harbour-db\n"
	if requested != "" {
		record += "    deletionRequested: \"" + requested + "\"\n"
	}
	write(f.t, filepath.Join(f.root, recordPath), record)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) run(args ...string) (string, error) {
	f.t.Helper()
	server := httptest.NewServer(f.platform)
	defer server.Close()
	kube, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: -1})
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var out bytes.Buffer
	err = offboarding{kube: kube, root: f.root, out: &out, now: f.now, poll: time.Millisecond}.run(ctx, args)
	return out.String(), err
}

func (f *fixture) must(args ...string) string {
	f.t.Helper()
	out, err := f.run(args...)
	if err != nil {
		f.t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return out
}

func (f *fixture) refused(want string, args ...string) {
	f.t.Helper()
	before := f.of("")
	out, err := f.run(args...)
	if err == nil || !strings.Contains(err.Error(), want) {
		f.t.Fatalf("%v: got %v, want %q\n%s", args, err, want, out)
	}
	if f.of("") != before {
		f.t.Fatalf("%v was refused but changed something", args)
	}
}

func (f *fixture) code() string {
	f.t.Helper()
	found := regexp.MustCompile(`the code ([a-f0-9]{16})`).FindStringSubmatch(f.must("list", leaving))
	if found == nil {
		f.t.Fatal("list gave no code")
	}
	return found[1]
}

// goes holds the paths that must be gone: everything of the project but its backups.
func (f *fixture) goes() []string {
	var left []string
	for path := range f.objects {
		if strings.Contains(path, leaving) && !strings.HasPrefix(path, rule) && !strings.HasPrefix(path, velero) {
			left = append(left, path)
		}
	}
	slices.Sort(left)
	return left
}

func TestOneProjectGoesAndTheOtherStays(t *testing.T) {
	f := setup(t)
	before, all := f.of(staying), f.of("")
	shown := f.must("list", leaving)
	if f.of("") != all || f.writes != 0 {
		t.Fatal("list changed something")
	}
	for _, want := range []string{
		"harbour/harbour-db", "namespaces harbour", "pvc-harbour-db ", "pvc-harbour-uploads", "pvc-harbour-old", "pvc-harbour-orphan",
		"harbour-external-dns", "persistentvolumeclaims uploads", "secrets harbour-db-backup-r2", "deployments web",
	} {
		if !strings.Contains(shown, want) {
			t.Errorf("the list lacks %q:\n%s", want, shown)
		}
	}
	if strings.Contains(shown, staying) {
		t.Errorf("the list names the other project:\n%s", shown)
	}
	code := f.code()
	if out := f.must("delete", leaving, code); !strings.Contains(out, "Deletion date: 2027-03-31") {
		t.Error(out)
	}
	if left := f.goes(); len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
	if f.of(staying) != before {
		t.Fatal("the other project changed")
	}
	out := f.must("check", leaving, "2027-03-31")
	for _, want := range []string{"harbour-db-backups/harbour-db is empty by 2027-04-30", "daily expires on 2027-04-13", "gone: 2027-04-30 at the latest", "allows until 2027-04-30"} {
		if !strings.Contains(out, want) {
			t.Errorf("check lacks %q:\n%s", want, out)
		}
	}

	// A second run changes nothing, whatever code it is given.
	after, writes := f.of(""), f.writes
	f.must("delete", leaving, code)
	f.must("list", leaving)
	if f.of("") != after || f.writes != writes {
		t.Fatal("a second run changed something")
	}
}

// Every write fails once, both before and after it takes effect. Whatever was reached,
// the leftovers are reported, a new list finishes the job and the other project is the same.
func TestStoppingAnywhereIsNoticedAndCanBeFinished(t *testing.T) {
	complete := setup(t)
	complete.must("delete", leaving, complete.code())
	if complete.writes < 7 {
		t.Fatalf("only %d writes", complete.writes)
	}
	for _, afterward := range []bool{false, true} {
		for stop := 1; stop <= complete.writes; stop++ {
			f := setup(t)
			before, code := f.of(staying), f.code()
			f.failWrite, f.afterward = stop, afterward
			if out, err := f.run("delete", leaving, code); err == nil || !strings.Contains(err.Error(), "run list again") {
				t.Fatalf("stop %d (%t) went unnoticed: %v\n%s", stop, afterward, err, out)
			}
			left := f.goes()
			out, err := f.run("check", leaving, "2027-03-31")
			if (err != nil) != (len(left) > 0) {
				t.Fatalf("stop %d (%t): check says %v, but left are %v\n%s", stop, afterward, err, left, out)
			}
			if len(left) > 0 {
				if stop > 1 || afterward {
					writes := f.writes
					if _, err := f.run("delete", leaving, code); err == nil || f.writes != writes {
						t.Fatalf("stop %d (%t): the old code still works", stop, afterward)
					}
				}
				f.must("delete", leaving, f.code())
			}
			if left := f.goes(); len(left) > 0 {
				t.Fatalf("stop %d (%t): left behind %v", stop, afterward, left)
			}
			if f.of(staying) != before {
				t.Fatalf("stop %d (%t): the other project changed", stop, afterward)
			}
		}
	}
}

func TestStorageThatDoesNotGoIsNoticed(t *testing.T) {
	f := setup(t)
	f.stuck = true
	code := f.code()
	if _, err := f.run("delete", leaving, code); err == nil {
		t.Fatal("storage that stayed was reported as gone")
	}
	if _, err := f.run("check", leaving, "2027-03-31"); err == nil {
		t.Fatal("check overlooked storage that stayed")
	}
}

func TestNothingGoesWithoutTheShownListOrTooEarly(t *testing.T) {
	f := setup(t)
	code := f.code()
	f.refused("want:", "delete", leaving)
	f.refused("want:", "delete", leaving, "yes")
	f.refused("want:", "delete", leaving, code, "now")
	f.refused("", "delete", code)
	f.refused("not the list that was shown", "delete", leaving, "0123456789abcdef")
	f.refused("has not ended", "delete", staying, code)
	f.end("2027-04-05", "")
	f.refused("may go before 2027-05-06", "delete", leaving, code)
	f.end("2027-03-01", "")
	f.refused("can ask for a copy until 2027-03-31", "delete", leaving, code)
	f.end("2027-03-01", "2027-04-01")
	f.refused("in the future", "delete", leaving, code)
	if err := os.Remove(filepath.Join(f.root, recordPath)); err != nil {
		t.Fatal(err)
	}
	f.refused("cannot be read", "delete", leaving, code)
	f.end("2027-03-01", "2027-03-05")
	for _, name := range []string{"", "*", "Harbour", "harbour/orchard", "kube-system", "default", "har--bour", "-a"} {
		if _, err := f.run("list", name); err == nil {
			t.Errorf("%q was accepted", name)
		}
	}
	f.volume("pvc-new", leaving, "new", "Released")
	f.refused("not the list that was shown", "delete", leaving, code)
	f.must("delete", leaving, f.code())
}

func TestAProjectStillInUseIsRefused(t *testing.T) {
	f := setup(t)
	f.put("/apis/kro.run/v1alpha1/namespaces/flux-system/tenants/x", map[string]any{"spec": map[string]any{"name": leaving}})
	f.refused("still exists", "list", leaving)
	f = setup(t)
	f.put(core+"namespaces/"+leaving+"-dev", nil)
	f.refused("harbour-dev is still there", "list", leaving)
	f = setup(t)
	f.put(core+"namespaces/"+leaving, map[string]any{"labels": map[string]any{"app.kubernetes.io/managed-by": "Helm"}})
	f.refused("does not belong to a hosted project", "list", leaving)
	f = setup(t)
	f.put(binding+"shared", map[string]any{"subjects": []any{map[string]any{"namespace": leaving}, map[string]any{"namespace": staying}}})
	f.refused("names the project beside others", "list", leaving)
	f = setup(t)
	f.root = t.TempDir()
	f.refused("cannot be read", "list", leaving)
}

func TestAnUnreadableAnswerIsNeverAnEmptyOne(t *testing.T) {
	for _, resource := range []string{
		"/rolebindings", "/objectstores",
		"/namespaces/" + leaving, "/namespaces/" + leaving + "-dev", "/clusters", "/clusterrolebindings", "/persistentvolumes",
		"/longhorn-system/volumes", "/tenants", "/r2bucketlifecycles", "/velero.io/v1/backups", "/backuprepositories", "/secrets",
	} {
		f := setup(t)
		f.failRead = resource
		f.refused("", "list", leaving)
	}
}

func TestBackupsThatWouldOutliveTheAgreementStopTheDeletion(t *testing.T) {
	path := rule + leaving + "-db-backups"
	rules := func(f *fixture) map[string]any {
		return f.objects[path]["spec"].(map[string]any)["forProvider"].(map[string]any)["rules"].([]any)[0].(map[string]any)
	}
	for name, change := range map[string]func(*fixture){
		"no rule":    func(f *fixture) { delete(f.objects, path) },
		"off":        func(f *fixture) { rules(f)["enabled"] = false },
		"one folder": func(f *fixture) { rules(f)["conditions"] = map[string]any{"prefix": "other/"} },
		"30 days": func(f *fixture) {
			rules(f)["deleteObjectsTransition"].(map[string]any)["condition"].(map[string]any)["maxAge"] = int64(2592000)
		},
		"not applied": func(f *fixture) {
			f.objects[path]["status"].(map[string]any)["atProvider"] = map[string]any{"ruleIds": []any{}}
		},
		"not in sync": func(f *fixture) { f.objects[path]["status"].(map[string]any)["conditions"] = []any{} },
	} {
		f := setup(t)
		code := f.code()
		change(f)
		t.Log(name)
		f.refused("its backups would stay", "delete", leaving, code)
	}
	f := setup(t)
	code := f.code()
	f.put(velero+"backups/kept", map[string]any{"status": map[string]any{"expiration": "2027-05-01T00:00:00Z"}})
	f.refused("more than 30 days", "delete", leaving, code)
	f.put(velero+"backups/kept", map[string]any{})
	f.refused("no expiry", "delete", leaving, code)
	f.put(velero+"backups/kept", map[string]any{"spec": map[string]any{"includedNamespaces": []any{staying}}, "status": map[string]any{"expiration": "2028-05-01T00:00:00Z"}})
	f.must("delete", leaving, code)
	// Made after the deletion, so it cannot hold the project.
	f.put(velero+"backups/later", map[string]any{"status": map[string]any{"startTimestamp": "2027-04-20T02:17:00Z", "expiration": "2027-05-04T02:17:00Z"}})
	f.must("check", leaving, "2027-03-31")
}

// The manifests of scripts/new-hosted-backup.sh hold a project back until each is removed.
func TestEveryGeneratedManifestIsFoundInGit(t *testing.T) {
	f := setup(t)
	write(t, filepath.Join(f.root, "k8s/providers/hetzner/apps/openbao/kustomization.yaml"), "resources: []\n")
	if out, err := exec.Command("bash", "../new-hosted-backup.sh", leaving, f.root).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var generated []string
	if err := filepath.WalkDir(f.root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && (strings.Contains(path, "/"+leaving+"/") || strings.Contains(path, "app-"+leaving)) {
			generated = append(generated, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(generated) != 4 {
		t.Fatalf("the generator wrote %v", generated)
	}
	for _, path := range generated {
		only := setup(t)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// Under another name, so that only its content can give it away.
		write(t, filepath.Join(only.root, "k8s/left.yaml"), string(data))
		only.refused("k8s/left.yaml", "list", leaving)
	}
	for _, line := range []string{"path \"sys/policy/app-harbour-readonly\" {", "policies=a,app-harbour-readonly,b", "  - harbour/"} {
		only := setup(t)
		write(t, filepath.Join(only.root, "k8s/job.yaml"), line)
		only.refused("k8s/job.yaml:1", "list", leaving)
	}
	only := setup(t)
	write(t, filepath.Join(only.root, "k8s/other.yaml"), "name: harbour-two\nnamespace: old-harbour-x\n")
	only.must("list", leaving)
	write(t, filepath.Join(only.root, "scripts/migrate-longhorn-v2/host_reboot.go"), "\t\"harbour/harbour-db\": {},\n")
	only.refused("host_reboot.go:1", "list", leaving)
}

func TestSimilarNamesAreShownAndDoNotBlock(t *testing.T) {
	f := setup(t)
	write(t, filepath.Join(f.root, "k8s/other.yaml"), "name: app-harbour-two\n")
	if out := f.must("list", leaving); !strings.Contains(out, "k8s/other.yaml:1") {
		t.Fatalf("a similar name was not shown:\n%s", out)
	}
}

// Without its rule the backups stay for good, also after the project is gone.
func TestCheckNoticesABucketThatWentTooEarly(t *testing.T) {
	f := setup(t)
	f.must("delete", leaving, f.code())
	delete(f.objects, rule+leaving+"-db-backups")
	f.refused("its backups would stay", "check", leaving, "2027-03-31")
}

// A kro project's namespace goes when its removal from Git is deployed. Its volumes stay.
func TestAProjectWhoseNamespaceIsAlreadyGone(t *testing.T) {
	f := setup(t)
	for path := range f.objects {
		if strings.Contains(path, "/namespaces/"+leaving) {
			delete(f.objects, path)
		}
	}
	f.follow()
	delete(f.objects, rule+leaving+"-db-backups")
	f.refused("its backups would stay", "list", leaving)
	f.objects[rule+leaving+"-db-backups"] = newPlatform().objects[rule+leaving+"-db-backups"]
	f.must("delete", leaving, f.code())
	if left := f.goes(); len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// A project whose name starts with the leaving one's keeps everything.
func TestAProjectWithASimilarNameStays(t *testing.T) {
	const similar = "harbour-two"
	f := setup(t)
	f.put(core+"namespaces/"+similar, map[string]any{"labels": map[string]any{"app.kubernetes.io/managed-by": "kro"}})
	f.put(fmt.Sprintf(database, similar), map[string]any{})
	f.put(core+"namespaces/"+similar+"/secrets/key", nil)
	f.volume("pvc-two", similar, similar+"-db-0", "Released")
	f.put(storage+"pvc-two-orphan", map[string]any{"status": map[string]any{"state": "detached", "kubernetesStatus": map[string]any{"namespace": similar}}})
	f.put(binding+"two", map[string]any{"subjects": []any{map[string]any{"namespace": similar}}})
	before := f.of("two")
	if out := f.must("list", leaving); strings.Contains(out, "two") {
		t.Fatalf("the list names the similar project:\n%s", out)
	}
	f.must("delete", leaving, f.code())
	if f.of("two") != before {
		t.Fatal("the similar project changed")
	}
}

// The same names with another UID are other objects, so an old code does not fit them.
func TestAnObjectMadeAgainNeedsANewList(t *testing.T) {
	f := setup(t)
	code := f.code()
	f.objects[core+"persistentvolumes/pvc-harbour-old"]["metadata"].(map[string]any)["uid"] = "made-again"
	f.refused("not the list that was shown", "delete", leaving, code)
}

func TestStorageThatTakesTimeIsWaitedFor(t *testing.T) {
	f := setup(t)
	code := f.code()
	f.slow = 60
	f.must("delete", leaving, code)
	if left := f.goes(); len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// meanwhile runs a deletion during which change happens once, when it reads the
// released volume and has done some reads.
func meanwhile(t *testing.T, prepare func(*fixture), after int, change func(*fixture)) (*fixture, string, error) {
	t.Helper()
	f := setup(t)
	prepare(f)
	code := f.code()
	start, done := f.reads, false
	f.onRead = func(reads int, path string) {
		if !done && reads >= start+after && (path == core+"persistentvolumes/pvc-harbour-old" || path == storage+"pvc-harbour-orphan") {
			done = true
			change(f)
		}
	}
	out, err := f.run("delete", leaving, code)
	f.onRead = nil
	return f, out, err
}

func attach(f *fixture) {
	f.put(attached+"csi-1", map[string]any{"spec": map[string]any{"source": map[string]any{"persistentVolumeName": "pvc-harbour-old"}}})
}

func setState(f *fixture, state string) {
	f.objects[storage+"pvc-harbour-orphan"]["status"].(map[string]any)["state"] = state
}

func nothing(*fixture) {}

func TestStorageInUseIsWaitedForAndNeverDeleted(t *testing.T) {
	const old = core + "persistentvolumes/pvc-harbour-old"
	f, out, err := meanwhile(t, attach, 60, func(f *fixture) { delete(f.objects, attached+"csi-1") })
	if err != nil || len(f.goes()) > 0 {
		t.Fatalf("a volume that detached late was not deleted: %v\n%s", err, out)
	}
	f, _, err = meanwhile(t, attach, 0, nothing)
	if err == nil || f.objects[old] == nil || text(&unstructured.Unstructured{Object: f.objects[old]}, "spec", reclaimPolicy) != "Retain" {
		t.Fatalf("an attached volume was touched: %v", err)
	}
	f, out, err = meanwhile(t, func(f *fixture) { setState(f, "attached") }, 90, func(f *fixture) { setState(f, "detached") })
	if err != nil || len(f.goes()) > 0 {
		t.Fatalf("storage that detached late was not deleted: %v\n%s", err, out)
	}
	f, _, err = meanwhile(t, func(f *fixture) { setState(f, "attached") }, 0, nothing)
	if err == nil || f.objects[storage+"pvc-harbour-orphan"] == nil {
		t.Fatalf("storage in use was deleted: %v", err)
	}
}

// The run is past its checks when the volume changes. Holding it with an attachment first
// makes sure of that.
func TestAVolumeThatChangesDuringTheRunStays(t *testing.T) {
	const old = core + "persistentvolumes/pvc-harbour-old"
	for name, change := range map[string]func(map[string]any){
		"made again": func(pv map[string]any) { pv["metadata"].(map[string]any)["uid"] = "made-again" },
		"claimed again": func(pv map[string]any) {
			pv["spec"].(map[string]any)["claimRef"].(map[string]any)["namespace"] = staying
		},
		"other phase": func(pv map[string]any) { pv["status"].(map[string]any)["phase"] = "Available" },
	} {
		for _, policy := range []string{"Retain", "Delete"} {
			f, _, err := meanwhile(t, func(f *fixture) {
				attach(f)
				f.stuck = true
				f.volume("pvc-harbour-uploads", "elsewhere", "x", "Released")
				f.volume("pvc-harbour-db", "elsewhere", "x", "Released")
			}, 60, func(f *fixture) {
				pv := f.objects[old]
				pv["metadata"].(map[string]any)["resourceVersion"] = "2"
				change(pv)
				pv["spec"].(map[string]any)[reclaimPolicy] = policy
				delete(f.objects, attached+"csi-1")
			})
			if err == nil || !strings.Contains(err.Error(), "no longer the volume") && !strings.Contains(err.Error(), "unexpected phase") {
				t.Errorf("%s, %s: %v", name, policy, err)
			}
			if got := text(&unstructured.Unstructured{Object: f.objects[old]}, "spec", reclaimPolicy); got != policy {
				t.Errorf("%s: the policy became %s", name, got)
			}
		}
	}
}

// The provisioner may drop the PersistentVolume first. Its storage must be gone as well.
func TestStorageThatOutlivesItsVolumeIsNoticed(t *testing.T) {
	f, _, err := meanwhile(t, func(f *fixture) { f.keepStorage = true }, 0, nothing)
	if err == nil || !strings.Contains(err.Error(), "stopped before everything was gone") {
		t.Fatalf("storage without a volume went unnoticed: %v", err)
	}
	f.refused("not gone", "check", leaving, "2027-03-31")
}

func TestSomethingNewDuringTheDeletionIsNoticed(t *testing.T) {
	f := setup(t)
	code := f.code()
	f.onRead = func(int, string) {
		if f.writes > 0 && f.objects[core+"persistentvolumes/pvc-late"] == nil {
			f.volume("pvc-late", leaving, "late", "Released")
		}
	}
	if _, err := f.run("delete", leaving, code); err == nil || !strings.Contains(err.Error(), "appeared during the deletion") {
		t.Fatal(err)
	}
}

func TestAPreviewLeftBehindIsNoticed(t *testing.T) {
	for name, add := range map[string]func(*fixture){
		"volume": func(f *fixture) { f.volume("pvc-p", leaving+"-dev", "db", "Released") },
		"storage": func(f *fixture) {
			f.put(storage+"pvc-q", map[string]any{"status": map[string]any{"kubernetesStatus": map[string]any{"namespace": leaving + "-dev"}}})
		},
		"cluster role binding": func(f *fixture) {
			f.put(binding+"p", map[string]any{"subjects": []any{map[string]any{"namespace": leaving + "-dev"}}})
		},
		"role binding": func(f *fixture) {
			f.put(role+"p", map[string]any{"subjects": []any{map[string]any{"namespace": leaving + "-dev"}}})
		},
	} {
		f := setup(t)
		f.must("delete", leaving, f.code())
		add(f)
		t.Log(name)
		f.refused("preview harbour-dev is still there", "check", leaving, "2027-03-31")
	}
}

func TestAGrantToTheWholeNamespaceIsFound(t *testing.T) {
	for _, name := range []string{"system:serviceaccounts:harbour", "system:serviceaccount:harbour:web"} {
		f := setup(t)
		f.put(role+"group", map[string]any{"subjects": []any{map[string]any{"kind": "Group", "name": name}}})
		if out := f.must("list", leaving); !strings.Contains(out, "kube-system/group") {
			t.Errorf("%s is not on the list:\n%s", name, out)
		}
	}
}

func TestBackupsElsewhereStopTheDeletion(t *testing.T) {
	f := setup(t)
	f.put("/apis/barmancloud.cnpg.io/v1/namespaces/harbour/objectstores/second", map[string]any{
		"spec": map[string]any{"configuration": map[string]any{"destinationPath": "s3://harbour-db-backups-old/x"}},
	})
	f.refused("also backed up", "list", leaving)
	f = setup(t)
	f.objects[fmt.Sprintf(database, leaving)]["spec"] = map[string]any{"backup": map[string]any{"barmanObjectStore": map[string]any{"destinationPath": "s3://shared/harbour"}}}
	f.refused("also backed up", "list", leaving)
}

func TestCheckLooksAtTheDatesOfTheCopies(t *testing.T) {
	f := setup(t)
	f.must("delete", leaving, f.code())
	f.refused("in the future", "check", leaving, "2027-04-01")
	out := f.must("check", leaving, "2027-03-01")
	if !strings.Contains(out, "daily was made on 2027-03-30, after the deletion date") {
		t.Errorf("a skipped copy is not shown:\n%s", out)
	}
	if strings.Contains(out, staying) {
		t.Errorf("check names the other project:\n%s", out)
	}
	f.now = func() time.Time { return today.AddDate(0, 1, 0) }
	f.refused("still there", "check", leaving, "2027-03-31")
}

func TestTheDeletionDateIsWhenEverythingWasGone(t *testing.T) {
	f := setup(t)
	code := f.code()
	f.now = func() time.Time {
		if f.writes > 0 {
			return today.Add(24 * time.Hour)
		}
		return today
	}
	if out := f.must("delete", leaving, code); !strings.Contains(out, "Deletion date: 2027-04-01") {
		t.Error(out)
	}
}

func TestALateDeletionSaysSo(t *testing.T) {
	f := setup(t)
	f.end("2027-02-20", "")
	if out := f.must("delete", leaving, f.code()); !strings.Contains(out, "8 days ago") {
		t.Error(out)
	}
	f = setup(t)
	if out := f.must("delete", leaving, f.code()); strings.Contains(out, "Late") {
		t.Error(out)
	}
}

func TestAVolumeThatIsReleasedLateIsWaitedFor(t *testing.T) {
	f, out, err := meanwhile(t, func(f *fixture) {
		f.stayBound = "pvc-harbour-old"
		f.volume("pvc-harbour-old", leaving, "gone", "Bound")
	}, 60, func(f *fixture) {
		f.stayBound = ""
		f.follow()
	})
	if err != nil || len(f.goes()) > 0 {
		t.Fatalf("a volume that was released late was not deleted: %v\n%s", err, out)
	}
}

// The 30th day is the customer's until midnight in Denmark, in winter and in summer.
func TestTheLastDayBelongsToTheCustomer(t *testing.T) {
	for lastDay, first := range map[string]time.Time{
		"2027-01-10": time.Date(2027, 2, 9, 23, 0, 0, 0, time.UTC),
		"2027-03-01": time.Date(2027, 3, 31, 22, 0, 0, 0, time.UTC),
	} {
		f := setup(t)
		f.end(lastDay, "")
		f.now = func() time.Time { return first.Add(-time.Second) }
		code := f.code()
		f.refused("can ask for a copy", "delete", leaving, code)
		f.now = func() time.Time { return first }
		if out, err := f.run("delete", leaving, code); err != nil && !strings.Contains(err.Error(), "Velero") {
			t.Errorf("%s: %v\n%s", lastDay, err, out)
		}
	}
}

func TestTwoVolumesOnOneStorageStopTheDeletion(t *testing.T) {
	for _, other := range []string{staying, leaving} {
		f := setup(t)
		f.volume("pvc-twin", other, "twin", "Released")
		f.objects[core+"persistentvolumes/pvc-twin"]["spec"].(map[string]any)["csi"].(map[string]any)["volumeHandle"] = "pvc-harbour-old"
		f.refused("share one storage", "list", leaving)
	}
	f := setup(t)
	f.volume("pvc-twin", staying, "twin", "Released")
	f.objects[core+"persistentvolumes/pvc-twin"]["spec"].(map[string]any)["csi"].(map[string]any)["volumeHandle"] = "pvc-orchard-old"
	f.must("list", leaving)
}

// Velero makes a record again when it reads a backup back, so its own age says nothing.
func TestABackupReadBackLaterStillCounts(t *testing.T) {
	f := setup(t)
	f.must("delete", leaving, f.code())
	for _, start := range []string{"2027-03-20T02:17:00Z", ""} {
		f.put(velero+"backups/again", map[string]any{
			"creationTimestamp": "2027-04-20T02:17:00Z",
			"status":            map[string]any{"startTimestamp": start, "expiration": "2027-05-20T02:17:00Z"},
		})
		f.refused("more than 30 days", "check", leaving, "2027-03-31")
	}
}

func (f *fixture) backups(lines string) {
	f.t.Helper()
	write(f.t, filepath.Join(f.root, recordPath), "projects:\n  - project: "+leaving+"\n    lastDay: \""+ended+"\"\n"+lines)
}

// Flux may have removed the store already while the database still runs.
func TestTheRecordKnowsTheBackupsWhenTheStoreIsGone(t *testing.T) {
	f := setup(t)
	delete(f.objects, fmt.Sprintf(objectStore, leaving))
	f.backups("")
	f.refused("the record says there are none", "list", leaving)
	f.backups("    backups:\n      - s3://harbour-db-backups/harbour-db\n      - s3://elsewhere/harbour\n")
	f.refused("no active rule deletes s3://elsewhere/harbour", "list", leaving)
	delete(f.objects, rule+leaving+"-db-backups")
	f.backups("    backups:\n      - s3://platform-backups/cnpg/harbour-db\n")
	f.refused("no active rule deletes s3://platform-backups/cnpg/harbour-db", "list", leaving)
}

// A shared bucket is fine when a rule covers the project's own folder there.
func TestARuleForOneFolderCoversOnlyThatFolder(t *testing.T) {
	for prefix, covered := range map[string]bool{"cnpg/harbour-db/": true, "cnpg/": true, "cnpg/orchard-db/": false, "cnpg/harbour-db/base/": false} {
		f := setup(t)
		delete(f.objects, fmt.Sprintf(objectStore, leaving))
		delete(f.objects, rule+leaving+"-db-backups")
		f.backups("    backups:\n      - s3://orchard-db-backups/cnpg/harbour-db\n")
		f.objects[rule+staying+"-db-backups"]["spec"].(map[string]any)["forProvider"].(map[string]any)["rules"].([]any)[0].(map[string]any)["conditions"] = map[string]any{"prefix": prefix}
		if _, err := f.run("list", leaving); (err == nil) != covered {
			t.Errorf("%s: %v", prefix, err)
		}
	}
}

func TestAProjectWithoutADatabase(t *testing.T) {
	f := setup(t)
	delete(f.objects, fmt.Sprintf(objectStore, leaving))
	delete(f.objects, fmt.Sprintf(database, leaving))
	f.backups("")
	f.refused("which the record does not say", "list", leaving)
	delete(f.objects, rule+leaving+"-db-backups")
	f.must("delete", leaving, f.code())
	if out := f.must("check", leaving, "2027-03-31"); !strings.Contains(out, "gone: 2027-04-13 at the latest") {
		t.Error(out)
	}
}

func TestNothingGoesOnTheLastDayItself(t *testing.T) {
	f := setup(t)
	f.end("2027-03-31", "2027-03-31")
	f.refused("is not over yet", "delete", leaving, f.code())
}

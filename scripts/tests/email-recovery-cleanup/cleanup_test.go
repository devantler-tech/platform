package cleanup_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type object = map[string]any

// The reviewed identities the workflow pins (#6256). The fixture serves the
// same names and UIDs, so a changed pin fails these tests.
const (
	name   = "email-data-recovery-46255217884"
	volume = "pvc-c8be7679-3d64-47b6-8191-b44d6ef9c0a5"

	namespacePath  = "/api/v1/namespaces/" + name
	velero         = "/api/v1/namespaces/velero"
	mail           = "/api/v1/namespaces/private-mail/persistentvolumeclaims/"
	attachmentPath = "/apis/storage.k8s.io/v1/volumeattachments/csi-copy"
	backupPath     = "/apis/velero.io/v1/namespaces/velero/backups/" + name + "-backup"
)

var (
	uids = map[string]string{
		"reader":    "f087c80c-8509-43be-9112-ebfd5394214b",
		"claim":     "2c007e22-78c8-45be-8dfa-88696cfac203",
		"volume":    "d59875ce-9016-4315-b065-75696996dcf2",
		"backend":   "2cbcdd80-94e7-41de-8314-49d014329459",
		"transfer":  "f0f7ba58-5234-461f-93dd-f619547cf85d",
		"namespace": "909dd53c-59f6-4918-9533-4c905dccd819",
		"class":     "932bee42-4158-4447-91b3-5ba2972ae01d",
	}
	paths = map[string]string{
		"reader":    namespacePath + "/pods/reader",
		"claim":     namespacePath + "/persistentvolumeclaims/data",
		"volume":    "/api/v1/persistentvolumes/" + volume,
		"backend":   "/apis/longhorn.io/v1beta2/namespaces/longhorn-system/volumes/" + volume,
		"transfer":  "/apis/velero.io/v2alpha1/namespaces/velero/datadownloads/" + name + "-download",
		"namespace": namespacePath,
		"class":     "/apis/storage.k8s.io/v1/storageclasses/" + name,
	}
	// The objects in their removal order, and those the run itself deletes.
	order     = []string{"reader", "claim", "volume", "backend", "transfer", "namespace", "class"}
	deletable = []string{"reader", "claim", "transfer", "namespace", "class"}
	// The claims the manifests declare in the mail namespace.
	servingClaims = []string{"email-data-encrypted", "email-data-encrypted-v2", "private-mail-data"}
	resourceLists = map[string][]object{
		"/api/v1": {
			{"name": "namespaces", "singularName": "namespace", "kind": "Namespace"},
			{"name": "persistentvolumes", "singularName": "persistentvolume", "kind": "PersistentVolume"},
			{"name": "persistentvolumeclaims", "singularName": "persistentvolumeclaim", "kind": "PersistentVolumeClaim", "namespaced": true},
			{"name": "pods", "singularName": "pod", "kind": "Pod", "namespaced": true},
			{"name": "services", "singularName": "service", "kind": "Service", "namespaced": true},
		},
		"/apis/apps/v1": {
			{"name": "deployments", "kind": "Deployment", "namespaced": true},
			{"name": "statefulsets", "kind": "StatefulSet", "namespaced": true},
			{"name": "daemonsets", "kind": "DaemonSet", "namespaced": true},
			{"name": "replicasets", "kind": "ReplicaSet", "namespaced": true},
		},
		"/apis/batch/v1": {
			{"name": "jobs", "kind": "Job", "namespaced": true},
			{"name": "cronjobs", "kind": "CronJob", "namespaced": true},
		},
		"/apis/storage.k8s.io/v1": {
			{"name": "storageclasses", "singularName": "storageclass", "kind": "StorageClass"},
			{"name": "volumeattachments", "singularName": "volumeattachment", "kind": "VolumeAttachment"},
		},
		// Longhorn serves a resource of the same name, which is not the CSI one.
		"/apis/longhorn.io/v1beta2": {
			{"name": "volumes", "singularName": "volume", "kind": "Volume", "namespaced": true},
			{"name": "volumeattachments", "singularName": "volumeattachment", "kind": "VolumeAttachment", "namespaced": true},
		},
		"/apis/velero.io/v2alpha1": {{"name": "datadownloads", "singularName": "datadownload", "kind": "DataDownload", "namespaced": true}},
	}
)

// Keep the real shell, JSON parser and kubectl. Only the remote API is replaced;
// in particular kubectl must transmit DeleteOptions rather than a name-only delete.
type apiFixture struct {
	mu      sync.Mutex
	objects map[string]object
	// An object here goes away once it has been read that many times more.
	vanishing map[string]int
	// Objects that stay although their deletion was accepted.
	stuck map[string]bool
	// A read of this path fails with this code, from the first delete on when
	// failAfterDelete is set.
	failPath        string
	failCode        int
	failAfterDelete bool
	// onDelete runs before a delete is judged, afterDelete once it was accepted.
	onDelete, afterDelete func(stage string)
	// The wait the step may take, in seconds.
	timeout int

	reads        [2][]string // before and after the first delete
	requested    []string    // the stages a delete was sent for
	unsafe       []string    // deletes the order must prevent
	replacedGone bool
}

func (a *apiFixture) add(path, version, kind, uid string, body object) object {
	parts := strings.Split(path, "/")
	metadata := object{"name": parts[len(parts)-1], "uid": uid, "resourceVersion": "1"}
	if i := slices.Index(parts, "namespaces"); i >= 0 && i+2 < len(parts) {
		metadata["namespace"] = parts[i+1]
	}
	data := object{"apiVersion": version, "kind": kind, "metadata": metadata}
	maps.Copy(data, body)
	a.objects[path] = data
	return data
}

func (a *apiFixture) addStage(stage string) {
	path, uid := paths[stage], uids[stage]
	switch stage {
	case "reader":
		a.add(path, "v1", "Pod", uid, object{"spec": object{"volumes": []object{
			{"name": "data", "persistentVolumeClaim": object{"claimName": "data"}}, {"name": "tmp", "emptyDir": object{}},
		}}, "status": object{"phase": "Running"}})
	case "claim":
		a.add(path, "v1", "PersistentVolumeClaim", uid, object{"spec": object{"volumeName": volume, "storageClassName": name}, "status": object{"phase": "Bound"}})
	case "volume":
		a.add(path, "v1", "PersistentVolume", uid, object{"spec": object{
			"storageClassName": name, "persistentVolumeReclaimPolicy": "Delete",
			"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": volume},
			"claimRef": object{"namespace": name, "name": "data", "uid": uids["claim"]},
		}})
	case "backend":
		a.add(path, "longhorn.io/v1beta2", "Volume", uid, object{
			"spec":   object{"encrypted": true},
			"status": object{"state": "attached", "kubernetesStatus": object{"namespace": name, "pvcName": "data", "pvName": volume, "lastPVCRefAt": ""}},
		})
	case "transfer":
		a.add(path, "velero.io/v2alpha1", "DataDownload", uid, object{"spec": object{"targetVolume": object{"namespace": name, "pvc": "data", "pv": ""}}, "status": object{"phase": "Completed"}})
	case "namespace":
		a.add(path, "v1", "Namespace", uid, nil)["metadata"].(object)["labels"] = object{"app.kubernetes.io/part-of": "email-data-recovery", "email.devantler.tech/data-recovery": "46255217884"}
	case "class":
		a.add(path, "storage.k8s.io/v1", "StorageClass", uid, object{"provisioner": "driver.longhorn.io", "reclaimPolicy": "Delete"})
	}
}

// newAPI serves production as it was after run 46255217884, without the stages
// that an earlier removal run already removed.
func newAPI(gone ...string) *apiFixture {
	a := &apiFixture{objects: map[string]object{}, vanishing: map[string]int{}, stuck: map[string]bool{}, timeout: 90}
	for _, claim := range servingClaims {
		a.add(mail+claim, "v1", "PersistentVolumeClaim", "uid-"+claim, object{"spec": object{"volumeName": "pvc-serving-" + claim}, "status": object{"phase": "Bound"}})
	}
	a.add(backupPath, "velero.io/v1", "Backup", "e9098a42-b6b2-45e4-9b3e-ad75c4be9957", nil)
	// Another class's volume, another volume's attachment, and Velero's own pod.
	a.add("/api/v1/persistentvolumes/pvc-other", "v1", "PersistentVolume", "uid-other", object{"spec": object{"storageClassName": "email-encrypted-v2"}})
	a.add("/apis/storage.k8s.io/v1/volumeattachments/csi-other", "storage.k8s.io/v1", "VolumeAttachment", "uid-attachment-other", object{"spec": object{"source": object{"persistentVolumeName": "pvc-other"}}})
	a.add(velero+"/pods/velero-0", "v1", "Pod", "uid-velero", nil)
	for _, stage := range order {
		if !slices.Contains(gone, stage) {
			a.addStage(stage)
		}
	}
	if !slices.Contains(gone, "reader") {
		a.attach()
	}
	// An earlier run's claim removal is still releasing the volume.
	if slices.Contains(gone, "claim") {
		a.release()
	}
	return a
}

func (a *apiFixture) attach() {
	a.add(attachmentPath, "storage.k8s.io/v1", "VolumeAttachment", "uid-attachment", object{"spec": object{"attacher": "driver.longhorn.io", "source": object{"persistentVolumeName": volume}}})
}

// release lets the Delete policy take the volume and the Longhorn volume.
func (a *apiFixture) release() {
	for stage, reads := range map[string]int{"backend": 3, "volume": 4} {
		if a.timeout < 10 {
			reads = 1 // A short wait tests what never leaves, so the rest goes at once.
		}
		if !a.stuck[stage] {
			a.vanishing[paths[stage]] = reads
		}
	}
}

func (a *apiFixture) meta(stage string) object { return a.objects[paths[stage]]["metadata"].(object) }
func (a *apiFixture) field(stage string, keys ...string) object {
	data := a.objects[paths[stage]]
	for _, key := range keys {
		data = data[key].(object)
	}
	return data
}

// foreign adds an object that is not the copy's, of the kind its path names.
func (a *apiFixture) foreign(path string, body object) {
	for group, resources := range resourceLists {
		for _, resource := range resources {
			if strings.HasPrefix(path, group+"/") && strings.Contains(path, "/"+resource["name"].(string)+"/") {
				a.add(path, strings.TrimPrefix(strings.TrimPrefix(group, "/apis/"), "/api/"), resource["kind"].(string), "uid-foreign", body)
			}
		}
	}
}

func stageOf(path string) string {
	for stage, candidate := range paths {
		if candidate == path {
			return stage
		}
	}
	return path
}

// read returns a stored object, taking away one that has been read often enough.
func (a *apiFixture) read(path string) (object, bool) {
	if left, ok := a.vanishing[path]; ok {
		if left <= 1 {
			delete(a.vanishing, path)
			delete(a.objects, path)
		} else {
			a.vanishing[path] = left - 1
		}
	}
	data, ok := a.objects[path]
	return data, ok
}

func (a *apiFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	write := func(code int, data any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(data)
	}
	status := func(code int, reason string) {
		write(code, object{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": reason, "code": code, "message": reason})
	}
	path := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		a.get(path, write, status)
	case http.MethodDelete:
		a.delete(path, r, write, status)
	default:
		a.unsafe = append(a.unsafe, r.Method+" "+path)
		status(405, "MethodNotAllowed")
	}
}

func (a *apiFixture) get(path string, write func(int, any), status func(int, string)) {
	switch path {
	case "/api":
		write(200, object{"apiVersion": "v1", "kind": "APIVersions", "versions": []string{"v1"}})
		return
	case "/apis":
		groups := []object{}
		// Longhorn first, so a resource name without its group is the wrong one.
		for _, group := range []string{"longhorn.io/v1beta2", "apps/v1", "batch/v1", "storage.k8s.io/v1", "velero.io/v2alpha1"} {
			domain, version, _ := strings.Cut(group, "/")
			v := object{"groupVersion": group, "version": version}
			groups = append(groups, object{"name": domain, "versions": []object{v}, "preferredVersion": v})
		}
		write(200, object{"apiVersion": "v1", "kind": "APIGroupList", "groups": groups})
		return
	}
	if resources, ok := resourceLists[path]; ok {
		list := []object{}
		for _, resource := range resources {
			copied := maps.Clone(resource)
			copied["verbs"] = []string{"get", "list", "delete"}
			if copied["namespaced"] == nil {
				copied["namespaced"] = false
			}
			list = append(list, copied)
		}
		write(200, object{"apiVersion": "v1", "kind": "APIResourceList", "groupVersion": strings.TrimPrefix(strings.TrimPrefix(path, "/apis/"), "/api/"), "resources": list})
		return
	}
	deleting := len(a.requested) > 0
	phase := 0
	if deleting {
		phase = 1
	}
	a.reads[phase] = append(a.reads[phase], path)
	if path == a.failPath && deleting == a.failAfterDelete {
		status(a.failCode, http.StatusText(a.failCode))
		return
	}
	parts := strings.Split(path, "/")
	last := parts[len(parts)-1]
	for group, resources := range resourceLists {
		if !strings.HasPrefix(path, group+"/") {
			continue
		}
		for _, resource := range resources {
			if last != resource["name"] {
				continue
			}
			items := []object{}
			for _, key := range slices.Sorted(maps.Keys(a.objects)) {
				rest, found := strings.CutPrefix(key, path+"/")
				if !found || strings.Contains(rest, "/") {
					continue
				}
				if data, ok := a.read(key); ok {
					items = append(items, data)
				}
			}
			write(200, object{"apiVersion": "v1", "kind": "List", "items": items})
			return
		}
	}
	if data, ok := a.read(path); ok {
		write(200, data)
		return
	}
	status(404, "NotFound")
}

// unsafeDelete names what a delete at this moment would break.
func (a *apiFixture) unsafeDelete(stage string) string {
	present := func(path string) bool { _, ok := a.objects[path]; return ok }
	switch {
	case !slices.Contains(deletable, stage):
		return "never deletable"
	case stage == "claim" && (present(paths["reader"]) || present(attachmentPath)):
		return "claim in use"
	case stage != "reader" && stage != "claim" && (present(paths["volume"]) || present(paths["backend"])):
		return "volume outlives its key"
	case stage == "namespace" && present(paths["transfer"]):
		return "namespace before transfer"
	case stage == "namespace" && slices.ContainsFunc(slices.Collect(maps.Keys(a.objects)), func(key string) bool { return strings.HasPrefix(key, namespacePath+"/") }):
		return "namespace in use"
	}
	return ""
}

func (a *apiFixture) delete(path string, r *http.Request, write func(int, any), status func(int, string)) {
	stage := stageOf(path)
	a.requested = append(a.requested, stage)
	if a.onDelete != nil {
		a.onDelete(stage)
	}
	if reason := a.unsafeDelete(stage); reason != "" {
		a.unsafe = append(a.unsafe, stage+": "+reason)
	}
	data, ok := a.objects[path]
	if !ok {
		status(404, "NotFound")
		return
	}
	var options struct {
		Preconditions      struct{ UID string }
		PropagationPolicy  string
		GracePeriodSeconds *int
	}
	_ = json.NewDecoder(r.Body).Decode(&options)
	if options.PropagationPolicy != "Foreground" || options.GracePeriodSeconds != nil {
		a.unsafe = append(a.unsafe, stage+": forced")
	}
	uid := data["metadata"].(object)["uid"]
	if options.Preconditions.UID != "" && options.Preconditions.UID != uid {
		status(409, "Conflict")
		return
	}
	if uid == "replacement-uid" {
		a.replacedGone = true
	}
	if !a.stuck[stage] {
		delete(a.objects, path)
	}
	switch stage {
	case "reader":
		// The pod is gone, so the node unstages the volume and the attach-detach
		// controller removes its attachment: an ordinary detach.
		if !a.stuck["attachment"] {
			delete(a.objects, attachmentPath)
		}
	case "claim":
		a.release()
	case "namespace":
		for key := range a.objects {
			if strings.HasPrefix(key, namespacePath+"/") {
				delete(a.objects, key)
			}
		}
	}
	if a.afterDelete != nil {
		a.afterDelete(stage)
	}
	write(200, object{"apiVersion": "v1", "kind": "Status", "status": "Success", "code": 200})
}

type step struct {
	Name, Run string
	Env       map[string]string
}

type workflow struct {
	On          map[string]object `yaml:"on"`
	Permissions map[string]string
	Concurrency struct {
		Group  string
		Cancel bool `yaml:"cancel-in-progress"`
		Queue  string
	}
	Jobs map[string]struct {
		RunsOn      string `yaml:"runs-on"`
		Timeout     int    `yaml:"timeout-minutes"`
		Environment string
		Permissions map[string]string
		Env         map[string]string
		Steps       []step
	}
}

func readWorkflow(t *testing.T) workflow {
	t.Helper()
	raw, err := os.ReadFile("../../../.github/workflows/remove-email-recovery-copy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	if len(w.Jobs) != 1 || len(w.Jobs["remove"].Steps) != 3 {
		t.Fatal("want one job with the dispatch guard, the client and the removal")
	}
	return w
}

func runRemoval(t *testing.T, a *apiFixture) (string, error) {
	t.Helper()
	for _, tool := range []string{"kubectl", "jq", "bash", "cmp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("native workflow dependency %s is required: %v", tool, err)
		}
	}
	script := readWorkflow(t).Jobs["remove"].Steps[2].Run
	// Shorter waits only; every check and the order of operations are the step's own.
	for from, to := range map[string]string{
		"removal_timeout=180\n": fmt.Sprintf("removal_timeout=%d\n", a.timeout),
		"release_timeout=600\n": fmt.Sprintf("release_timeout=%d\n", a.timeout),
		"sleep 2\n":             "sleep 0.1\n",
	} {
		if !strings.Contains(script, from) {
			t.Fatalf("the production removal step or its wait %q is missing", from)
		}
		script = strings.ReplaceAll(script, from, to)
	}
	server := httptest.NewServer(a)
	defer server.Close()
	// No ambient kubeconfig, credentials, discovery cache or production endpoint.
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: fixture\n  cluster:\n    server: %s\ncontexts:\n- name: admin@prod\n  context:\n    cluster: fixture\n    user: fixture\nusers:\n- name: fixture\n  user: {}\n", server.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-euo", "pipefail", "-c", script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(), "KUBE_CONFIG=" + config}
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("removal stalled against the isolated API: %s", output)
	}
	for line := range strings.Lines(string(output)) {
		if !strings.HasPrefix(line, "EMAIL_RECOVERY_COPY_REMOVAL=") || strings.Contains(line, volume) || strings.Contains(line, "private-mail") {
			t.Fatalf("only fixed verdict lines may be printed, got %q", line)
		}
	}
	if len(a.unsafe) != 0 || a.replacedGone {
		t.Fatalf("the removal sent an unsafe request: %v replacedGone=%v output=%s", a.unsafe, a.replacedGone, output)
	}
	return string(output), err
}

func completed(t *testing.T, a *apiFixture, wantDeletes ...string) {
	t.Helper()
	output, err := runRemoval(t, a)
	if err != nil || !strings.HasSuffix(output, "EMAIL_RECOVERY_COPY_REMOVAL=COMPLETE serving=UNCHANGED\n") {
		t.Fatalf("the removal did not complete: err=%v output=%s", err, output)
	}
	if !slices.Equal(a.requested, wantDeletes) {
		t.Fatalf("want deletes %v, got %v", wantDeletes, a.requested)
	}
	for _, stage := range order {
		if !strings.Contains(output, "EMAIL_RECOVERY_COPY_REMOVAL=REMOVED object="+stage+"\n") {
			t.Fatalf("%s was not reported removed: %s", stage, output)
		}
		if _, ok := a.objects[paths[stage]]; ok {
			t.Fatalf("%s remains", stage)
		}
	}
	// What was never the copy's: the serving claims, the backup and the others.
	if len(a.objects) != len(servingClaims)+4 || a.objects[backupPath] == nil {
		t.Fatalf("an object outside the copy was removed: %v", slices.Sorted(maps.Keys(a.objects)))
	}
}

func refused(t *testing.T, a *apiFixture, stage string, wantDeletes ...string) {
	t.Helper()
	output, err := runRemoval(t, a)
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 2 || !strings.HasSuffix(output, "EMAIL_RECOVERY_COPY_REMOVAL=REFUSED stage="+stage+"\n") || strings.Contains(output, "=COMPLETE") {
		t.Fatalf("want a refusal at %s: err=%v output=%s", stage, err, output)
	}
	if !slices.Equal(a.requested, wantDeletes) {
		t.Fatalf("want deletes %v, got %v", wantDeletes, a.requested)
	}
}

func TestRemovesTheCopyInOrder(t *testing.T) {
	t.Parallel()
	completed(t, newAPI(), deletable...)
}

func TestResumesFromEveryPrefix(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		gone    []string
		deletes []string
	}{
		{[]string{"reader"}, deletable[1:]},
		{[]string{"reader", "claim"}, deletable[2:]},
		{[]string{"reader", "claim", "backend"}, deletable[2:]},
		{[]string{"reader", "claim", "volume"}, deletable[2:]},
		{order[:4], deletable[2:]},
		{order[:5], deletable[3:]},
		{order[:6], deletable[4:]},
		{order, nil},
	} {
		t.Run(strings.Join(tt.gone, "+"), func(t *testing.T) {
			t.Parallel()
			completed(t, newAPI(tt.gone...), tt.deletes...)
		})
	}
	t.Run("claim gone and still detaching", func(t *testing.T) {
		t.Parallel()
		a := newAPI("reader", "claim")
		a.attach()
		a.vanishing[attachmentPath] = 2
		completed(t, a, deletable[2:]...)
	})
	t.Run("Longhorn references cleared", func(t *testing.T) {
		t.Parallel()
		a := newAPI("reader", "claim", "volume")
		a.field("backend", "status")["kubernetesStatus"] = object{"namespace": "", "pvcName": "", "pvName": ""}
		completed(t, a, deletable[2:]...)
	})
}

// An object another run already asked to delete is waited on, not deleted again.
func TestTerminatingObjectsAreOnlyWaitedOn(t *testing.T) {
	t.Parallel()
	for i, stage := range deletable {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			a := newAPI(order[:slices.Index(order, stage)]...)
			a.meta(stage)["deletionTimestamp"] = "2026-11-29T20:00:00Z"
			a.vanishing[paths[stage]] = 4
			if stage == "reader" {
				a.vanishing[attachmentPath] = 2
			}
			if stage == "claim" {
				// Claims are also read by the inventory.
				a.vanishing[paths[stage]] = 5
				a.release()
			}
			completed(t, a, deletable[i+1:]...)
		})
	}
}

func TestRefusesBeforeTheFirstDelete(t *testing.T) {
	t.Parallel()
	set := func(stage string, value any, keys ...string) func(*apiFixture) {
		return func(a *apiFixture) { a.field(stage, keys[:len(keys)-1]...)[keys[len(keys)-1]] = value }
	}
	addTo := func(path string, body object) func(*apiFixture) {
		return func(a *apiFixture) { a.foreign(path, body) }
	}
	servingField := func(claim string, value any, keys ...string) func(*apiFixture) {
		return func(a *apiFixture) {
			data := a.objects[mail+claim]
			for _, key := range keys[:len(keys)-1] {
				data = data[key].(object)
			}
			data[keys[len(keys)-1]] = value
		}
	}
	type refusal struct {
		name, stage string
		gone        []string
		change      func(*apiFixture)
	}
	cases := []refusal{
		{"namespace of another kind", "namespace-identity", nil, set("namespace", "other", "metadata", "labels", "app.kubernetes.io/part-of")},
		{"namespace of another run", "namespace-identity", nil, set("namespace", "42818236850", "metadata", "labels", "email.devantler.tech/data-recovery")},
		{"namespace without labels", "namespace-identity", nil, set("namespace", nil, "metadata", "labels")},
		{"reader of another claim", "reader-identity", nil, set("reader", []object{{"name": "data", "persistentVolumeClaim": object{"claimName": "other"}}}, "spec", "volumes")},
		{"claim not bound", "claim-identity", nil, set("claim", "Lost", "status", "phase")},
		{"claim of another volume", "claim-identity", nil, set("claim", "pvc-other", "spec", "volumeName")},
		{"claim of another class", "claim-identity", nil, set("claim", "longhorn", "spec", "storageClassName")},
		{"volume of another class", "volume-identity", nil, set("volume", "longhorn", "spec", "storageClassName")},
		{"volume that is retained", "volume-identity", nil, set("volume", "Retain", "spec", "persistentVolumeReclaimPolicy")},
		{"volume of another driver", "volume-identity", nil, set("volume", "csi.hetzner.cloud", "spec", "csi", "driver")},
		{"volume of another handle", "volume-identity", nil, set("volume", "pvc-other", "spec", "csi", "volumeHandle")},
		{"volume claimed elsewhere", "volume-identity", nil, set("volume", "private-mail", "spec", "claimRef", "namespace")},
		{"volume of another claim name", "volume-identity", nil, set("volume", "other", "spec", "claimRef", "name")},
		{"volume of another claim", "volume-identity", nil, set("volume", "uid-other", "spec", "claimRef", "uid")},
		{"volume unclaimed", "volume-identity", []string{"reader", "claim"}, set("volume", nil, "spec", "claimRef")},
		{"backend not encrypted", "backend-identity", nil, set("backend", false, "spec", "encrypted")},
		{"backend of another namespace", "backend-identity", nil, set("backend", "private-mail", "status", "kubernetesStatus", "namespace")},
		{"backend of another claim", "backend-identity", nil, set("backend", "other", "status", "kubernetesStatus", "pvcName")},
		{"backend of another volume", "backend-identity", nil, set("backend", "pvc-other", "status", "kubernetesStatus", "pvName")},
		{"backend unreferenced while claimed", "backend-identity", nil, set("backend", "", "status", "kubernetesStatus", "pvName")},
		{"released backend of another namespace", "backend-identity", []string{"reader", "claim", "volume"}, set("backend", "private-mail", "status", "kubernetesStatus", "namespace")},
		{"released backend of another claim", "backend-identity", []string{"reader", "claim", "volume"}, set("backend", "other", "status", "kubernetesStatus", "pvcName")},
		{"released backend of another volume", "backend-identity", []string{"reader", "claim", "volume"}, set("backend", "pvc-other", "status", "kubernetesStatus", "pvName")},
		{"transfer unfinished", "transfer-identity", nil, set("transfer", "InProgress", "status", "phase")},
		{"transfer to another namespace", "transfer-identity", nil, set("transfer", "private-mail", "spec", "targetVolume", "namespace")},
		{"transfer to another claim", "transfer-identity", nil, set("transfer", "other", "spec", "targetVolume", "pvc")},
		{"class of another provisioner", "class-identity", nil, set("class", "csi.hetzner.cloud", "provisioner")},
		{"class that retains", "class-identity", nil, set("class", "Retain", "reclaimPolicy")},
		{"class used by another volume", "class-users", nil, addTo("/api/v1/persistentvolumes/pvc-foreign", object{"spec": object{"storageClassName": name}})},
		{"transfer helper pod", "helpers", nil, addTo(velero+"/pods/"+name+"-download", nil)},
		{"transfer helper claim", "helpers", nil, addTo(velero+"/persistentvolumeclaims/"+name+"-download", nil)},
		{"transfer helper cache", "helpers", nil, addTo(velero+"/persistentvolumeclaims/"+name+"-download-cache", nil)},
		// An unexpected shape refuses without printing the parser's error.
		{"unreadable helper listing", "helpers", nil, func(a *apiFixture) {
			a.objects[velero+"/pods/velero-0"]["metadata"].(object)["name"] = nil
		}},
		{"serving claim of the copy's volume", "serving-binding", nil, servingField("private-mail-data", volume, "spec", "volumeName")},
		{"order: claim gone, reader present", "order", []string{"claim"}, nil},
		{"order: volume gone, claim present", "order", []string{"reader", "volume"}, nil},
		{"order: backend gone, claim present", "order", []string{"reader", "backend"}, nil},
		{"order: transfer gone, volume present", "order", []string{"reader", "claim", "backend", "transfer"}, nil},
		{"order: transfer gone, backend present", "order", []string{"reader", "claim", "volume", "transfer"}, nil},
		{"order: namespace gone, transfer present", "order", []string{"reader", "claim", "volume", "backend", "namespace"}, nil},
		{"order: class gone, namespace present", "order", []string{"reader", "claim", "volume", "backend", "transfer", "class"}, nil},
	}
	for _, stage := range order {
		gone := order[:slices.Index(order, stage)]
		if stage == "backend" || stage == "volume" {
			gone = []string{"reader", "claim"}
		}
		cases = append(
			cases,
			refusal{stage + " replaced", stage + "-replaced", nil, set(stage, "uid-other", "metadata", "uid")},
			refusal{stage + " replaced on resume", stage + "-replaced", gone, set(stage, "uid-other", "metadata", "uid")},
			refusal{stage + " without a UID", stage + "-replaced", nil, set(stage, nil, "metadata", "uid")},
			refusal{stage + " recreated after the removal", stage + "-replaced", order, func(a *apiFixture) {
				a.addStage(stage)
				a.meta(stage)["uid"] = "uid-recreated"
				delete(a.vanishing, paths[stage])
			}},
		)
	}
	for path, plural := range map[string]string{"/api/v1": "pods persistentvolumeclaims services", "/apis/apps/v1": "deployments statefulsets daemonsets replicasets", "/apis/batch/v1": "jobs cronjobs"} {
		for kind := range strings.FieldsSeq(plural) {
			cases = append(cases, refusal{"another of " + kind, "inventory", nil, addTo(path+"/namespaces/"+name+"/"+kind+"/foreign", nil)})
		}
	}
	for _, claim := range servingClaims {
		cases = append(
			cases,
			refusal{"serving claim absent: " + claim, "serving-binding", nil, func(a *apiFixture) { delete(a.objects, mail+claim) }},
			refusal{"serving claim unbound: " + claim, "serving-binding", nil, servingField(claim, "Pending", "status", "phase")},
			refusal{"serving claim without a volume: " + claim, "serving-binding", nil, servingField(claim, nil, "spec", "volumeName")},
			refusal{"serving claim of an unknown volume: " + claim, "serving-binding", nil, servingField(claim, "other", "spec", "volumeName")},
			refusal{"serving claim without a UID: " + claim, "serving-binding", nil, servingField(claim, nil, "metadata", "uid")},
		)
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := newAPI(tt.gone...)
			if tt.change != nil {
				tt.change(a)
			}
			refused(t, a, tt.stage)
		})
	}
}

// Every read the run makes, failed once before and once after the first delete:
// an unreadable answer is never taken as absence, as a match or as a completion.
func TestUnreadableReadsRefuse(t *testing.T) {
	t.Parallel()
	control := newAPI()
	completed(t, control, deletable...)
	for phase, when := range []string{"before", "after"} {
		for _, path := range slices.Compact(slices.Sorted(slices.Values(control.reads[phase]))) {
			// kubectl itself looks up the namespace of an absent object, and
			// answers the same whatever that lookup returns.
			if path == velero || path == "/api/v1/namespaces/longhorn-system" {
				continue
			}
			t.Run(when+" "+strings.ReplaceAll(path, "/", "."), func(t *testing.T) {
				t.Parallel()
				a := newAPI()
				a.failPath, a.failCode, a.failAfterDelete = path, []int{403, 500}[phase], phase == 1
				output, err := runRemoval(t, a)
				if err == nil || strings.Contains(output, "=COMPLETE") || !strings.Contains(output, "=REFUSED stage=") || (len(a.requested) > 0) != (phase == 1) {
					t.Fatalf("a failed read passed: err=%v deletes=%v output=%s", err, a.requested, output)
				}
			})
		}
	}
}

func TestReplacedObjectsAreNotDeleted(t *testing.T) {
	t.Parallel()
	for i, stage := range deletable {
		t.Run(stage+" replaced as it is deleted", func(t *testing.T) {
			t.Parallel()
			a := newAPI()
			a.onDelete = func(deleting string) {
				if deleting == stage {
					a.meta(stage)["uid"] = "replacement-uid"
				}
			}
			refused(t, a, stage+"-delete", deletable[:i+1]...)
		})
		t.Run(stage+" recreated once it is deleted", func(t *testing.T) {
			t.Parallel()
			a := newAPI()
			a.afterDelete = func(deleted string) {
				if deleted == stage {
					a.addStage(stage)
					a.meta(stage)["uid"] = "replacement-uid"
				}
			}
			refused(t, a, stage+"-replaced", deletable[:i+1]...)
		})
		if i > 0 {
			t.Run(stage+" replaced before it is deleted", func(t *testing.T) {
				t.Parallel()
				a := newAPI()
				a.afterDelete = func(deleted string) {
					if deleted == deletable[i-1] {
						a.meta(stage)["uid"] = "replacement-uid"
					}
				}
				refused(t, a, stage+"-replaced", deletable[:i]...)
			})
		}
	}
	for _, stage := range []string{"volume", "backend"} {
		t.Run(stage+" replaced while the volume is released", func(t *testing.T) {
			t.Parallel()
			a := newAPI()
			a.afterDelete = func(deleted string) {
				if deleted == "claim" {
					delete(a.vanishing, paths[stage])
					a.meta(stage)["uid"] = "replacement-uid"
				}
			}
			refused(t, a, stage+"-replaced", "reader", "claim")
		})
	}
}

// What does not go away in time refuses with the key still in place, and the
// removal completes from there once it has gone.
func TestRemovalThatDoesNotFollowIsNotForced(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		stuck, stage string
		deletes      []string
	}{
		{"attachment", "detach-timeout", deletable[:1]},
		{"volume", "volume-timeout", deletable[:2]},
		{"backend", "backend-timeout", deletable[:2]},
	} {
		t.Run(tt.stuck, func(t *testing.T) {
			t.Parallel()
			a := newAPI()
			a.stuck[tt.stuck] = true
			a.timeout = 2
			refused(t, a, tt.stage, tt.deletes...)
			a.stuck[tt.stuck] = false
			a.timeout, a.requested = 90, nil
			switch tt.stuck {
			case "attachment":
				a.vanishing[attachmentPath] = 1
			default:
				a.vanishing[paths[tt.stuck]] = 2
			}
			completed(t, a, deletable[len(tt.deletes):]...)
		})
	}
	for i, stage := range deletable {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			a := newAPI()
			a.stuck[stage] = true
			a.timeout = 2
			refused(t, a, stage+"-timeout", deletable[:i+1]...)
		})
	}
}

// The state is judged again before the key goes, before the class goes and
// before the run reports completion.
func TestLateChangesRefuse(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, after, stage string
		change             func(*apiFixture)
	}{
		{"volume reappears before the key goes", "transfer", "volume-present", func(a *apiFixture) { a.addStage("volume") }},
		{"backend reappears before the key goes", "transfer", "backend-present", func(a *apiFixture) { a.addStage("backend") }},
		{"namespace used before the key goes", "transfer", "inventory", func(a *apiFixture) {
			a.add(namespacePath+"/pods/foreign", "v1", "Pod", "uid-foreign", nil)
		}},
		{"class used before it goes", "namespace", "class-users", func(a *apiFixture) {
			a.add("/api/v1/persistentvolumes/pvc-foreign", "v1", "PersistentVolume", "uid-foreign", object{"spec": object{"storageClassName": name}})
		}},
		{"serving claim replaced", "reader", "serving-changed", func(a *apiFixture) {
			a.objects[mail+"email-data-encrypted-v2"]["metadata"].(object)["uid"] = "uid-changed"
		}},
		{"serving claim moved to another volume", "reader", "serving-changed", func(a *apiFixture) {
			a.objects[mail+"email-data-encrypted-v2"]["spec"].(object)["volumeName"] = "pvc-changed"
		}},
		{"serving claim added", "reader", "serving-changed", func(a *apiFixture) {
			a.add(mail+"extra", "v1", "PersistentVolumeClaim", "uid-extra", object{"spec": object{"volumeName": "pvc-extra"}, "status": object{"phase": "Bound"}})
		}},
		{"serving claim lost", "reader", "serving-binding", func(a *apiFixture) {
			a.objects[mail+"email-data-encrypted-v2"]["status"].(object)["phase"] = "Lost"
		}},
		{"serving claim removed", "reader", "serving-binding", func(a *apiFixture) { delete(a.objects, mail+"email-data-encrypted-v2") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := newAPI()
			a.afterDelete = func(deleted string) {
				if deleted == tt.after {
					tt.change(a)
				}
			}
			want := deletable
			if tt.after != "reader" {
				want = deletable[:slices.Index(deletable, tt.after)+1]
			}
			refused(t, a, tt.stage, want...)
		})
	}
	for _, stage := range order[:6] {
		t.Run(stage+" reappears after the removal", func(t *testing.T) {
			t.Parallel()
			a := newAPI()
			a.afterDelete = func(deleted string) {
				if deleted == "class" {
					a.addStage(stage)
				}
			}
			refused(t, a, stage+"-present", deletable...)
		})
	}
}

func TestDispatchGuard(t *testing.T) {
	t.Parallel()
	script := readWorkflow(t).Jobs["remove"].Steps[0].Run
	valid := map[string]string{
		"GITHUB_EVENT_NAME":   "workflow_dispatch",
		"GITHUB_REF":          "refs/heads/main",
		"GITHUB_REPOSITORY":   "devantler-tech/platform",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/remove-email-recovery-copy.yaml@refs/heads/main",
		"GITHUB_ACTOR":        "devantler",
		"GITHUB_RUN_ATTEMPT":  "1",
		"CONFIRM":             "remove-email-recovery-copy",
	}
	run := func(env map[string]string) (string, error) {
		cmd := exec.CommandContext(t.Context(), "bash", "-euo", "pipefail", "-c", script)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		for key, value := range env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
	if output, err := run(valid); err != nil || output != "" {
		t.Fatalf("the confirmed dispatch was refused: err=%v output=%s", err, output)
	}
	for key, wrong := range map[string]string{
		"GITHUB_EVENT_NAME":   "push",
		"GITHUB_REF":          "refs/heads/feature",
		"GITHUB_REPOSITORY":   "other/platform",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/remove-email-recovery-copy.yaml@refs/heads/feature",
		"GITHUB_ACTOR":        "botantler-1[bot]",
		"GITHUB_RUN_ATTEMPT":  "2",
		"CONFIRM":             "yes",
	} {
		for _, value := range []string{wrong, ""} {
			env := maps.Clone(valid)
			env[key] = value
			output, err := run(env)
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != 2 || output != "EMAIL_RECOVERY_COPY_REMOVAL=REFUSED stage=dispatch\n" {
				t.Errorf("%s=%q was not refused: err=%v output=%s", key, value, err, output)
			}
		}
	}
}

func TestWorkflowBoundary(t *testing.T) {
	t.Parallel()
	w := readWorkflow(t)
	inputs, _ := w.On["workflow_dispatch"]["inputs"].(object)
	confirm, _ := inputs["confirm"].(object)
	if len(w.On) != 1 || len(inputs) != 1 || confirm["required"] != true || confirm["type"] != "string" {
		t.Error("the workflow must only run on a dispatch with a required typed confirmation")
	}
	if w.Permissions == nil || len(w.Permissions) != 0 || w.Concurrency.Group != "prod-deploy" || w.Concurrency.Cancel || w.Concurrency.Queue != "max" {
		t.Error("the workflow must hold the production lock and no permission of its own")
	}
	job := w.Jobs["remove"]
	if job.RunsOn != "ubuntu-latest" || job.Environment != "prod" || job.Timeout != 45 || len(job.Env) != 0 || !maps.Equal(job.Permissions, map[string]string{"contents": "read"}) {
		t.Error("the job must run in prod, bounded, with read access only")
	}
	if !maps.Equal(job.Steps[0].Env, map[string]string{"CONFIRM": "${{ inputs.confirm }}"}) || !maps.Equal(job.Steps[2].Env, map[string]string{"KUBE_CONFIG": "${{ secrets.KUBE_CONFIG }}"}) {
		t.Error("only the removal step may hold the credential")
	}
	client := job.Steps[1]
	if !maps.Equal(client.Env, map[string]string{"KUBECTL_VERSION": "v1.36.2", "KUBECTL_SHA256": "1e9045ec32bea85da43de85f0065358529ea7c7a152eca78154fba5b58c27d82"}) || !strings.Contains(client.Run, `printf '%s  %s\n' "$KUBECTL_SHA256" "$kubectl_path" | sha256sum --check --quiet`+"\n") {
		t.Error("the client must be pinned and verified")
	}
	script := job.Steps[2].Run
	for _, forbidden := range []string{"--force", "--grace-period", "finalizers", "patch", "annotate", "scale", "replace ", "longhorn-manager"} {
		if strings.Contains(script, forbidden) {
			t.Errorf("the removal step must not use %q", forbidden)
		}
	}
	if strings.Count(script, "k delete") != 1 || strings.Contains(script, "kubectl delete") {
		t.Error("the only delete is the UID-fenced one")
	}
}

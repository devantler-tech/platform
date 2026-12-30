package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

const (
	nightlyName  = "velero-daily-full-20261228021700"
	downloadPath = "/apis/velero.io/v2alpha1/namespaces/velero/datadownloads"
	proofPath    = namespacePath + "/" + databaseNamespace
)

// databaseCluster answers like production for the database proof. exits holds
// the exit code of the check for each snapshot it is given.
type databaseProofCluster struct {
	*proofCluster
	exits     map[string]int64
	copyPhase string
	copyDone  int64
	restored  []string
	policed   bool
	kept      bool // Velero leaves its volume with the policy Retain
	refused   int  // reads of the download that fail
}

func (c *databaseProofCluster) RoundTrip(r *http.Request) (*http.Response, error) {
	volume := volumePath + "/of-" + databaseNamespace
	if r.Method == http.MethodGet && c.refused > 0 && r.URL.Path == downloadPath+"/"+databaseNamespace {
		c.refused--
		return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))}, nil
	}
	if r.Method == http.MethodPatch && r.URL.Path == volume {
		if c.objects[proofPath] != nil {
			c.t.Error("the volume is given up before its namespace is gone")
		}
		delete(c.objects, volume)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"kind":"PersistentVolume","apiVersion":"v1"}`))}, nil
	}
	if r.Method == http.MethodDelete && r.URL.Path == proofPath && c.kept && c.objects[volume] != nil {
		defer func(kept map[string]any) { c.objects[volume] = kept }(map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolume", "metadata": map[string]any{"name": "of-" + databaseNamespace},
			"spec":   map[string]any{"claimRef": map[string]any{"namespace": databaseNamespace}, "persistentVolumeReclaimPolicy": "Retain"},
			"status": map[string]any{"phase": "Released"},
		})
	}
	answer, err := c.proofCluster.RoundTrip(r)
	if err != nil || r.Method != http.MethodPost {
		return answer, err
	}
	switch r.URL.Path {
	case "/apis/cilium.io/v2/namespaces/" + databaseNamespace + "/ciliumnetworkpolicies":
		c.policed = true
	case proofPath + "/persistentvolumeclaims", proofPath + "/pods":
		if !c.policed {
			c.t.Errorf("%s is made before the namespace is closed", r.URL.Path)
		}
		// proofCluster gives every claim and pod the state of its own proof.
		delete(c.objects, volumePath+"/of-"+sourceNamespace)
		for path := range c.objects {
			if strings.HasPrefix(path, namespacePath+"/"+sourceNamespace+"/") {
				delete(c.objects, path)
			}
		}
		if pod := c.objects[proofPath+"/pods/"+databaseName]; pod != nil {
			pod["status"] = map[string]any{"phase": "Pending"}
		}
	case downloadPath:
		c.finishCopy()
	}
	return answer, nil
}

func (c *databaseProofCluster) finishCopy() {
	download := c.objects[downloadPath+"/"+databaseNamespace]
	snapshot, _, _ := unstructured.NestedString(download, "spec", "snapshotID")
	c.restored = append(c.restored, snapshot)
	download["status"] = map[string]any{"phase": c.copyPhase, "progress": map[string]any{"totalBytes": int64(10), "bytesDone": c.copyDone}}
	c.objects[volumePath+"/of-"+databaseNamespace] = map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolume", "metadata": map[string]any{"name": "of-" + databaseNamespace},
		"spec": map[string]any{"claimRef": map[string]any{"namespace": databaseNamespace, "name": claimName}},
	}
	status := map[string]any{"phase": "Succeeded"}
	if code := c.exits[snapshot]; code != 0 {
		status = map[string]any{"phase": "Failed", "containerStatuses": []any{
			map[string]any{"state": map[string]any{"terminated": map[string]any{"exitCode": code}}},
		}}
	}
	c.objects[proofPath+"/pods/"+databaseName]["status"] = status
}

func TestReleaseOnlyTheProofsKeptVolumes(t *testing.T) {
	kept := func(space, name, state, policy string) map[string]any {
		return map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolume", "metadata": map[string]any{"name": space + "-" + name + "-" + state + "-" + policy},
			"spec":   map[string]any{"claimRef": map[string]any{"namespace": space, "name": name}, "persistentVolumeReclaimPolicy": policy},
			"status": map[string]any{"phase": state},
		}
	}
	for _, tt := range []struct {
		name     string
		volume   map[string]any
		released bool
	}{
		{"the proof's own claim", kept(databaseNamespace, claimName, "Released", "Retain"), true},
		{"Velero's claim for the proof", kept(veleroNamespace, databaseNamespace, "Released", "Retain"), true},
		{"another claim of Velero", kept(veleroNamespace, "nightly", "Released", "Retain"), false},
		{"another program", kept("kagent", databaseNamespace, "Released", "Retain"), false},
		{"still in use", kept(databaseNamespace, claimName, "Bound", "Retain"), false},
		{"about to go by itself", kept(databaseNamespace, claimName, "Released", "Delete"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kube := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{volumes: "PersistentVolumeList"}, &unstructured.Unstructured{Object: tt.volume})
			if err := releaseKeptVolumes(t.Context(), kube); err != nil {
				t.Fatal(err)
			}
			released := slices.ContainsFunc(kube.Actions(), func(action clienttesting.Action) bool { return action.GetVerb() == "patch" })
			if released != tt.released {
				t.Errorf("released = %v", released)
			}
		})
	}
}

func databaseObjects() map[string]map[string]any {
	objects := map[string]map[string]any{veleroPath + "backups/" + nightlyName: item("Backup", nightlyName, "default", "Completed")}
	for _, cluster := range provenDatabases {
		objects["/apis/postgresql.cnpg.io/v1/namespaces/"+cluster.namespace+"/clusters/"+cluster.name] = map[string]any{
			"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": map[string]any{"name": cluster.name},
			"spec": map[string]any{
				"imageName": "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie", "storage": map[string]any{"size": "5Gi"},
				"bootstrap": map[string]any{"initdb": map[string]any{"database": "agents"}},
			},
		}
		for member := 1; member <= 2; member++ {
			claim := fmt.Sprintf("%s-%d", cluster.name, member)
			objects[veleroPath+"podvolumebackups/"+claim] = volumeCopy(cluster.namespace, claim, "Completed")
		}
	}
	return objects
}

func volumeCopy(space, claim, state string) map[string]any {
	return map[string]any{
		"apiVersion": "velero.io/v1", "kind": "PodVolumeBackup",
		"metadata": map[string]any{
			"name": claim, "labels": map[string]any{"velero.io/backup-name": nightlyName},
			"annotations": map[string]any{"velero.io/pvc-name": claim},
		},
		"spec":   map[string]any{"pod": map[string]any{"namespace": space}, "volume": databaseVolume, "uploaderType": "kopia"},
		"status": map[string]any{"phase": state, "snapshotID": "snapshot-of-" + claim},
	}
}

func TestProveDatabases(t *testing.T) {
	const first, second = "snapshot-of-kagent-db-1", "snapshot-of-kagent-db-2"
	const substrate, substrateSecond = "snapshot-of-substrate-db-1", "snapshot-of-substrate-db-2"
	tests := []struct {
		name         string
		hour         int
		change       func(*databaseProofCluster, context.CancelFunc)
		wantErr      string
		wantRestored []string
		untouched    bool
	}{
		{name: "both databases come back", wantRestored: []string{first, substrate}},
		{
			name: "the next member is tried when one does not pass", wantRestored: []string{first, second, substrate},
			change: func(c *databaseProofCluster, _ context.CancelFunc) { c.exits = map[string]int64{first: 13} },
		},
		{
			name: "the next database is tried when no member passes", wantErr: "stopped with code 12", wantRestored: []string{first, second, substrate},
			change: func(c *databaseProofCluster, _ context.CancelFunc) { c.exits = map[string]int64{first: 13, second: 12} },
		},
		{
			name: "Velero cannot copy the files", wantErr: "the files could not be copied", wantRestored: []string{first, second, substrate, substrateSecond},
			change: func(c *databaseProofCluster, _ context.CancelFunc) { c.copyPhase = "Failed" },
		},
		{
			name: "a copy with missing bytes is no proof", wantErr: "not every byte was copied", wantRestored: []string{first, second, substrate, substrateSecond},
			change: func(c *databaseProofCluster, _ context.CancelFunc) { c.copyDone = 9 },
		},
		{
			name: "an incomplete copy in the backup is not used", wantRestored: []string{second, substrate},
			change: func(c *databaseProofCluster, _ context.CancelFunc) {
				c.objects[veleroPath+"podvolumebackups/kagent-db-1"] = volumeCopy("kagent", "kagent-db-1", "Failed")
			},
		},
		{
			name: "the backup does not hold the database", wantErr: "holds no completed copy of kagent-db", untouched: true,
			change: func(c *databaseProofCluster, _ context.CancelFunc) {
				delete(c.objects, veleroPath+"podvolumebackups/kagent-db-1")
				delete(c.objects, veleroPath+"podvolumebackups/kagent-db-2")
			},
		},
		{
			name: "what an earlier run left is cleared first", wantRestored: []string{first, substrate},
			change: func(c *databaseProofCluster, _ context.CancelFunc) {
				space := proofSpace(databaseNamespace, true)
				space["metadata"].(map[string]any)["labels"] = map[string]any{proofLabel: databaseValue}
				c.objects[proofPath] = space
			},
		},
		{
			name: "a namespace of somebody else is refused", wantErr: "does not belong to this proof", untouched: true,
			change: func(c *databaseProofCluster, _ context.CancelFunc) {
				c.objects[proofPath] = proofSpace(databaseNamespace, false)
			},
		},
		{
			name: "an unknown image is refused", wantErr: "does not name its image", untouched: true,
			change: func(c *databaseProofCluster, _ context.CancelFunc) {
				spec := c.objects["/apis/postgresql.cnpg.io/v1/namespaces/kagent/clusters/kagent-db"]["spec"].(map[string]any)
				spec["imageName"] = "example.org/postgresql:18"
			},
		},
		{
			name: "an incomplete newest nightly is refused", wantErr: "is not Completed", untouched: true,
			change: func(c *databaseProofCluster, _ context.CancelFunc) {
				c.objects[veleroPath+"backups/"+nightlyName] = item("Backup", nightlyName, "default", "PartiallyFailed")
			},
		},
		{
			name: "a cancelled run still cleans up", wantErr: "context canceled",
			change: func(c *databaseProofCluster, cancel context.CancelFunc) {
				c.onCreate = map[string]func(){"CiliumNetworkPolicy": cancel}
			},
		},
		{
			name: "a volume that Velero kept goes too", wantRestored: []string{first, substrate},
			change: func(c *databaseProofCluster, _ context.CancelFunc) { c.kept = true },
		},
		{
			name: "a failed read does not keep the restored data", wantErr: "read datadownloads",
			change: func(c *databaseProofCluster, _ context.CancelFunc) {
				space := proofSpace(databaseNamespace, true)
				space["metadata"].(map[string]any)["labels"] = map[string]any{proofLabel: databaseValue}
				c.objects[proofPath], c.refused = space, 1
			},
		},
		{name: "the nightly window is refused", hour: 2, wantErr: "refused between", untouched: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cluster := &databaseProofCluster{
					proofCluster: &proofCluster{t: t, objects: databaseObjects()}, copyPhase: "Completed", copyDone: 10,
				}
				if tt.change != nil {
					tt.change(cluster, cancel)
				}
				kube, err := dynamic.NewForConfig(&rest.Config{Host: "http://cluster", Transport: cluster, QPS: -1})
				if err != nil {
					t.Fatal(err)
				}
				hour := tt.hour
				if hour == 0 {
					hour = 9
				}

				err = proveDatabases(ctx, kube, time.Date(2026, 12, 28, hour, 0, 0, 0, time.UTC))
				if (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
					t.Fatalf("got %v, want %q", err, tt.wantErr)
				}
				if !slices.Equal(cluster.restored, tt.wantRestored) {
					t.Errorf("restored %v, want %v", cluster.restored, tt.wantRestored)
				}
				if tt.untouched {
					if cluster.writes != 0 {
						t.Errorf("the refused run changed the cluster %d times", cluster.writes)
					}
					return
				}
				for path := range cluster.objects {
					if strings.HasPrefix(path, proofPath) || strings.HasPrefix(path, downloadPath) || strings.HasPrefix(path, volumePath) {
						t.Errorf("%s is left behind", path)
					}
				}
			})
		})
	}
}

// The checked data must come from the backup: Longhorn may not supply an empty
// volume, and the check may not make a database of its own.
func TestOnlyTheBackupCanSupplyTheDatabase(t *testing.T) {
	claim := databaseCopy{size: "5Gi"}.targetClaim()
	held, _, _ := unstructured.NestedString(claim, "spec", "selector", "matchLabels", "velero.io/dynamic-pv-restore")
	if held == "" {
		t.Error("Longhorn could give the claim an empty volume")
	}
	if strings.Contains(checkDatabase, "initdb") || !strings.Contains(checkDatabase, `[ -s "$PGDATA/PG_VERSION" ] || exit 10`) {
		t.Error("the check must refuse a volume that holds no database")
	}
}

// Kubernetes expands a container's command: "$$" becomes "$", and "$(NAME)"
// becomes the value of a variable the container sets. The script must reach the
// container as it was written and tested.
func TestKubernetesLeavesTheCheckAsWritten(t *testing.T) {
	spec := databaseCopy{}.checkPod()["spec"].(map[string]any)
	container := spec["containers"].([]any)[0].(map[string]any)
	for _, argument := range container["command"].([]any) {
		if strings.Contains(argument.(string), "$$") {
			t.Error("the command holds $$, which Kubernetes would shorten to $")
		}
		for _, variable := range container["env"].([]any) {
			if name := variable.(map[string]any)["name"].(string); strings.Contains(argument.(string), "$("+name+")") {
				t.Errorf("the command holds $(%s), which Kubernetes would replace", name)
			}
		}
	}
}

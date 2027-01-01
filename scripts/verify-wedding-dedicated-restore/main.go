// Command verify-wedding-dedicated-restore proves a dedicated Wedding database
// restore while preserving the live database.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/devantler-tech/platform/internal/restoreproof"
)

type object = map[string]any
type source struct {
	UID, StoreUID, Image, Size, Host, BackupID string
	Generation, StoreGeneration                int
}
type inventory struct {
	Pairs    int    `json:"pairs"`
	Guests   int    `json:"guests"`
	Answers  int    `json:"answers"`
	Bookings int    `json:"bookings"`
	Latest   string `json:"latest"`
}

var errRefused = errors.New("safety check failed")
var digits = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// restoreStorageClass is for throwaway data: one copy, and the volume goes with its claim.
// The class of the live database keeps the volume, and the clean-up refuses that.
const restoreStorageClass = "longhorn-backup-v2"

var endpoint = regexp.MustCompile(`^https://([0-9a-f]{32}\.r2\.cloudflarestorage\.com)$`)

const credential = "wedding-db-backup-r2-dedicated"
const ownerKey = "platform.devantler.tech/restore-proof-run"

func validateSource(c, s, b object) (source, error) {
	uid := restoreproof.String(c, "metadata", "uid")
	if restoreproof.String(c, "metadata", "name") != "wedding-db" || restoreproof.String(c, "metadata", "namespace") != "wedding-app" || !uuid.MatchString(uid) || restoreproof.Value(c, "metadata", "deletionTimestamp") != nil || restoreproof.Number(c, "metadata", "generation") < 1 || restoreproof.Number(c, "spec", "instances") != 3 || restoreproof.Number(c, "status", "readyInstances") != 3 || !restoreproof.Ready(c, "Ready") || !restoreproof.Ready(c, "ContinuousArchiving") {
		return source{}, errRefused
	}
	p, _ := restoreproof.Value(c, "spec", "plugins").([]any)
	if len(p) != 1 {
		return source{}, errRefused
	}
	plugin, _ := p[0].(map[string]any)
	if plugin["name"] != "barman-cloud.cloudnative-pg.io" || plugin["enabled"] != true || plugin["isWALArchiver"] != true || restoreproof.String(plugin, "parameters", "barmanObjectName") != "wedding-db-dedicated" || restoreproof.String(plugin, "parameters", "serverName") != "wedding-db-20260909" {
		return source{}, errRefused
	}
	if restoreproof.String(s, "metadata", "name") != "wedding-db-dedicated" || restoreproof.String(s, "metadata", "namespace") != "wedding-app" || !uuid.MatchString(restoreproof.String(s, "metadata", "uid")) || restoreproof.Number(s, "metadata", "generation") < 1 || restoreproof.Value(s, "metadata", "deletionTimestamp") != nil || restoreproof.String(s, "spec", "configuration", "destinationPath") != "s3://wedding-db-backups/cnpg/wedding-db" {
		return source{}, errRefused
	}
	host := endpoint.FindStringSubmatch(restoreproof.String(s, "spec", "configuration", "endpointURL"))
	if len(host) != 2 {
		return source{}, errRefused
	}
	want := object{}
	for field, key := range map[string]string{"accessKeyId": "ACCESS_KEY_ID", "secretAccessKey": "SECRET_ACCESS_KEY", "region": "REGION"} {
		want[field] = object{"name": credential, "key": key}
	}
	if !reflect.DeepEqual(restoreproof.Value(s, "spec", "configuration", "s3Credentials"), want) {
		return source{}, errRefused
	}
	if restoreproof.String(b, "metadata", "namespace") != "wedding-app" || restoreproof.String(b, "status", "phase") != "completed" || restoreproof.String(b, "spec", "cluster", "name") != "wedding-db" || restoreproof.String(b, "spec", "method") != "plugin" || restoreproof.String(b, "spec", "pluginConfiguration", "name") != "barman-cloud.cloudnative-pg.io" || restoreproof.String(b, "status", "pluginMetadata", "clusterUID") != uid || restoreproof.String(b, "status", "pluginMetadata", "name") != "barman-cloud.cloudnative-pg.io" || !regexp.MustCompile(`^[0-9]{8}T[0-9]{6}$`).MatchString(restoreproof.String(b, "status", "backupId")) {
		return source{}, errRefused
	}
	image, size := restoreproof.String(c, "spec", "imageName"), restoreproof.String(c, "spec", "storage", "size")
	if !regexp.MustCompile(`^ghcr\.io/cloudnative-pg/postgresql:18\.[0-9]+-[a-z0-9-]+$`).MatchString(image) || !regexp.MustCompile(`^[1-9][0-9]*(Mi|Gi)$`).MatchString(size) || restoreproof.String(c, "spec", "storage", "storageClass") != "longhorn-v2" {
		return source{}, errRefused
	}
	return source{uid, restoreproof.String(s, "metadata", "uid"), image, size, host[1], restoreproof.String(b, "status", "backupId"), restoreproof.Number(c, "metadata", "generation"), restoreproof.Number(s, "metadata", "generation")}, nil
}

func metadata(name, namespace, run string) object {
	return object{"name": name, "namespace": namespace, "labels": object{ownerKey: run, "app.kubernetes.io/managed-by": "github-actions"}}
}
func resources(run string, s source) []object {
	ns := "wedding-restore-" + run
	meta := metadata(ns, "", run)
	delete(meta, "namespace")
	meta["labels"].(map[string]any)["pod-security.kubernetes.io/enforce"] = "restricted"
	refs := object{}
	for field, key := range map[string]string{"accessKeyId": "ACCESS_KEY_ID", "secretAccessKey": "SECRET_ACCESS_KEY", "region": "REGION"} {
		refs[field] = object{"name": credential, "key": key}
	}
	return []object{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": meta},
		{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": metadata("restore-isolation", ns, run), "spec": object{
			"endpointSelector": object{}, "ingress": []any{},
			"egressDeny": []any{object{"toEndpoints": []any{object{"matchLabels": object{"k8s:io.kubernetes.pod.namespace": "wedding-app"}}}}},
			"egress": []any{
				object{"toEntities": []any{"kube-apiserver"}},
				// Intercept DNS on cold nodes so Cilium can learn the R2 IPs.
				object{"toEndpoints": []any{object{"matchLabels": object{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}}, "toPorts": []any{object{"ports": []any{object{"port": "53", "protocol": "UDP"}, object{"port": "53", "protocol": "TCP"}}, "rules": object{"dns": []any{object{"matchPattern": "*"}}}}}},
				object{"toFQDNs": []any{object{"matchName": s.Host}}, "toPorts": []any{object{"ports": []any{object{"port": "443", "protocol": "TCP"}}}}},
			},
		}},
		{"apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore", "metadata": metadata("dedicated-restore", ns, run), "spec": object{"configuration": object{"destinationPath": "s3://wedding-db-backups/cnpg/wedding-db", "endpointURL": "https://" + s.Host, "s3Credentials": refs, "wal": object{"compression": "gzip"}, "data": object{"compression": "gzip"}}}},
		{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": metadata("restore", ns, run), "spec": object{
			"instances": 1, "imageName": s.Image, "enableSuperuserAccess": false, "enablePDB": false,
			"storage":          object{"size": s.Size, "storageClass": restoreStorageClass},
			"resources":        object{"requests": object{"cpu": "50m", "memory": "256Mi"}, "limits": object{"cpu": "1", "memory": "1Gi"}},
			"bootstrap":        object{"recovery": object{"source": "dedicated", "recoveryTarget": object{"backupID": s.BackupID}}},
			"externalClusters": []any{object{"name": "dedicated", "plugin": object{"name": "barman-cloud.cloudnative-pg.io", "parameters": object{"barmanObjectName": "dedicated-restore", "serverName": "wedding-db-20260909"}}}},
		}},
	}
}

// Counts must match an observed live boundary. Only timestamps may lag by the
// explicitly documented five-minute allowance for concurrently committed writes.
func compare(before, recovered, after inventory) error {
	if before.Pairs < 1 || before.Guests < 1 || recovered.Pairs != before.Pairs || recovered.Pairs != after.Pairs || recovered.Guests != before.Guests || recovered.Guests != after.Guests || recovered.Answers < 1 {
		return errRefused
	}
	for _, triple := range [][3]int{{before.Answers, recovered.Answers, after.Answers}, {before.Bookings, recovered.Bookings, after.Bookings}} {
		if triple[1] < min(triple[0], triple[2]) || triple[1] > max(triple[0], triple[2]) {
			return errRefused
		}
	}
	b, eb := time.Parse(time.RFC3339Nano, before.Latest)
	r, er := time.Parse(time.RFC3339Nano, recovered.Latest)
	a, ea := time.Parse(time.RFC3339Nano, after.Latest)
	if eb != nil || er != nil || ea != nil || r.After(a) || b.Sub(r) > 5*time.Minute {
		return errRefused
	}
	return nil
}

type client struct {
	ctx     context.Context
	command func(context.Context, []string, []byte) ([]byte, error)
}

func (k client) call(ns string, input []byte, args ...string) ([]byte, error) {
	prefix := []string{"--context", "admin@prod", "--request-timeout=30s"}
	if ns != "" {
		prefix = append(prefix, "--namespace", ns)
	}
	return k.command(k.ctx, append(prefix, args...), input)
}
func (k client) get(ns, kind, name string) (object, error) {
	b, err := k.call(ns, nil, "get", kind, name, "--ignore-not-found=true", "-o", "json")
	if err != nil {
		return nil, errRefused
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	var o object
	if json.Unmarshal(b, &o) != nil || o == nil {
		return nil, errRefused
	}
	return o, nil
}
func (k client) create(o object) error {
	b, err := json.Marshal(o)
	if err != nil {
		return errRefused
	}
	_, err = k.call("", b, "create", "-f", "-", "-o", "json")
	return err
}
func (k client) list(ns, kind string) ([]object, error) {
	b, err := k.call(ns, nil, "get", kind, "-o", "json")
	if err != nil {
		return nil, errRefused
	}
	var list struct {
		Items []object `json:"items"`
	}
	if json.Unmarshal(b, &list) != nil || list.Items == nil {
		return nil, errRefused
	}
	return list.Items, nil
}

const inventorySQL = `BEGIN READ ONLY; SELECT json_build_object('pairs',(SELECT count(*) FROM guest_pairs),'guests',(SELECT count(*) FROM guests),'answers',(SELECT count(*) FROM guests WHERE attending IS NOT NULL OR dietary_notes IS NOT NULL),'bookings',(SELECT count(*) FROM room_bookings),'latest',to_char((SELECT max(t) FROM (SELECT max(created_at) AS t FROM guest_pairs UNION ALL SELECT max(updated_at) FROM guests UNION ALL SELECT max(updated_at) FROM room_bookings) newest) AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')); COMMIT;`

func (k client) inventory(ns, primary string) (inventory, error) {
	if !regexp.MustCompile(`^(wedding-db|restore)-[1-9][0-9]*$`).MatchString(primary) {
		return inventory{}, errRefused
	}
	b, err := k.call(ns, nil, "exec", primary, "--container=postgres", "--", "psql", "--username=postgres", "--dbname=wedding", "--set=ON_ERROR_STOP=1", "--tuples-only", "--no-align", "--quiet", "--command="+inventorySQL)
	var result inventory
	if err != nil || json.Unmarshal(bytes.TrimSpace(b), &result) != nil {
		return inventory{}, errRefused
	}
	return result, nil
}
func owns(o object, run string) bool {
	return o != nil && restoreproof.String(o, "metadata", "name") == "wedding-restore-"+run && restoreproof.String(o, "metadata", "labels", ownerKey) == run && uuid.MatchString(restoreproof.String(o, "metadata", "uid"))
}
func cleanup(k client, run, expectedUID string) error {
	ns := "wedding-restore-" + run
	o, err := k.get("", "namespaces", ns)
	if err != nil {
		return err
	}
	if o != nil {
		if !owns(o, run) || (expectedUID != "" && restoreproof.String(o, "metadata", "uid") != expectedUID) {
			return errRefused
		}
		// Raw DELETE carries a UID precondition; a same-name replacement is safe.
		body, _ := json.Marshal(object{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": object{"uid": restoreproof.String(o, "metadata", "uid")}, "propagationPolicy": "Foreground"})
		if _, err = k.call("", body, "delete", "--raw=/api/v1/namespaces/"+ns, "-f", "-"); err != nil {
			return errRefused
		}
		if _, err = k.call("", nil, "wait", "--for=delete", "namespace/"+ns, "--timeout=10m"); err != nil {
			return errRefused
		}
	}
	// Namespace deletion includes the temporary policies, Secret, Cluster and
	// PVC. Wait for the storage controller to reclaim every backing PV as well.
	for attempt := 0; attempt < 120; attempt++ {
		volumes, err := k.list("", "persistentvolumes")
		if err != nil {
			return err
		}
		remaining := false
		for _, pv := range volumes {
			if restoreproof.String(pv, "spec", "claimRef", "namespace") == ns {
				remaining = true
				if restoreproof.String(pv, "spec", "persistentVolumeReclaimPolicy") != "Delete" {
					return errRefused
				}
			}
		}
		if !remaining {
			remainingNS, err := k.get("", "namespaces", ns)
			if err != nil || remainingNS != nil {
				return errRefused
			}
			return nil
		}
		select {
		case <-k.ctx.Done():
			return errRefused
		case <-time.After(5 * time.Second):
		}
	}
	return errRefused
}

func prove(k client, run string) (result object, err error) {
	ns := "wedding-restore-" + run
	existing, err := k.get("", "namespaces", ns)
	if err != nil || existing != nil {
		return nil, errRefused
	}
	c, err := k.get("wedding-app", "clusters.postgresql.cnpg.io", "wedding-db")
	if err != nil {
		return nil, err
	}
	s, err := k.get("wedding-app", "objectstores.barmancloud.cnpg.io", "wedding-db-dedicated")
	if err != nil {
		return nil, err
	}
	b, err := k.get("wedding-app", "backups.postgresql.cnpg.io", "wedding-db-dedicated-proof-"+run)
	if err != nil {
		return nil, err
	}
	state, err := validateSource(c, s, b)
	if err != nil {
		return nil, err
	}
	before, err := k.inventory("wedding-app", restoreproof.String(c, "status", "currentPrimary"))
	if err != nil {
		return nil, err
	}
	// Flush the current segment so the restore can observe recent committed data.
	if _, err = k.call("wedding-app", nil, "exec", restoreproof.String(c, "status", "currentPrimary"), "--container=postgres", "--", "psql", "--username=postgres", "--dbname=postgres", "--set=ON_ERROR_STOP=1", "--quiet", "--command=SELECT pg_switch_wal();"); err != nil {
		return nil, errRefused
	}
	items := resources(run, state)
	if err = k.create(items[0]); err != nil {
		return nil, errRefused
	}
	created, err := k.get("", "namespaces", ns)
	if err != nil || !owns(created, run) {
		return nil, errRefused
	}
	nsUID := restoreproof.String(created, "metadata", "uid")
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		cleanupClient := k
		cleanupClient.ctx = ctx
		if cleanup(cleanupClient, run, nsUID) != nil {
			result = nil
			err = errors.New("cleanup verification failed")
		}
	}()
	if err = k.create(items[1]); err != nil {
		return nil, errRefused
	}
	secrets, err := k.list(ns, "secrets")
	if err != nil || len(secrets) != 0 {
		return nil, errRefused
	}
	secret, err := k.get("wedding-app", "secrets", credential)
	if err != nil {
		return nil, errRefused
	}
	data, _ := restoreproof.Value(secret, "data").(map[string]any)
	if len(data) != 3 || restoreproof.String(secret, "metadata", "name") != credential {
		return nil, errRefused
	}
	for _, key := range []string{"ACCESS_KEY_ID", "SECRET_ACCESS_KEY", "REGION"} {
		if v, ok := data[key].(string); !ok || v == "" {
			return nil, errRefused
		}
	}
	if err = k.create(object{"apiVersion": "v1", "kind": "Secret", "metadata": metadata(credential, ns, run), "type": "Opaque", "data": data}); err != nil {
		return nil, errRefused
	}
	// No value or Secret body reaches stdout, stderr or the proof receipt.
	for _, item := range items[2:] {
		if err = k.create(item); err != nil {
			return nil, errRefused
		}
	}
	if _, err = k.call(ns, nil, "wait", "--for=condition=Ready", "cluster.postgresql.cnpg.io/restore", "--timeout=30m"); err != nil {
		return nil, errRefused
	}
	restored, err := k.get(ns, "clusters.postgresql.cnpg.io", "restore")
	if err != nil || restoreproof.Number(restored, "status", "readyInstances") != 1 || !restoreproof.Ready(restored, "Ready") || restoreproof.Value(restored, "spec", "plugins") != nil {
		return nil, errRefused
	}
	// Resolve the live service first and prove the probe works locally. Only
	// PostgreSQL's no-response result satisfies the negative connectivity check.
	const isolationProbe = `set -eu; pg_isready -h 127.0.0.1 -p 5432 -t 3 >/dev/null; getent ahostsv4 wedding-db-rw.wedding-app.svc.cluster.local >/dev/null; set +e; pg_isready -h wedding-db-rw.wedding-app.svc.cluster.local -p 5432 -t 3 >/dev/null; rc=$?; test "$rc" -eq 2`
	if _, err = k.call(ns, nil, "exec", restoreproof.String(restored, "status", "currentPrimary"), "--container=postgres", "--", "sh", "-c", isolationProbe); err != nil {
		return nil, errRefused
	}
	recovered, err := k.inventory(ns, restoreproof.String(restored, "status", "currentPrimary"))
	if err != nil {
		return nil, err
	}
	cAfter, err := k.get("wedding-app", "clusters.postgresql.cnpg.io", "wedding-db")
	if err != nil {
		return nil, err
	}
	sAfter, err := k.get("wedding-app", "objectstores.barmancloud.cnpg.io", "wedding-db-dedicated")
	if err != nil {
		return nil, err
	}
	stateAfter, err := validateSource(cAfter, sAfter, b)
	if err != nil || state != stateAfter {
		return nil, errRefused
	}
	after, err := k.inventory("wedding-app", restoreproof.String(cAfter, "status", "currentPrimary"))
	if err != nil {
		return nil, err
	}
	if err = compare(before, recovered, after); err != nil {
		return nil, err
	}
	return object{"dedicatedRestoreVerified": true, "productionClusterStable": true, "cleanupVerified": true, "backupID": state.BackupID, "recovered": recovered, "timestampToleranceSeconds": 300}, nil
}

func invocation(env func(string) string) (string, error) {
	run := env("GITHUB_RUN_ID")
	if env("GITHUB_REPOSITORY") != "devantler-tech/platform" || env("GITHUB_EVENT_NAME") != "workflow_dispatch" || env("GITHUB_REF") != "refs/heads/main" || env("GITHUB_RUN_ATTEMPT") != "1" || env("WEDDING_RESTORE_CONFIRM") != "verify-wedding-dedicated-restore" || !digits.MatchString(run) {
		return "", errRefused
	}
	return run, nil
}
func main() {
	stage := "invocation"
	err := func() error {
		run, err := invocation(os.Getenv)
		if err != nil {
			return err
		}
		mode := "prove"
		if len(os.Args) == 2 && os.Args[1] == "--cleanup" {
			mode = "cleanup"
		} else if len(os.Args) != 1 {
			return errRefused
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		k := client{ctx: ctx, command: func(ctx context.Context, args []string, input []byte) ([]byte, error) {
			cmd := exec.CommandContext(ctx, "kubectl", args...)
			cmd.Stdin = bytes.NewReader(input)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
			// stderr may contain source content, endpoint details or credentials.
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil || len(out) > 4*1024*1024 {
				return nil, errRefused
			}
			return out, nil
		}}
		stage = mode
		if mode == "cleanup" {
			if err = cleanup(k, run, ""); err != nil {
				return err
			}
			fmt.Println(`{"cleanupVerified":true}`)
			return nil
		}
		result, err := prove(k, run)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Wedding dedicated restore refused (phase: "+strings.ReplaceAll(stage, "\n", "")+").")
		os.Exit(1)
	}
}

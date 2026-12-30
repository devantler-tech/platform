package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	primaryReturnPrevious = "substrate-db-3"
	primaryReturnTarget   = "substrate-db-1"
)

var primaryReturnDatabase = cnpgSource{Namespace: "ate-system", Name: "substrate-db"}

// primaryReturnCluster is a native database whose only V2 member is the primary.
type primaryReturnCluster struct {
	t           *testing.T
	observation cnpgObservation
	storage     map[string]object
	journals    map[string]object
	history     string
	promotions  int
	beforePatch func()
}

func newPrimaryReturnCluster(t *testing.T) *primaryReturnCluster {
	t.Helper()
	s := &primaryReturnCluster{t: t, observation: cnpgStreamObservationFixture(t, 3), storage: map[string]object{},
		journals: map[string]object{}, history: "7\t2/100\tno recovery target specified\n"}
	cluster := s.observation.Cluster
	storage := valueObject(cluster, "spec", "storage")
	storage["storageClass"], storage["resizeInUseVolumes"] = "longhorn-v2", false
	valueObject(cluster, "status")["targetPrimaryTimestamp"] = "2026-12-26T11:17:28.895075Z"
	conditions, _ := value(cluster, "status", "conditions").([]any)
	if len(conditions) == 0 {
		t.Fatal("the database fixture has no operator conditions")
	}
	valueObject(cluster, "status")["phase"] = "Cluster in healthy state"
	s.lead(primaryReturnPrevious, "7")
	for i, pod := range s.observation.Pods {
		s.addStorage(i, pod)
	}
	return s
}

// lead gives one member the writer role on the given timeline.
func (s *primaryReturnCluster) lead(primary, timeline string) {
	status := valueObject(s.observation.Cluster, "status")
	status["currentPrimary"], status["targetPrimary"] = primary, primary
	for _, pod := range s.observation.Pods {
		name := text(pod, "metadata", "name")
		state := postgresState{SystemID: "1234567890123456789", Timeline: timeline, ReplayLSN: "2/101", InRecovery: true,
			PostmasterStart: "2026-12-26 11:20:00.000000+00"}
		role := "replica"
		if name == primary {
			role, state.InRecovery, state.ReplayLSN, state.FlushLSN = "primary", false, "", "2/100"
		}
		valueObject(pod, "metadata", "labels")["cnpg.io/instanceRole"] = role
		s.observation.States[name] = state
	}
}

func (s *primaryReturnCluster) addStorage(i int, pod object) {
	name, ns := text(pod, "metadata", "name"), "ate-system"
	id := func(part string) string { return "57000000-0000-0000-000" + strconv.Itoa(i) + "-0000000000" + part }
	class, engine := "longhorn-wffc", "v1"
	if name == primaryReturnPrevious {
		class, engine = "longhorn-v2", "v2"
	}
	pv := "pvc-" + id("01")
	valueObject(pod, "spec")["nodeName"] = "prod-worker-" + strconv.Itoa(i+1)
	valueObject(pod, "status")["podIPs"] = []any{object{"ip": text(pod, "status", "podIP")}}
	valueObject(pod, "spec")["volumes"] = []any{object{"name": "pgdata", "persistentVolumeClaim": object{"claimName": name}}}
	for _, raw := range value(pod, "spec", "containers").([]any) {
		if container := raw.(object); text(container, "name") == "postgres" {
			container["volumeMounts"] = []any{object{"name": "pgdata", "mountPath": "/var/lib/postgresql/data"}}
		}
	}
	size := object{"storage": "5Gi"}
	s.storage["persistentvolumeclaim/"+name] = object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{"name": name, "namespace": ns, "uid": id("01"), "resourceVersion": "51", "finalizers": []any{"kubernetes.io/pvc-protection"},
			"labels": object{"cnpg.io/cluster": "substrate-db"}, "ownerReferences": value(pod, "metadata", "ownerReferences")},
		"spec": object{"volumeName": pv, "storageClassName": class, "accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
			"resources": object{"requests": size}},
		"status": object{"phase": "Bound", "capacity": size}}
	s.storage["persistentvolume/"+pv] = object{"apiVersion": "v1", "kind": "PersistentVolume",
		"metadata": object{"name": pv, "uid": id("02"), "resourceVersion": "52"},
		"spec": object{"storageClassName": class, "accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem", "capacity": size,
			"persistentVolumeReclaimPolicy": "Retain", "claimRef": object{"name": name, "namespace": ns, "uid": id("01")},
			"csi": object{"driver": "driver.longhorn.io", "volumeHandle": pv}},
		"status": object{"phase": "Bound"}}
	s.storage["volumes.longhorn.io/"+pv] = object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
		"metadata": object{"name": pv, "namespace": "longhorn-system", "uid": id("03"), "resourceVersion": "53"},
		"spec":     object{"dataEngine": engine, "size": "5368709120", "numberOfReplicas": float64(3)},
		"status": object{"state": "attached", "robustness": "healthy", "currentNodeID": text(pod, "spec", "nodeName"),
			"kubernetesStatus": object{"pvName": pv, "namespace": ns, "pvcName": name}}}
}

func (s *primaryReturnCluster) volume(member string) object {
	return s.storage["volumes.longhorn.io/"+text(s.storage["persistentvolumeclaim/"+member], "spec", "volumeName")]
}

func (s *primaryReturnCluster) client() client {
	return client{context: "admin@prod", run: s.run, cnpgStreamingCutover: primaryReturnDatabase}
}

func (s *primaryReturnCluster) run(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if program == "git" {
		return []byte(streamingCutoverSource + "\trefs/heads/main\n"), nil
	}
	if len(input) != 0 || program != "kubectl" || len(args) < 4 {
		s.t.Fatalf("unexpected command: %s %v", program, args)
	}
	switch {
	case args[2] == "exec" && slices.Contains(args, "--command="+umamiTimelineSQL):
		state := s.observation.States[args[3]]
		return json.Marshal(object{"system_id": state.SystemID, "timeline": state.Timeline, "in_recovery": state.InRecovery, "history": s.history})
	case args[2] == "exec":
		return json.Marshal(s.observation.States[args[3]])
	case args[2] == "get":
		return s.read(args[3], args[4])
	case args[2] == "-n" && args[4] == "patch" && args[5] == "clusters.postgresql.cnpg.io" && slices.Contains(args, "--subresource=status"):
		return s.promote(args)
	}
	s.t.Fatalf("unexpected Kubernetes operation: %v", args)
	return nil, nil
}

func (s *primaryReturnCluster) promote(args []string) ([]byte, error) {
	s.promotions++
	target := ""
	for _, arg := range args {
		var changes []object
		if raw, found := strings.CutPrefix(arg, "--patch="); found && json.Unmarshal([]byte(raw), &changes) == nil {
			for _, change := range changes {
				if text(change, "path") == "/status/targetPrimary" {
					target = text(change, "value")
				}
				if !strings.HasPrefix(text(change, "path"), "/status/") && text(change, "op") != "test" {
					s.t.Fatalf("the switchover changed more than the database status: %v", change)
				}
			}
		}
	}
	s.lead(target, "8")
	return json.Marshal(s.observation.Cluster)
}

func (s *primaryReturnCluster) read(kind, name string) ([]byte, error) {
	switch kind {
	case "clusters.postgresql.cnpg.io":
		if s.beforePatch != nil {
			s.beforePatch()
		}
		return json.Marshal(s.observation.Cluster)
	case "cluster.postgresql.cnpg.io":
		return json.Marshal(s.observation.Cluster)
	case "pods":
		return json.Marshal(object{"metadata": object{"resourceVersion": "10"}, "items": s.observation.Pods})
	case "pod":
		return json.Marshal(cnpgRecoveryPodByName(s.observation.Pods, name))
	case "configmap":
		if journal, found := s.journals[name]; found {
			return json.Marshal(journal)
		}
		return nil, nil
	case "service", "endpointslices.discovery.k8s.io":
		return s.route(kind)
	}
	if found, ok := s.storage[kind+"/"+name]; ok {
		return json.Marshal(found)
	}
	return nil, errors.New("unexpected read " + kind + "/" + name)
}

func (s *primaryReturnCluster) route(kind string) ([]byte, error) {
	const service, uid = "substrate-db-rw", "57000000-0000-0000-0009-000000000001"
	port := object{"name": "postgres", "protocol": "TCP", "port": float64(5432)}
	if kind == "service" {
		return json.Marshal(object{"apiVersion": "v1", "kind": "Service", "metadata": object{"name": service, "namespace": "ate-system", "uid": uid,
			"resourceVersion": "61", "ownerReferences": value(s.observation.Pods[0], "metadata", "ownerReferences")},
			"spec": object{"ipFamilies": []any{"IPv4"}, "ports": []any{object{"name": "postgres", "protocol": "TCP", "port": float64(5432), "targetPort": float64(5432)}}}})
	}
	writer := cnpgRecoveryPodByName(s.observation.Pods, text(s.observation.Cluster, "status", "currentPrimary"))
	return json.Marshal(object{"metadata": object{"resourceVersion": "62"}, "items": []any{object{"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
		"metadata": object{"name": service + "-x", "namespace": "ate-system", "uid": "57000000-0000-0000-0009-000000000002", "resourceVersion": "62",
			"labels":          object{"kubernetes.io/service-name": service},
			"ownerReferences": []any{object{"apiVersion": "v1", "kind": "Service", "name": service, "uid": uid, "controller": true}}},
		"addressType": "IPv4", "ports": []any{port}, "endpoints": []any{object{
			"conditions": object{"ready": true, "serving": true, "terminating": false}, "addresses": []any{text(writer, "status", "podIP")},
			"targetRef": object{"kind": "Pod", "namespace": "ate-system", "name": text(writer, "metadata", "name"), "uid": text(writer, "metadata", "uid")}}}}}})
}

func TestCNPGPrimaryReturnMovesOnlyTheWriterRole(t *testing.T) {
	for _, trial := range []struct {
		name     string
		change   func(*primaryReturnCluster)
		target   string
		accepted bool
	}{
		{name: "V2 primary with two V1 standbys", accepted: true},
		{name: "V1 primary", change: func(s *primaryReturnCluster) { s.lead("substrate-db-2", "7") }},
		{name: "target is not a member", target: "substrate-db-9"},
		{name: "second V2 member", change: func(s *primaryReturnCluster) {
			valueObject(s.storage["persistentvolumeclaim/substrate-db-2"], "spec")["storageClassName"] = "longhorn-v2"
		}},
		{name: "primary on V1 storage", change: func(s *primaryReturnCluster) {
			claim := s.storage["persistentvolumeclaim/"+primaryReturnPrevious]
			valueObject(claim, "spec")["storageClassName"] = "longhorn-wffc"
			valueObject(s.storage["persistentvolume/"+text(claim, "spec", "volumeName")], "spec")["storageClassName"] = "longhorn-wffc"
			valueObject(s.volume(primaryReturnPrevious), "spec")["dataEngine"] = "v1"
		}},
		{name: "degraded target volume", change: func(s *primaryReturnCluster) {
			valueObject(s.volume(primaryReturnTarget), "status")["robustness"] = "degraded"
		}},
		{name: "lagging target", change: func(s *primaryReturnCluster) {
			state := s.observation.States[primaryReturnTarget]
			state.ReplayLSN = "2/FF"
			s.observation.States[primaryReturnTarget] = state
		}},
		{name: "recovery already recorded", change: func(s *primaryReturnCluster) {
			s.journals["lh-cnpg-stream-substrate-db"] = object{"metadata": object{"uid": "1", "resourceVersion": "1"}}
		}},
		{name: "V2 switchover already recorded", change: func(s *primaryReturnCluster) {
			s.journals["longhorn-v2-substrate-db-primary-switchover"] = object{"metadata": object{"uid": "1", "resourceVersion": "1"}}
		}},
		{name: "database changed before the request", change: func(s *primaryReturnCluster) {
			s.beforePatch = func() {
				valueObject(s.observation.Cluster, "status")["targetPrimaryTimestamp"] = "2026-12-28T22:00:00Z"
			}
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			cluster := newPrimaryReturnCluster(t)
			if trial.change != nil {
				trial.change(cluster)
			}
			target := trial.target
			if target == "" {
				target = primaryReturnTarget
			}
			err := runCNPGPrimaryReturn(t.Context(), cluster.client(), primaryReturnDatabase, streamingCutoverSource, primaryReturnPrevious, target)
			if (err == nil) != trial.accepted || (cluster.promotions == 1) != trial.accepted || cluster.promotions > 1 {
				t.Fatalf("unexpected result with %d requests: %v", cluster.promotions, err)
			}
			if trial.accepted && text(cluster.observation.Cluster, "status", "currentPrimary") != primaryReturnTarget {
				t.Fatal("the V1 standby did not become the writer")
			}
		})
	}
}

func TestCNPGPrimaryReturnProvesTheNewWriterBeforeItSucceeds(t *testing.T) {
	for _, trial := range []struct {
		name   string
		change func(*primaryReturnCluster)
	}{
		{name: "complete return"},
		{name: "lost writes", change: func(s *primaryReturnCluster) { s.history = "7\t2/FF\tno recovery target specified\n" }},
		{name: "former primary not following", change: func(s *primaryReturnCluster) {
			state := s.observation.States[primaryReturnPrevious]
			state.ReplayLSN = "2/FF"
			s.observation.States[primaryReturnPrevious] = state
		}},
		{name: "former primary lost its V2 volume", change: func(s *primaryReturnCluster) {
			valueObject(s.volume(primaryReturnPrevious), "metadata")["uid"] = "57000000-0000-0000-0008-000000000003"
		}},
		{name: "another member took over", change: func(s *primaryReturnCluster) { s.lead("substrate-db-2", "8") }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			cluster := newPrimaryReturnCluster(t)
			c := cluster.client()
			before, err := observeCNPGMigration(t.Context(), c, "substrate-db", streamingCutoverSource)
			if err != nil {
				t.Fatal(err)
			}
			witness, err := observeCNPGPrimaryReturn(t.Context(), c, before, primaryReturnPrevious, primaryReturnTarget)
			if err != nil {
				t.Fatal(err)
			}
			cluster.lead(primaryReturnTarget, "8")
			if trial.change != nil {
				trial.change(cluster)
			}
			err = verifyCNPGPrimaryReturned(t.Context(), c, primaryReturnDatabase, streamingCutoverSource, primaryReturnTarget, 3, witness)
			if (err == nil) != (trial.change == nil) {
				t.Fatalf("unexpected proof of the new writer: %v", err)
			}
		})
	}
}

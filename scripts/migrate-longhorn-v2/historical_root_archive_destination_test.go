package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestHistoricalRootDestinationLimitsReceiverMountsAndCommand(t *testing.T) {
	a, err := newReleasedV1ArchiveAssets("1234", strings.Repeat("a", 40), "prod-worker-1", historicalRootArchiveCapacity)
	if err != nil {
		t.Fatal(err)
	}
	config := historicalRootReceiverConfig(a)
	if value(config, "immutable") != true ||
		text(config, "data", "archive.sh") != historicalRootArchiveReceiver ||
		text(a.destination(), "spec", "storageClassName") != "longhorn-v2" ||
		text(a.destination(), "spec", "resources", "requests", "storage") != "5Gi" {
		t.Fatal("receiver script or V2 destination is unbound")
	}
	pod := historicalRootReceiverPod(a)
	volumes := value(pod, "spec", "volumes").([]any)
	containers := value(pod, "spec", "containers").([]any)
	mounts := value(containers[0].(object), "volumeMounts").([]any)
	if len(volumes) != 2 || len(containers) != 1 || len(mounts) != 2 ||
		value(pod, "spec", "automountServiceAccountToken") != false ||
		text(volumes[0].(object), "persistentVolumeClaim", "claimName") != releasedV1ArchiveDestination ||
		text(volumes[1].(object), "configMap", "name") != historicalRootArchiveScript ||
		value(mounts[1].(object), "readOnly") != true {
		t.Fatal("receiver is not confined to the archive and read-only script mounts")
	}
	binding, expected := strings.Repeat("b", 64), strings.Repeat("c", 64)
	args := historicalRootStageArgs(a.scope(), binding, expected)
	want := []string{"--context=admin@prod", "--request-timeout=9m", "exec", "--stdin",
		"--namespace=longhorn-archive-1234", "historical-root-writer", "--container=archive",
		"--pod-running-timeout=20s", "--", "/bin/bash", "-ec",
		`set -o pipefail; gzip -dc | /bin/bash /receiver/archive.sh stage "$1" "$2"`,
		"historical-root", binding, expected}
	if !slices.Equal(args, want) {
		t.Fatal("stream command changed its fixed stage or archive scope")
	}
}

func TestHistoricalRootDestinationRefusesChangedReceiverBeforeOpeningPod(t *testing.T) {
	a, err := newReleasedV1ArchiveAssets("1234", strings.Repeat("a", 40), "prod-worker-1", historicalRootArchiveCapacity)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("b", 64)
	proof := historicalRootArchiveProof{Run: "12345", Source: a.source, Job: "67890", Digest: digest}
	intent := historicalRootArchiveIntent(a, proof)
	valueObject(intent, "metadata")["uid"] = "33333333-3333-4333-8333-333333333333"
	valueObject(intent, "metadata")["resourceVersion"] = "9"
	namespace, config := a.namespace(), historicalRootReceiverConfig(a)
	valueObject(namespace, "metadata")["uid"] = "11111111-1111-4111-8111-111111111111"
	valueObject(namespace, "metadata")["resourceVersion"] = "7"
	namespace["status"] = object{"phase": "Active"}
	valueObject(config, "metadata")["uid"] = "22222222-2222-4222-8222-222222222222"
	valueObject(config, "metadata")["resourceVersion"] = "8"
	valueObject(config, "data")["archive.sh"] = "unexpected receiver script"
	wantNamespace, wantConfig := benchmarkIdentity(namespace), benchmarkIdentity(config)
	var seen int
	c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
		if program != "kubectl" || len(args) < 5 || args[2] != "get" {
			t.Fatal("unexpected archive receiver command")
		}
		seen++
		switch args[3] {
		case "namespace":
			return json.Marshal(namespace)
		case "configmap":
			if args[4] == historicalRootArchiveIntentName {
				return json.Marshal(intent)
			}
			return json.Marshal(config)
		default:
			t.Fatal("opened the destination after its script changed")
			return nil, errors.New("unexpected resource")
		}
	}}
	d := historicalRootDestination{Assets: a, Intent: benchmarkIdentity(intent), Namespace: wantNamespace, Script: wantConfig}
	bind := func(context.Context) (historicalRootTargets, error) {
		t.Fatal("opened the source before verifying the destination")
		return historicalRootTargets{}, errors.New("unexpected source observation")
	}
	if err := d.stage(t.Context(), c, proof, bind, nil); !errors.Is(err, errHistoricalRootStage) || seen != 0 {
		t.Fatalf("unbound proof gave err = %v after %d requests", err, seen)
	}
	proof.Binding = historicalCommitment(historicalRootLookup, historicalRootPlan, proof.Run, proof.Source, proof.Job, proof.Digest)
	if err := d.stage(t.Context(), c, proof, bind, nil); !errors.Is(err, errHistoricalRootStage) || seen != 1 {
		t.Fatalf("changed intent gave err = %v after %d requests", err, seen)
	}
	valueObject(intent, "data")["binding"] = proof.Binding
	seen = 0
	if err := d.stage(t.Context(), c, proof, bind, nil); !errors.Is(err, errHistoricalRootStage) || seen != 3 {
		t.Fatalf("changed script gave err = %v after %d requests", err, seen)
	}
}

func TestExecuteReaderPipesInputAndKeepsOutput(t *testing.T) {
	body := strings.Repeat("archive payload\n", 1024)
	got, err := executeReader(t.Context(), strings.NewReader(body), "cat")
	if err != nil || string(got) != body {
		t.Fatalf("streamed subprocess returned %d bytes, err = %v", len(got), err)
	}
}

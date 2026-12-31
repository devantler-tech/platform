package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	space       = "observability"
	veleroSpace = "velero"
	longhorn    = "longhorn-system"
	oldClass    = "hcloud"
	oldDriver   = "csi.hetzner.cloud"
	newClass    = "longhorn-v2"
	newDriver   = "driver.longhorn.io"
	// copiesWanted is how many healthy copies on different servers every new volume needs.
	copiesWanted = 3
	// spareShare is the part of a disk that stays free even when the new volumes are full. The
	// alert LonghornDiskSpaceLow starts at the same value.
	spareShare = 0.4
)

var (
	claims       = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	volumes      = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}
	pods         = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	deployments  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	statefulSets = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	coroots      = schema.GroupVersionResource{Group: "coroot.com", Version: "v1", Resource: "coroots"}
	canaries     = schema.GroupVersionResource{Group: "flagger.app", Version: "v1beta1", Resource: "canaries"}
	backups      = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	restores     = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "restores"}
	fileCopies   = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "podvolumebackups"}
	storageNodes = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "nodes"}
	replicas     = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "replicas"}
	blocks       = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	settings     = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "settings"}
	policies     = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
	bindings     = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}
	reviews      = schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"}

	// permanentServer matches the servers that hold the copies of Longhorn volumes.
	permanentServer = regexp.MustCompile(`^prod-worker-[0-9]+$`)

	// finished are the phases in which a backup or restore no longer runs, and settled those in
	// which the copy of one volume ended. Any other phase counts as running.
	finished = []string{"Completed", "Deleting", "PartiallyFailed", "Failed", "FailedValidation"}
	settled  = []string{"Completed", "Failed", "Canceled"}
	// quiet are the phases in which Flagger does not judge a new version.
	quiet = []string{"Initialized", "Succeeded", "Failed", "Terminated"}
)

// program is a part of Coroot as the operator runs it.
type program struct {
	resource schema.GroupVersionResource
	name     string
	copies   int64
	// part is the value of its component label.
	part string
}

var (
	server     = program{statefulSets, "coroot-coroot", 2, "coroot"}
	clickhouse = program{statefulSets, "coroot-clickhouse-shard-0", 2, "clickhouse"}
	prometheus = program{deployments, "coroot-prometheus", 1, "prometheus"}
	keeper     = program{statefulSets, "coroot-clickhouse-keeper", 3, "clickhouse-keeper"}
	operator   = program{deployments, "coroot-operator", 1, ""}

	// moving are the programs whose volumes move. Keeper is on Longhorn V2 already and keeps running.
	moving = []program{server, clickhouse, prometheus}
	// owners says which program uses each of the five claims.
	owners = map[string]program{
		"data-coroot-clickhouse-shard-0-0": clickhouse,
		"data-coroot-clickhouse-shard-0-1": clickhouse,
		"data-coroot-coroot-0":             server,
		"data-coroot-coroot-1":             server,
		"data-coroot-prometheus":           prometheus,
	}
)

func text(item unstructured.Unstructured, fields ...string) string {
	value, _, _ := unstructured.NestedString(item.Object, fields...)
	return value
}

func count(item unstructured.Unstructured, fields ...string) int64 {
	value, _, _ := unstructured.NestedInt64(item.Object, fields...)
	return value
}

// bytes reads a size, which is written as a number or as text.
func bytes(value any) (float64, error) {
	size, err := resource.ParseQuantity(fmt.Sprint(value))
	if err != nil {
		return 0, errors.New("a size is unknown")
	}
	return size.AsApproximateFloat64(), nil
}

func condition(list []any, kind string) bool {
	return slices.ContainsFunc(list, func(raw any) bool {
		entry, _ := raw.(map[string]any)
		return entry["type"] == kind && entry["status"] == "True"
	})
}

// check requires everything that can be known before the first change.
func (o operation) check(ctx context.Context, s state, stopped bool) error {
	if err := s.original(); err != nil {
		return err
	}
	if err := errors.Join(o.allowed(ctx), o.declared(ctx)); err != nil {
		return err
	}
	if err := o.room(ctx, s); err != nil {
		return err
	}
	// An earlier run stopped Coroot only after it had seen it complete.
	if !stopped {
		for _, one := range []program{operator, server, clickhouse, prometheus, keeper} {
			if err := o.complete(ctx, one); err != nil {
				return err
			}
		}
	}
	list, err := o.kube.Resource(restores).Namespace(veleroSpace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the restores: %w", err)
	}
	for _, item := range list.Items {
		if !slices.Contains(finished, text(item, "status", "phase")) {
			return errors.New("a restore is running")
		}
	}
	list, err = o.kube.Resource(canaries).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the rollouts: %w", err)
	}
	for _, item := range list.Items {
		if !slices.Contains(quiet, text(item, "status", "phase")) {
			return errors.New("flagger judges a new version, and needs Prometheus for it")
		}
	}
	return nil
}

// allowed asks the cluster whether this identity may do every step, so that a missing right is
// known before the first change.
func (o operation) allowed(ctx context.Context) error {
	for _, right := range []struct {
		resource schema.GroupVersionResource
		space    string
		verbs    []string
	}{
		{claims, space, []string{"get", "create", "delete"}},
		{volumes, "", []string{"get", "list", "patch"}},
		{pods, space, []string{"get", "list", "create", "delete"}},
		{deployments, space, []string{"get", "patch"}},
		{statefulSets, space, []string{"get", "patch", "delete"}},
		{coroots, space, []string{"get"}},
		{canaries, "", []string{"list"}},
		{backups, veleroSpace, []string{"list"}},
		{restores, veleroSpace, []string{"list"}},
		{fileCopies, veleroSpace, []string{"list"}},
		{storageNodes, longhorn, []string{"list"}},
		{replicas, longhorn, []string{"list"}},
		{blocks, longhorn, []string{"get"}},
		{settings, longhorn, []string{"get"}},
		{policies, "", []string{"create", "delete"}},
		{bindings, "", []string{"create", "delete"}},
	} {
		for _, verb := range right.verbs {
			review, err := o.kube.Resource(reviews).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "authorization.k8s.io/v1", "kind": "SelfSubjectAccessReview",
				"spec": map[string]any{"resourceAttributes": map[string]any{
					"group": right.resource.Group, "version": right.resource.Version, "resource": right.resource.Resource,
					"namespace": right.space, "verb": verb,
				}},
			}}, metav1.CreateOptions{})
			if err != nil {
				return fmt.Errorf("ask for the rights of this identity: %w", err)
			}
			if yes, _, _ := unstructured.NestedBool(review.Object, "status", "allowed"); !yes {
				return fmt.Errorf("this identity may not %s %s", verb, right.resource.Resource)
			}
		}
	}
	return nil
}

// declared requires that the manifests with the new class are live. Otherwise the operator would
// make claims on the old storage.
func (o operation) declared(ctx context.Context) error {
	coroot, err := o.coroot(ctx)
	if err != nil {
		return err
	}
	for _, part := range [][]string{{}, {"prometheus"}, {"clickhouse"}, {"clickhouse", "keeper"}} {
		if text(*coroot, append(append([]string{"spec"}, part...), "storage", "className")...) != newClass {
			return errors.New("the live Coroot settings do not ask for longhorn-v2 everywhere yet")
		}
	}
	return nil
}

func (o operation) coroot(ctx context.Context) (*unstructured.Unstructured, error) {
	coroot, err := o.kube.Resource(coroots).Namespace(space).Get(ctx, "coroot", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read the settings of Coroot: %w", err)
	}
	return coroot, nil
}

// complete requires that every wanted copy of a program runs its newest version.
func (o operation) complete(ctx context.Context, one program) error {
	item, err := o.kube.Resource(one.resource).Namespace(space).Get(ctx, one.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read %s: %w", one.name, err)
	}
	if count(*item, "spec", "replicas") != one.copies || count(*item, "status", "readyReplicas") != one.copies ||
		count(*item, "status", "updatedReplicas") != one.copies || count(*item, "status", "replicas") != one.copies ||
		count(*item, "status", "observedGeneration") < item.GetGeneration() {
		return fmt.Errorf("%s is not complete", one.name)
	}
	// Also proves that its pods are found, because a stop waits until none is left.
	running, err := o.running(ctx, one)
	if err != nil {
		return err
	}
	if int64(len(running)) != one.copies {
		return fmt.Errorf("%s has %d pods, want %d", one.name, len(running), one.copies)
	}
	return nil
}

// room requires three servers with space for a full copy of every new volume.
func (o operation) room(ctx context.Context, s state) error {
	setting, err := o.kube.Resource(settings).Namespace(longhorn).Get(ctx, "storage-over-provisioning-percentage", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read how much Longhorn may promise: %w", err)
	}
	percent, err := strconv.ParseFloat(text(*setting, "value"), 64)
	if err != nil || percent <= 0 {
		return errors.New("how much Longhorn may promise is unknown")
	}
	list, err := o.kube.Resource(storageNodes).Namespace(longhorn).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Longhorn's servers: %w", err)
	}
	promised, needed := 0.0, 0.0
	for _, one := range s {
		size, err := bytes(one.size)
		if err != nil {
			return err
		}
		used, err := o.used(ctx, one)
		if apierrors.IsNotFound(err) {
			promised += size
		} else if err != nil {
			return fmt.Errorf("read what an earlier run left for %s: %w", one.name, err)
		}
		needed += size - used
	}
	usable := 0
	for _, node := range list.Items {
		conditions, _, _ := unstructured.NestedSlice(node.Object, "status", "conditions")
		open, _, _ := unstructured.NestedBool(node.Object, "spec", "allowScheduling")
		if !permanentServer.MatchString(node.GetName()) || !open || !condition(conditions, "Ready") || !condition(conditions, "Schedulable") {
			continue
		}
		disks, _, _ := unstructured.NestedMap(node.Object, "spec", "disks")
		for name, raw := range disks {
			disk, _ := raw.(map[string]any)
			status, _, _ := unstructured.NestedMap(node.Object, "status", "diskStatus", name)
			conditions, _ := status["conditions"].([]any)
			if disk["diskType"] != "block" || disk["allowScheduling"] != true || !condition(conditions, "Schedulable") {
				continue
			}
			var sizes [4]float64
			for i, value := range []any{status["storageAvailable"], status["storageMaximum"], status["storageScheduled"], disk["storageReserved"]} {
				if sizes[i], err = bytes(value); err != nil {
					return err
				}
			}
			available, total, scheduled, reserved := sizes[0], sizes[1], sizes[2], sizes[3]
			if available-needed >= spareShare*total && (total-reserved)*percent/100-scheduled >= promised {
				usable++
				break
			}
		}
	}
	if usable < copiesWanted {
		return fmt.Errorf("only %d servers have room for the new volumes, want %d", usable, copiesWanted)
	}
	return nil
}

// used is what the new volume that an earlier run left for a claim already takes on each disk.
func (o operation) used(ctx context.Context, one part) (float64, error) {
	claim, err := o.kube.Resource(claims).Namespace(space).Get(ctx, one.name+temporary, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	if text(*claim, "status", "phase") != "Bound" {
		return 0, apierrors.NewNotFound(volumes.GroupResource(), one.name)
	}
	volume, err := o.kube.Resource(blocks).Namespace(longhorn).Get(ctx, text(*claim, "spec", "volumeName"), metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	return float64(count(*volume, "status", "actualSize")), nil
}

// backedUp waits until no running backup needs the volumes that move. All other work of a backup
// goes on meanwhile. Velero copies files through the running program, so a volume is safe to stop once
// its own copy ended. ClickHouse is left out of the backups (velero-daily-volume-policies).
func (o operation) backedUp(ctx context.Context) error {
	waiting, cancel := context.WithDeadline(ctx, deadlineBefore(ctx, stopNeeds))
	defer cancel()
	return o.until(waiting, func() error {
		list, err := o.kube.Resource(backups).Namespace(veleroSpace).List(waiting, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list the backups: %w", err)
		}
		if len(list.Items) == 0 {
			return errors.New("the list of backups is empty")
		}
		active := slices.DeleteFunc(list.Items, func(backup unstructured.Unstructured) bool {
			in, _, _ := unstructured.NestedStringSlice(backup.Object, "spec", "includedNamespaces")
			out, _, _ := unstructured.NestedStringSlice(backup.Object, "spec", "excludedNamespaces")
			return slices.Contains(finished, text(backup, "status", "phase")) || slices.Contains(out, space) ||
				(len(in) > 0 && !slices.Contains(in, "*") && !slices.Contains(in, space))
		})
		if len(active) == 0 {
			return nil
		}
		copied, err := o.kube.Resource(fileCopies).Namespace(veleroSpace).List(waiting, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list the copies of the backups: %w", err)
		}
		for _, one := range moving {
			running, err := o.running(waiting, one)
			if err != nil {
				return err
			}
			for _, pod := range running {
				for _, backup := range active {
					ended := false
					for _, item := range copied.Items {
						if item.GetLabels()["velero.io/backup-uid"] != string(backup.GetUID()) ||
							text(item, "spec", "pod", "uid") != string(pod.GetUID()) || text(item, "spec", "volume") != "data" {
							continue
						}
						if !slices.Contains(settled, text(item, "status", "phase")) {
							return fmt.Errorf("a backup is copying a volume of %s", one.name)
						}
						ended = true
					}
					if !ended && one != clickhouse {
						return fmt.Errorf("a running backup has not copied a volume of %s yet", one.name)
					}
				}
			}
		}
		return nil
	})
}

// healthy requires three healthy copies of every new volume, each on another server.
func (o operation) healthy(ctx context.Context, s state) error {
	list, err := o.kube.Resource(replicas).Namespace(longhorn).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the copies of the volumes: %w", err)
	}
	for _, one := range s {
		places := map[string]bool{}
		for _, item := range list.Items {
			if text(item, "spec", "volumeName") == one.handle && text(item, "spec", "healthyAt") != "" &&
				text(item, "spec", "failedAt") == "" && item.GetDeletionTimestamp() == nil {
				places[text(item, "spec", "nodeID")] = true
			}
		}
		if len(places) < copiesWanted {
			return fmt.Errorf("the new volume of %s has %d healthy copies, want %d", one.name, len(places), copiesWanted)
		}
	}
	return nil
}

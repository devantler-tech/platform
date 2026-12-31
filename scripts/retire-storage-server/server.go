package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const veleroNamespace = "velero"

// ours marks a server that this program closed, so that it opens no other one.
const ours = "storage.platform.devantler.tech/retiring"

// stopping marks a server that was told to shut down. It must not take programs or requests
// again, also when a later run stops early.
const stopping = "storage.platform.devantler.tech/shutting-down"

// outside is the label that keeps a server out of the load balancers, whatever its value. The
// value tells this program's label from one that somebody else set.
const (
	outside = "node.kubernetes.io/exclude-from-external-load-balancers"
	leaving = "retiring"
)

var (
	nodes       = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	pods        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	attachments = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"}
	deployments = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	backups     = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	restores    = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "restores"}

	fileCopies = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "podvolumebackups"}

	// finished are the phases in which a backup or restore no longer runs.
	finished = []string{"Completed", "Deleting", "PartiallyFailed", "Failed", "FailedValidation"}
	// settled are the phases in which the backup of one volume no longer runs.
	settled = []string{"Completed", "Failed", "Canceled"}
)

// drain moves the programs off an emptied server. It asks for each one through the eviction
// API, so a program keeps the number of copies its owner requires. The pool has to be out of
// Git before: a deploy fails while a server is closed for new programs, so that change could
// not go live any more. A running backup does not stop it: a program that the backup still has
// to copy moves later.
func (o operation) drain(ctx context.Context) error {
	if err := o.emptied(ctx); err != nil {
		return err
	}
	if err := o.undeclared(ctx); err != nil {
		return err
	}
	if restoring, err := o.running(ctx, restores); err != nil {
		return err
	} else if len(restoring) > 0 {
		return errors.New("a restore is running")
	}
	if remaining, err := o.programs(ctx); err != nil {
		return err
	} else if bare := slices.ContainsFunc(remaining, func(pod unstructured.Unstructured) bool {
		return len(pod.GetOwnerReferences()) == 0
	}); bare {
		return errors.New("a program on the server would not start again by itself")
	}
	if err := o.databases(ctx); err != nil {
		return err
	}
	if err := o.shut(ctx); err != nil {
		return fmt.Errorf("close the server for new programs: %w", err)
	}
	for {
		remaining, err := o.programs(ctx)
		if err != nil {
			return err
		}
		needed, err := o.needed(ctx)
		if err != nil {
			return err
		}
		for _, pod := range remaining {
			if needed(pod) {
				continue
			}
			if err := o.evict(ctx, pod); err != nil {
				return err
			}
		}
		used, err := o.inUse(ctx)
		if err != nil {
			return err
		}
		if len(remaining) == 0 && used == 0 {
			return nil
		}
		if err := o.wait(ctx); err != nil {
			return fmt.Errorf("the server is closed for new programs, but %d programs and %d volumes are still on it: %w",
				len(remaining), used, err)
		}
	}
}

// shut closes the server for new programs. It leaves its mark only on a server that was open:
// somebody else may have closed it for a reason, and it then has to stay closed.
func (o operation) shut(ctx context.Context) error {
	node, err := o.kube.Resource(nodes).Get(ctx, o.node, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if flag(*node, "spec", "unschedulable") {
		return nil
	}
	patch := fmt.Appendf(nil, `{"metadata":{"resourceVersion":%q,"annotations":{%q:"true"}},"spec":{"unschedulable":true}}`,
		node.GetResourceVersion(), ours)
	_, err = o.kube.Resource(nodes).Patch(ctx, o.node, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// reopen opens the server after a run that stopped. The run may have stopped because the
// cluster did not answer, or because its time was up, so this has a minute of its own.
func (o operation) reopen(ctx context.Context) error {
	again, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	for {
		_, err := o.open(again)
		if err == nil || o.wait(again) != nil {
			return err
		}
	}
}

// open lets a server that this program closed take programs again. It reports whether it did.
func (o operation) open(ctx context.Context) (bool, error) {
	node, err := o.kube.Resource(nodes).Get(ctx, o.node, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read whether the server is closed: %w", err)
	}
	if node.GetAnnotations()[stopping] == "true" {
		return false, nil
	}
	if node.GetLabels()[outside] == leaving {
		if _, err := o.kube.Resource(nodes).Patch(ctx, o.node, types.MergePatchType,
			[]byte(`{"metadata":{"labels":{"`+outside+`":null}}}`), metav1.PatchOptions{}); err != nil {
			return false, fmt.Errorf("the server still gets no requests from outside: %w", err)
		}
	}
	if node.GetAnnotations()[ours] != "true" {
		return false, nil
	}
	if _, err := o.kube.Resource(nodes).Patch(ctx, o.node, types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"`+ours+`":null}},"spec":{"unschedulable":null}}`), metav1.PatchOptions{}); err != nil {
		return false, fmt.Errorf("the server is still closed for new programs: %w", err)
	}
	return true, nil
}

func (o operation) evict(ctx context.Context, pod unstructured.Unstructured) error {
	if pod.GetDeletionTimestamp() != nil {
		return nil
	}
	eviction := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "policy/v1", "kind": "Eviction",
		"metadata":      map[string]any{"name": pod.GetName(), "namespace": pod.GetNamespace()},
		"deleteOptions": map[string]any{"preconditions": map[string]any{"uid": string(pod.GetUID())}},
	}}
	_, err := o.kube.Resource(pods).Namespace(pod.GetNamespace()).Create(ctx, eviction, metav1.CreateOptions{}, "eviction")
	// Too many requests means that another copy has to be ready first: the next round asks again.
	if err != nil && !apierrors.IsTooManyRequests(err) && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return fmt.Errorf("move a program off the server: %w", err)
	}
	return nil
}

// programs lists what a drain has to move: not the programs that run on every server, nor
// Longhorn's own instance manager, which ends with the server.
func (o operation) programs(ctx context.Context) ([]unstructured.Unstructured, error) {
	list, err := o.kube.Resource(pods).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + o.node})
	if err != nil {
		return nil, fmt.Errorf("list the programs on the server: %w", err)
	}
	return slices.DeleteFunc(list.Items, func(pod unstructured.Unstructured) bool {
		phase := text(pod, "status", "phase")
		_, static := pod.GetAnnotations()["kubernetes.io/config.mirror"]
		return text(pod, "spec", "nodeName") != o.node || phase == "Succeeded" || phase == "Failed" || static ||
			slices.ContainsFunc(pod.GetOwnerReferences(), func(owner metav1.OwnerReference) bool {
				return owner.Kind == "DaemonSet" || owner.Kind == "InstanceManager"
			})
	}), nil
}

// inUse counts what still ties a volume to the server.
func (o operation) inUse(ctx context.Context) (int, error) {
	count, err := o.serving(ctx)
	if err != nil {
		return 0, err
	}
	list, err := o.kube.Resource(attachments).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, fmt.Errorf("list the attached volumes: %w", err)
	}
	for _, attachment := range list.Items {
		if text(attachment, "spec", "nodeName") == o.node {
			count++
		}
	}
	return count, nil
}

// running lists the backups or restores that have not ended. An unknown phase counts as running.
func (o operation) running(ctx context.Context, resource schema.GroupVersionResource) ([]unstructured.Unstructured, error) {
	list, err := o.kube.Resource(resource).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the %s: %w", resource.Resource, err)
	}
	if resource == backups && len(list.Items) == 0 {
		return nil, errors.New("the list of backups is empty")
	}
	return slices.DeleteFunc(list.Items, func(item unstructured.Unstructured) bool {
		return slices.Contains(finished, text(item, "status", "phase"))
	}), nil
}

// needed tells which programs a running backup still needs where they are. Velero copies the
// files of a volume from the server on which the program runs, so the program may only move
// once the backup has a complete copy of each of its claims. A claim that the backup saves in
// another way, or not at all, never gets such a copy: its program moves when the backup ends.
func (o operation) needed(ctx context.Context) (func(unstructured.Unstructured) bool, error) {
	active, err := o.running(ctx, backups)
	if err != nil {
		return nil, err
	}
	if len(active) == 0 {
		return func(unstructured.Unstructured) bool { return false }, nil
	}
	list, err := o.kube.Resource(fileCopies).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the backups of volumes: %w", err)
	}
	type volume struct{ backup, pod, name string }
	saved, busy := map[volume]bool{}, map[string]bool{}
	for _, one := range list.Items {
		pod, phase := text(one, "spec", "pod", "uid"), text(one, "status", "phase")
		if !slices.Contains(settled, phase) {
			busy[pod] = true
		}
		if phase == "Completed" {
			saved[volume{one.GetLabels()["velero.io/backup-uid"], pod, text(one, "spec", "volume")}] = true
		}
	}
	return func(pod unstructured.Unstructured) bool {
		// Velero itself and its helpers do the copying.
		if pod.GetNamespace() == veleroNamespace || busy[string(pod.GetUID())] {
			return true
		}
		mounts, _, _ := unstructured.NestedSlice(pod.Object, "spec", "volumes")
		for _, raw := range mounts {
			mount, _ := raw.(map[string]any)
			if mount["persistentVolumeClaim"] == nil && mount["ephemeral"] == nil {
				continue
			}
			name, _ := mount["name"].(string)
			for _, backup := range active {
				if !saved[volume{string(backup.GetUID()), string(pod.GetUID()), name}] {
					return true
				}
			}
		}
		return false
	}, nil
}

// databases waits until a running backup has copied every database whose main copy is on the
// server. The database operator moves that role away as soon as the server is closed. This
// restarts the old main copy and promotes another one. Both remove files, and Velero gives up
// the backup of a volume when a file disappears while it reads.
func (o operation) databases(ctx context.Context) error {
	for {
		needed, err := o.needed(ctx)
		if err != nil {
			return err
		}
		list, err := o.kube.Resource(pods).List(ctx, metav1.ListOptions{LabelSelector: "cnpg.io/podRole=instance"})
		if err != nil {
			return fmt.Errorf("list the databases: %w", err)
		}
		database := func(pod unstructured.Unstructured) string {
			return pod.GetNamespace() + "/" + pod.GetLabels()["cnpg.io/cluster"]
		}
		switching := map[string]bool{}
		for _, pod := range list.Items {
			if text(pod, "spec", "nodeName") == o.node && pod.GetLabels()["cnpg.io/instanceRole"] == "primary" {
				switching[database(pod)] = true
			}
		}
		if !slices.ContainsFunc(list.Items, func(pod unstructured.Unstructured) bool {
			return switching[database(pod)] && needed(pod)
		}) {
			return nil
		}
		if err := o.wait(ctx); err != nil {
			return fmt.Errorf("the running backup has not copied a database on the server yet: %w", err)
		}
	}
}

// undeclared requires that the autoscaler no longer has the pool of the server. Otherwise it
// would buy a new one.
func (o operation) undeclared(ctx context.Context) error {
	list, err := o.kube.Resource(deployments).Namespace("kube-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("read the autoscaler: %w", err)
	}
	pool, found := oldServer.FindStringSubmatch(o.node)[1], 0
	for _, deployment := range list.Items {
		containers, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
		for _, raw := range containers {
			container, _ := raw.(map[string]any)
			command, _, _ := unstructured.NestedStringSlice(container, "command")
			args, _, _ := unstructured.NestedStringSlice(container, "args")
			for _, word := range append(command, args...) {
				if !strings.HasPrefix(word, "--nodes=") {
					continue
				}
				found++
				if !rolledOut(deployment) {
					return errors.New("the autoscaler does not run with its new settings yet")
				}
				if strings.HasSuffix(word, ":"+pool) {
					return errors.New("the autoscaler still has the pool of this server")
				}
			}
		}
	}
	if found == 0 {
		return errors.New("no pool of the autoscaler is found")
	}
	return nil
}

// rolledOut says whether every copy of a program runs with its newest settings.
func rolledOut(deployment unstructured.Unstructured) bool {
	seen, _, _ := unstructured.NestedInt64(deployment.Object, "status", "observedGeneration")
	want, _, _ := unstructured.NestedInt64(deployment.Object, "spec", "replicas")
	all, _, _ := unstructured.NestedInt64(deployment.Object, "status", "replicas")
	updated, _, _ := unstructured.NestedInt64(deployment.Object, "status", "updatedReplicas")
	return seen >= deployment.GetGeneration() && all == want && updated == want
}

type server struct {
	node types.UID

	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Protection struct {
		Delete  bool `json:"delete"`
		Rebuild bool `json:"rebuild"`
	} `json:"protection"`
}

// ready drains an emptied server and checks once more that nothing is left on it.
func (o operation) ready(ctx context.Context) (server, error) {
	if err := o.drain(ctx); err != nil {
		return server{}, err
	}
	if err := o.leave(ctx); err != nil {
		return server{}, err
	}
	// The programs that just moved take their volumes along. Those are not healthy until they
	// are attached on the other server. The autoscaler may have moved as well.
	for {
		err := cmp.Or(o.emptied(ctx), o.undeclared(ctx))
		if err == nil {
			break
		}
		if o.wait(ctx) != nil {
			return server{}, err
		}
	}
	return o.checked(ctx)
}

// leave takes the server out of the load balancers and gives open connections time to end.
// Every server passes on requests from outside, also one that is closed for new programs. When one is deleted
// while requests still come through it, they get no answer until the connection times out.
func (o operation) leave(ctx context.Context) error {
	node, err := o.kube.Resource(nodes).Get(ctx, o.node, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the server: %w", err)
	}
	target, err := o.server(ctx, text(*node, "spec", "providerID"))
	if err != nil {
		return err
	}
	if _, set := node.GetLabels()[outside]; !set {
		if _, err := o.kube.Resource(nodes).Patch(ctx, o.node, types.MergePatchType,
			fmt.Appendf(nil, `{"metadata":{"labels":{%q:%q}}}`, outside, leaving), metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("take the server out of the load balancers: %w", err)
		}
	}
	for {
		used, err := o.balanced(ctx, target.ID)
		if err == nil && !used {
			break
		}
		if err != nil && ctx.Err() == nil {
			return err
		}
		if err := o.wait(ctx); err != nil {
			return fmt.Errorf("a load balancer may still send requests to the server: %w", err)
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(o.linger):
		return nil
	}
}

// balanced says whether a load balancer sends requests to the server.
func (o operation) balanced(ctx context.Context, id int64) (bool, error) {
	type direct struct {
		Server *struct {
			ID int64 `json:"id"`
		} `json:"server"`
	}
	var found struct {
		LoadBalancers *[]struct {
			Targets []struct {
				direct
				Targets []direct `json:"targets"`
			} `json:"targets"`
		} `json:"load_balancers"`
		Meta struct {
			Pagination struct {
				Next *int `json:"next_page"`
			} `json:"pagination"`
		} `json:"meta"`
	}
	if err := o.call(ctx, http.MethodGet, "/load_balancers?per_page=50", nil, &found); err != nil {
		return false, err
	}
	// Production always has load balancers, so an empty list is no answer either.
	if found.LoadBalancers == nil || len(*found.LoadBalancers) == 0 || found.Meta.Pagination.Next != nil {
		return false, errors.New("hetzner gave no complete list of load balancers")
	}
	for _, balancer := range *found.LoadBalancers {
		for _, target := range balancer.Targets {
			for _, one := range append(target.Targets, target.direct) {
				if one.Server != nil && one.Server.ID == id {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// checked requires that nothing is left on a drained server and that Hetzner has the same one.
func (o operation) checked(ctx context.Context) (server, error) {
	if err := o.undeclared(ctx); err != nil {
		return server{}, err
	}
	node, err := o.kube.Resource(nodes).Get(ctx, o.node, metav1.GetOptions{})
	if err != nil {
		return server{}, fmt.Errorf("read the server: %w", err)
	}
	if !flag(*node, "spec", "unschedulable") {
		return server{}, errors.New("the server is not drained")
	}
	remaining, err := o.programs(ctx)
	if err != nil {
		return server{}, err
	}
	used, err := o.inUse(ctx)
	if err != nil {
		return server{}, err
	}
	if len(remaining) > 0 || used > 0 {
		return server{}, fmt.Errorf("%d programs and %d volumes are still on the server", len(remaining), used)
	}
	target, err := o.server(ctx, text(*node, "spec", "providerID"))
	if err != nil {
		return server{}, err
	}
	target.node = node.GetUID()
	if target.Protection.Delete || target.Protection.Rebuild {
		if err := o.call(ctx, http.MethodPost, target.address()+"/actions/change_protection",
			map[string]bool{"delete": false, "rebuild": false}, nil); err != nil {
			return server{}, err
		}
	}
	return target, nil
}

func (s server) address() string { return "/servers/" + strconv.FormatInt(s.ID, 10) }

// stopping sets or removes the mark of a server that was told to shut down.
func (o operation) stopping(ctx context.Context, value string) error {
	if _, err := o.kube.Resource(nodes).Patch(ctx, o.node, types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"`+stopping+`":`+value+`}}}`), metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("note on the server that it shuts down: %w", err)
	}
	return nil
}

// off shuts the server down, so that it closes its last connections itself: the load balancer
// leaves them open when it drops a server. A server that does not turn off in time is deleted
// as it is. It is empty, and left like this it would block every deploy.
func (o operation) off(ctx context.Context, address string) error {
	asked, late := false, time.Time{}
	for {
		var found struct {
			Server struct {
				Status string `json:"status"`
			} `json:"server"`
		}
		err := o.call(ctx, http.MethodGet, address, nil, &found)
		if err == nil && found.Server.Status == "off" {
			return nil
		}
		if err == nil && !asked {
			if err := o.stopping(ctx, `"true"`); err != nil {
				return errors.Join(errKept, err)
			}
			// Only a clear refusal shows that nothing happened.
			if err := o.call(ctx, http.MethodPost, address+"/actions/shutdown", nil, nil); errors.Is(err, errRefused) {
				return errors.Join(errKept, err, o.stopping(ctx, "null"))
			} else if err != nil {
				return fmt.Errorf("shut the server down: %w", err)
			}
			asked, late = true, time.Now().Add(o.linger)
		}
		if asked && time.Now().After(late) {
			return nil
		}
		if ended := o.wait(ctx); ended != nil {
			if !asked {
				return errors.Join(errKept, ended, err)
			}
			return fmt.Errorf("the server was told to shut down, but is not deleted yet. Run this step again: %w", errors.Join(ended, err))
		}
	}
}

// remove shuts the server down and deletes it at Hetzner, then what the cluster still remembers
// of it. Disks that were attached to it stay at Hetzner.
func (o operation) remove(ctx context.Context, target server) error {
	address := target.address()
	if ctx.Err() != nil {
		return errors.Join(errKept, ctx.Err())
	}
	if err := o.off(ctx, address); err != nil {
		return err
	}
	// The server was shut down, so it stays closed for programs whatever happens here.
	if err := o.call(ctx, http.MethodDelete, address, nil, nil); err != nil {
		return fmt.Errorf("the server was shut down, but is not deleted. Run this step again: %w", err)
	}
	// From here on Hetzner has accepted the deletion, so a failed question changes nothing.
	for {
		err := o.call(ctx, http.MethodGet, address, nil, nil)
		if errors.Is(err, errGone) {
			break
		}
		if ended := o.wait(ctx); ended != nil {
			return fmt.Errorf("the server is not confirmed gone: %w", errors.Join(ended, err))
		}
	}
	if err := o.kube.Resource(nodes).Delete(ctx, o.node, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &target.node},
	}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("the server is deleted, but the cluster still lists it: %w", err)
	}
	return o.forget(ctx)
}

// forget deletes Longhorn's entry of a deleted server. Longhorn refuses that until it has
// noticed that the server is gone.
func (o operation) forget(ctx context.Context) error {
	for {
		err := o.kube.Resource(storageNodes).Namespace(longhornNamespace).Delete(ctx, o.node, metav1.DeleteOptions{})
		if err == nil || apierrors.IsNotFound(err) {
			return nil
		}
		if o.wait(ctx) != nil {
			return fmt.Errorf("the server is deleted, but Longhorn still lists it: %w", err)
		}
	}
}

// identified requires that the server at Hetzner is the one in the cluster. It reports true
// if an earlier run deleted the server and only Longhorn's entry is left.
func (o operation) identified(ctx context.Context) (bool, error) {
	node, err := o.kube.Resource(nodes).Get(ctx, o.node, metav1.GetOptions{})
	if err == nil {
		_, err = o.server(ctx, text(*node, "spec", "providerID"))
		return false, err
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("read the server: %w", err)
	}
	found, err := o.find(ctx)
	if err != nil {
		return false, err
	}
	if len(found) > 0 {
		return false, errors.New("the server is still at Hetzner, but the cluster does not know it")
	}
	return true, nil
}

// server finds the one server that has both the name and the number the cluster knows.
func (o operation) server(ctx context.Context, provider string) (server, error) {
	found, err := o.find(ctx)
	if err != nil {
		return server{}, err
	}
	if len(found) == 0 {
		return server{}, errors.New("hetzner does not have this server any more: run again when the cluster no longer lists it")
	}
	if len(found) != 1 || found[0].Name != o.node || provider != "hcloud://"+strconv.FormatInt(found[0].ID, 10) {
		return server{}, errors.New("the server at Hetzner is not the one in the cluster")
	}
	return found[0], nil
}

func (o operation) find(ctx context.Context) ([]server, error) {
	var found struct {
		Servers *[]server `json:"servers"`
	}
	if err := o.call(ctx, http.MethodGet, "/servers?name="+url.QueryEscape(o.node), nil, &found); err != nil {
		return nil, err
	}
	if found.Servers == nil {
		return nil, errors.New("hetzner gave no list of servers")
	}
	return *found.Servers, nil
}

var (
	errGone    = errors.New("not found at Hetzner")
	errRefused = errors.New("hetzner refused")
	errKept    = errors.New("the server is not deleted")
)

func (o operation) call(ctx context.Context, method, address string, body, into any) error {
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		content = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, o.hetzner+address, content)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+o.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := o.client.Do(request)
	if err != nil {
		return fmt.Errorf("ask Hetzner: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return errGone
	}
	if response.StatusCode >= 400 && response.StatusCode < 500 {
		return fmt.Errorf("%w: it answered %d to %s", errRefused, response.StatusCode, method)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("hetzner answered %d to %s", response.StatusCode, method)
	}
	if into == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(into); err != nil {
		return fmt.Errorf("read Hetzner's answer: %w", err)
	}
	return nil
}

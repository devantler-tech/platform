package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"time"
)

const rustFSServiceHold = "storage.platform.devantler.tech/rustfs-service-hold"

func rustFSServiceTarget() object {
	return object{"app": rustFSWorkload}
}

func rustFSServiceFenceState(service object, expected benchmarkResource, run, source string) (bool, error) {
	if !recoveredNativeObject(service, "v1", "Service", rustFSNamespace) ||
		text(service, "metadata", "name") != rustFSWorkload ||
		(expected != (benchmarkResource{}) && benchmarkIdentity(service) != expected) ||
		text(service, "metadata", "annotations", "meta.helm.sh/release-name") != rustFSRelease ||
		text(service, "metadata", "annotations", "meta.helm.sh/release-namespace") != rustFSNamespace ||
		text(service, "spec", "type") != "ClusterIP" {
		return false, errRustFSCopy
	}
	if _, err := netip.ParseAddr(text(service, "spec", "clusterIP")); err != nil {
		return false, errRustFSCopy
	}
	selector := valueObject(service, "spec", "selector")
	annotation := value(service, "metadata", "annotations", rustFSServiceHold)
	if annotation == nil && reflect.DeepEqual(selector, rustFSServiceTarget()) {
		return false, nil
	}
	held := rustFSServiceTarget()
	held[rustFSServiceHold] = run
	if !validBenchmarkOwner(run, source) || annotation != run+":"+source || !reflect.DeepEqual(selector, held) {
		return false, errRustFSCopy
	}
	return true, nil
}

func (c client) observeRustFSService(ctx context.Context, r rustFSCopyRecord) (object, bool, error) {
	service, err := c.get(ctx, "service", rustFSNamespace, rustFSWorkload, false)
	if err != nil {
		return nil, false, err
	}
	paused, err := rustFSServiceFenceState(service, r.Service, r.Run, r.Source)
	return service, paused, err
}

func (c client) pauseRustFSService(ctx context.Context, r rustFSCopyRecord) (bool, error) {
	service, paused, err := c.observeRustFSService(ctx, r)
	if err != nil {
		return false, err
	}
	if !paused {
		if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
			return false, err
		}
		selector := rustFSServiceTarget()
		selector[rustFSServiceHold] = r.Run
		annotations := maps.Clone(valueObject(service, "metadata", "annotations"))
		annotations[rustFSServiceHold] = r.Run + ":" + r.Source
		return false, c.patch(ctx, "service", rustFSNamespace, service,
			object{"op": "test", "path": "/spec/selector", "value": rustFSServiceTarget()},
			object{"op": "replace", "path": "/spec/selector", "value": selector},
			object{"op": "add", "path": "/metadata/annotations", "value": annotations})
	}
	err = waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		return c.verifyRustFSServicePaused(ctx, r)
	})
	if err != nil {
		return false, fmt.Errorf("RustFS Service endpoint drain is unverified: %w", err)
	}
	return true, nil
}

func (c client) verifyRustFSServicePaused(ctx context.Context, r rustFSCopyRecord) error {
	_, paused, err := c.observeRustFSService(ctx, r)
	if err != nil || !paused {
		return errors.Join(err, errRustFSCopy)
	}
	return c.verifyRustFSCopyNoReadyEndpoint(ctx)
}

// Namespace-scoped service selectors cannot select Pods in another namespace.
// Check every local selector and ready EndpointSlice for the exact writer,
// including manually managed slices.
func (c client) verifyRustFSClientRoutes(ctx context.Context, pod object, exposed bool) error {
	services, err := c.list(ctx, "services", rustFSNamespace)
	if err != nil {
		return err
	}
	labels := valueObject(pod, "metadata", "labels")
	matches := 0
	for _, service := range services {
		selector := valueObject(service, "spec", "selector")
		if len(selector) == 0 {
			continue
		}
		selected := true
		for key, raw := range selector {
			expected, valid := raw.(string)
			if !valid {
				return errRustFSCopy
			}
			if actual, ok := labels[key].(string); !ok || actual != expected {
				selected = false
				break
			}
		}
		if selected {
			if !exposed || text(service, "metadata", "name") != rustFSWorkload {
				return errRustFSCopy
			}
			matches++
		}
	}
	if exposed && matches != 1 {
		return errRustFSCopy
	}
	slices, err := c.list(ctx, "endpointslices.discovery.k8s.io", rustFSNamespace)
	if err != nil {
		return err
	}
	id := benchmarkIdentity(pod)
	address := text(pod, "status", "podIP")
	for _, slice := range slices {
		endpoints, _ := value(slice, "endpoints").([]any)
		for _, raw := range endpoints {
			endpoint, _ := raw.(object)
			if value(endpoint, "conditions", "ready") == false {
				continue
			}
			targetsWriter := text(endpoint, "targetRef", "uid") == id.UID
			addresses, _ := value(endpoint, "addresses").([]any)
			for _, entry := range addresses {
				targetsWriter = targetsWriter || address != "" && entry == address
			}
			if targetsWriter && (!exposed || text(slice, "metadata", "labels", "kubernetes.io/service-name") != rustFSWorkload) {
				return errRustFSCopy
			}
		}
	}
	return nil
}

func (c client) openRustFSService(ctx context.Context, r rustFSCopyRecord) error {
	service, paused, err := c.observeRustFSService(ctx, r)
	if err != nil || !paused {
		return err
	}
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return err
	}
	return c.patchRustFSServiceOpen(ctx, service)
}

func (c client) openRustFSServiceToVerifiedV2(ctx context.Context, r rustFSCopyRecord) error {
	service, paused, err := c.observeRustFSService(ctx, r)
	if err != nil || !paused || r.Phase != "v2-verified" || r.RetainedClaimFence.BindingUID == "" {
		return errors.Join(err, errRustFSCopy)
	}
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return err
	}
	if err := c.verifyRustFSWitnessedProcess(ctx, r); err != nil {
		return err
	}
	return c.patchRustFSServiceOpen(ctx, service)
}

func (c client) verifyRustFSWitnessedProcess(ctx context.Context, r rustFSCopyRecord) error {
	pod, err := c.get(ctx, "pod", rustFSNamespace, r.ServingPod.Name, true)
	if err != nil {
		return err
	}
	if !recoveredNativeObject(pod, "v1", "Pod", rustFSNamespace) ||
		!podReferencesClaim(pod, rustFSTarget) || podReferencesClaim(pod, rustFSClaim) {
		return errRustFSV2ProcessChanged
	}
	process, err := rustFSRunningProcess(pod)
	if err != nil || !r.witnessedV2Process(rustFSV2Serving{Pod: benchmarkIdentity(pod), Process: process}) {
		return errors.Join(err, errRustFSV2ProcessChanged)
	}
	return nil
}

func (c client) patchRustFSServiceOpen(ctx context.Context, service object) error {
	annotations := maps.Clone(valueObject(service, "metadata", "annotations"))
	delete(annotations, rustFSServiceHold)
	return c.patch(ctx, "service", rustFSNamespace, service,
		object{"op": "test", "path": "/spec/selector", "value": valueObject(service, "spec", "selector")},
		object{"op": "replace", "path": "/spec/selector", "value": rustFSServiceTarget()},
		object{"op": "replace", "path": "/metadata/annotations", "value": annotations})
}

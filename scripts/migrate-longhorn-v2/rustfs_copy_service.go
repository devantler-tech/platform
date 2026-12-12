package main

import (
	"context"
	"errors"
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
	return err == nil, err
}

func (c client) verifyRustFSServicePaused(ctx context.Context, r rustFSCopyRecord) error {
	_, paused, err := c.observeRustFSService(ctx, r)
	if err != nil || !paused {
		return errors.Join(err, errRustFSCopy)
	}
	return c.verifyRustFSCopyNoReadyEndpoint(ctx)
}

func (c client) openRustFSService(ctx context.Context, r rustFSCopyRecord) error {
	service, paused, err := c.observeRustFSService(ctx, r)
	if err != nil || !paused {
		return err
	}
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return err
	}
	annotations := maps.Clone(valueObject(service, "metadata", "annotations"))
	delete(annotations, rustFSServiceHold)
	return c.patch(ctx, "service", rustFSNamespace, service,
		object{"op": "test", "path": "/spec/selector", "value": valueObject(service, "spec", "selector")},
		object{"op": "replace", "path": "/spec/selector", "value": rustFSServiceTarget()},
		object{"op": "replace", "path": "/metadata/annotations", "value": annotations})
}

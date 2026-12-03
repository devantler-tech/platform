package main

import (
	"context"
	"errors"
	"reflect"
)

var errCorootApplicationQuiesce = errors.New("the selected Coroot application member is not isolated from its serving peer")

func verifyCorootApplicationPeer(ctx context.Context, c client, sources corootApplicationSources, target int) error {
	if target < 0 || target >= len(sources.Members) || c.readProviderVolume == nil {
		return errCorootApplicationQuiesce
	}
	controller, err := c.get(ctx, "statefulset", corootApplicationNamespace, corootApplication, false)
	if err != nil || !corootApplicationControllerHasReadyMembers(controller, 1) ||
		benchmarkIdentity(controller) != sources.Controller ||
		value(controller, "metadata", "generation") != sources.Generation ||
		text(controller, "status", "currentRevision") != sources.Revision {
		return errors.Join(err, errCorootApplicationQuiesce)
	}
	budget, err := c.get(ctx, "poddisruptionbudget", corootApplicationNamespace, corootApplication, false)
	if err != nil || benchmarkIdentity(budget) != sources.Budget || !corootApplicationBudgetMatches(budget, controller, 1) {
		return errors.Join(err, errCorootApplicationQuiesce)
	}
	service, err := c.get(ctx, "service", corootApplicationNamespace, corootApplication, false)
	if err != nil || benchmarkIdentity(service) != sources.Service ||
		!reflect.DeepEqual(value(service, "spec", "selector"), value(controller, "spec", "selector", "matchLabels")) {
		return errors.Join(err, errCorootApplicationQuiesce)
	}
	pod, err := c.get(ctx, "pod", corootApplicationNamespace, sources.Members[target].Pod.Name, true)
	if err != nil || pod != nil {
		return errors.Join(err, errCorootApplicationQuiesce)
	}
	peer := 1 - target
	checked, err := readCorootApplicationMember(ctx, c, sources, peer)
	if err != nil || checked != sources.Members[peer] ||
		!verifyCorootApplicationEndpoints(ctx, c, sources.Service, checked.Pod) {
		return errors.Join(err, errCorootApplicationQuiesce)
	}
	return nil
}

func readDetachedCorootApplicationSource(ctx context.Context, c client, member corootApplicationMember) error {
	source := member.Source
	original := corootApplicationProviderDisk(source)
	original.Node, original.Attachment = member.Node.Name, member.Attachment
	pv, err := readDetachedProviderCNPGOriginal(ctx, c, original, "Bound")
	if err != nil {
		return err
	}
	pvc, err := c.get(ctx, "persistentvolumeclaim", corootApplicationNamespace, source.Claim, false)
	if err != nil {
		return err
	}
	current, err := validateCorootApplicationProviderClaim(source.Claim, pvc, pv)
	if err != nil || current != source {
		return errors.Join(err, errCorootApplicationQuiesce)
	}
	return nil
}

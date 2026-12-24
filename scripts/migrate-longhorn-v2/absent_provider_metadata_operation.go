package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	observeAbsentProviderOperation  = "observe-absent-provider-metadata"
	retireAbsentProviderOperation   = "retire-absent-provider-metadata"
	absentProviderObservationSource = "LONGHORN_ABSENT_PROVIDER_OBSERVATION_SOURCE"
)

func authorizeAbsentProviderMetadata(getenv func(string) string, operation string) (target, digest string, err error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	parts := strings.Split(raw, ":")
	length := 2
	if operation == retireAbsentProviderOperation {
		length = 3
	}
	if (operation != observeAbsentProviderOperation && operation != retireAbsentProviderOperation) ||
		getenv("LONGHORN_V2_OPERATION") != operation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" || len(parts) != length || parts[0] != operation {
		return "", "", errAbsentProviderMetadata
	}
	target = parts[1]
	if namespace, _ := absentProviderMetadataTarget(target); namespace == "" {
		return "", "", errAbsentProviderMetadata
	}
	if length == 3 {
		digest = parts[2]
		if !retentionDigest.MatchString(digest) || getenv(absentProviderObservationSource) != "" {
			return "", "", errAbsentProviderMetadata
		}
	} else if !validBenchmarkOwner(getenv("GITHUB_RUN_ID"), getenv(absentProviderObservationSource)) {
		return "", "", errAbsentProviderMetadata
	}
	return target, digest, authorizeWorkflow(getenv, raw)
}

func dispatchAbsentProviderMetadata(ctx context.Context, c client, getenv func(string) string, operation string) (string, error) {
	target, digest, err := authorizeAbsentProviderMetadata(getenv, operation)
	token, source, run := getenv("HCLOUD_TOKEN"), getenv("GITHUB_SHA"), getenv("GITHUB_RUN_ID")
	if operation == observeAbsentProviderOperation {
		source = getenv(absentProviderObservationSource)
	}
	if err != nil || c.context != "admin@prod" || token == "" || !validBenchmarkOwner(run, source) {
		return "", errAbsentProviderMetadata
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if operation == retireAbsentProviderOperation {
		if err := retireAbsentProviderMetadata(ctx, c, nil, token, source, run, target, digest); err != nil {
			return "", err
		}
		return fmt.Sprintf("ABSENT_PROVIDER_METADATA=RETIRED target=%s provider=ABSENT claim=ABSENT pv=ABSENT receipt=RETAINED", target), nil
	}
	receipt, checkpoint, err := readAbsentProviderMetadataReceipt(ctx, c, target)
	if err != nil {
		return "", err
	}
	if checkpoint != nil {
		graph, err := readAbsentProviderMetadataGraph(ctx, c, target)
		if err != nil {
			return "", err
		}
		if absentProviderMetadataGone(graph, receipt.Binding) {
			if err := verifyAbsentProviderMetadataGone(ctx, c, nil, token, source, receipt, checkpoint); err != nil {
				return "", err
			}
			return fmt.Sprintf("ABSENT_PROVIDER_METADATA=VERIFIED target=%s provider=ABSENT claim=ABSENT pv=ABSENT receipt=RETAINED writes=0", target), nil
		}
	}
	binding, err := observeAbsentProviderMetadata(ctx, c, nil, token, source, target)
	if err != nil || checkpoint != nil && receipt.Binding != binding {
		return "", errAbsentProviderMetadata
	}
	return fmt.Sprintf("ABSENT_PROVIDER_METADATA=OBSERVED target=%s provider=ABSENT reclaim=RETAIN sha=%s digest=%s writes=0",
		target, source, absentProviderMetadataDigest(target, source, binding)), nil
}

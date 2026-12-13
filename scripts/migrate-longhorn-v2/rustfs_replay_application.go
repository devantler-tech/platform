package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"reflect"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func newRustFSReplayCredentialSecret(run string) (object, error) {
	if !validCanonicalRunID(run) {
		return nil, errRustFSReplayScope
	}
	var access [12]byte
	var secret [32]byte
	if _, err := rand.Read(access[:]); err != nil {
		return nil, errRustFSReplayScope
	}
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, errRustFSReplayScope
	}
	return object{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "immutable": true,
		"metadata": object{"name": rustFSReplaySecret, "namespace": rustFSReplayNamespacePrefix + run,
			"labels": object{rustFSReplayOwner: run, "velero.io/exclude-from-backup": "true"}},
		"data": object{
			"RUSTFS_ACCESS_KEY": base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(access[:]))),
			"RUSTFS_SECRET_KEY": base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(secret[:]))),
		}}, nil
}

func rustFSReplayCredentials(secret object, run string, id benchmarkResource) (aws.Credentials, error) {
	var zero aws.Credentials
	namespace := rustFSReplayNamespacePrefix + run
	if !validCanonicalRunID(run) || !stageResourceMatches(id, rustFSReplaySecret, namespace) ||
		!recoveredNativeObject(secret, "v1", "Secret", namespace) || benchmarkIdentity(secret) != id ||
		text(secret, "metadata", "labels", rustFSReplayOwner) != run ||
		text(secret, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		text(secret, "type") != "Opaque" || value(secret, "immutable") != true ||
		len(valueObject(secret, "data")) != 2 || value(secret, "metadata", "ownerReferences") != nil {
		return zero, errRustFSReplayScope
	}
	access, accessOK := rustFSSecretField(secret, "RUSTFS_ACCESS_KEY")
	key, keyOK := rustFSSecretField(secret, "RUSTFS_SECRET_KEY")
	if !accessOK || !keyOK || len(access) != 24 || !retentionDigest.MatchString(key) {
		return zero, errRustFSReplayScope
	}
	if _, err := hex.DecodeString(access); err != nil {
		return zero, errRustFSReplayScope
	}
	return aws.Credentials{AccessKeyID: access, SecretAccessKey: key, Source: "RustFS isolated recovery credential"}, nil
}

func (c client) readRustFSReplayApplication(ctx context.Context, run string, id benchmarkResource) (object, error) {
	namespace := rustFSReplayNamespacePrefix + run
	if c.context != "admin@prod" || !validCanonicalRunID(run) || !stageResourceMatches(id, rustFSReplayApp, namespace) {
		return nil, errRustFSReplayScope
	}
	pod, err := c.get(ctx, "pod", namespace, id.Name, false)
	if err != nil || benchmarkIdentity(pod) != id || !recoveredNativeObject(pod, "v1", "Pod", namespace) ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
		text(pod, "spec", "serviceAccountName") != "default" {
		return nil, errRustFSReplayScope
	}
	node := text(pod, "spec", "nodeName")
	expected, err := c.expectedCopyPodTopology(ctx, pod, rustFSReplayApplication(run), node)
	if err != nil || node == "" || !matchStorageCopyVolumePodShape(pod, expected, namespace, rustFSReplayOwner) {
		return nil, errRustFSReplayScope
	}
	actualContainer := value(pod, "spec", "containers").([]any)[0].(object)
	expectedContainer := value(expected, "spec", "containers").([]any)[0].(object)
	if !reflect.DeepEqual(value(actualContainer, "resources"), value(expectedContainer, "resources")) {
		return nil, errRustFSReplayScope
	}
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 {
		return nil, errRustFSReplayScope
	}
	status, _ := statuses[0].(object)
	_, err = time.Parse(time.RFC3339, text(status, "state", "running", "startedAt"))
	if err != nil || text(status, "name") != rustFSWorkload || value(status, "ready") != true ||
		value(status, "restartCount") != float64(0) || !rustFSUsesPinnedImage(text(status, "imageID")) {
		return nil, errRustFSReplayScope
	}
	return pod, nil
}

func (c client) rustFSReplayObjectWitness(ctx context.Context, run string, pod, secret benchmarkResource) (string, error) {
	namespace := rustFSReplayNamespacePrefix + run
	if c.context != "admin@prod" || !validCanonicalRunID(run) || !stageResourceMatches(secret, rustFSReplaySecret, namespace) {
		return "", errRustFSReplayScope
	}
	read := func(ctx context.Context) (aws.Credentials, error) {
		current, err := c.get(ctx, "secret", namespace, secret.Name, false)
		if err != nil {
			return aws.Credentials{}, err
		}
		return rustFSReplayCredentials(current, run, secret)
	}
	credentials, err := read(ctx)
	if err != nil {
		return "", err
	}
	var witness string
	err = forwardRustFSVerifiedPod(ctx, pod, func(ctx context.Context, id benchmarkResource) error {
		_, err := c.readRustFSReplayApplication(ctx, run, id)
		return err
	}, func(ctx context.Context, address string) error {
		if err := verifyRustFSReadinessHTTP(ctx, address); err != nil {
			return err
		}
		var err error
		witness, err = sampleRustFSObjectStore(ctx, address, credentials)
		return err
	})
	if err != nil || !retentionDigest.MatchString(witness) {
		return "", errRustFSReplayScope
	}
	after, err := read(ctx)
	if err != nil || after != credentials {
		return "", errRustFSReplayScope
	}
	return witness, nil
}

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
)

const rustFSAteletSecret = "rustfs-credentials-2"

var errRustFSObjectStore = errors.New("RustFS authenticated object read is unverified")

func (c client) rustFSAteletCredentials(ctx context.Context) (aws.Credentials, error) {
	var zero aws.Credentials
	if c.context != "admin@prod" {
		return zero, errRustFSObjectStore
	}
	daemonSet, err := c.get(ctx, "daemonset", rustFSNamespace, "atelet", false)
	if err != nil || !rustFSAteletConfigured(daemonSet) {
		return zero, errRustFSObjectStore
	}
	secret, err := c.get(ctx, "secret", rustFSNamespace, rustFSAteletSecret, false)
	if err != nil || !recoveredNativeObject(secret, "v1", "Secret", rustFSNamespace) ||
		text(secret, "metadata", "name") != rustFSAteletSecret || text(secret, "type") != "Opaque" {
		return zero, errRustFSObjectStore
	}
	access, ok := rustFSSecretField(secret, "AWS_ACCESS_KEY_ID")
	key, keyOK := rustFSSecretField(secret, "AWS_SECRET_ACCESS_KEY")
	if !ok || !keyOK {
		return zero, errRustFSObjectStore
	}
	return aws.Credentials{AccessKeyID: access, SecretAccessKey: key, Source: "RustFS application credential"}, nil
}

func rustFSSecretField(secret object, key string) (string, bool) {
	encoded := text(secret, "data", key)
	if len(encoded) == 0 || len(encoded) > 1024 {
		return "", false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	value := string(raw)
	return value, err == nil && value != "" && !strings.ContainsAny(value, " \t\r\n\x00")
}

func rustFSAteletConfigured(ds object) bool {
	if !recoveredNativeObject(ds, "apps/v1", "DaemonSet", rustFSNamespace) || text(ds, "metadata", "name") != "atelet" {
		return false
	}
	containers, _ := value(ds, "spec", "template", "spec", "initContainers").([]any)
	for _, raw := range containers {
		container, _ := raw.(object)
		if text(container, "name") != "objectstore-plugin" {
			continue
		}
		return rustFSAteletObjectStoreEnv(container)
	}
	return false
}

func rustFSAteletObjectStoreEnv(container object) bool {
	expected := map[string]string{
		"ATE_STORAGE_BACKEND": "s3", "AWS_REGION": "us-east-1",
		"AWS_ENDPOINT_URL": "http://rustfs.ate-system.svc:9000", "AWS_S3_USE_PATH_STYLE": "true",
	}
	credentials := map[string]bool{"AWS_ACCESS_KEY_ID": false, "AWS_SECRET_ACCESS_KEY": false}
	env, _ := value(container, "env").([]any)
	for _, raw := range env {
		item, _ := raw.(object)
		name := text(item, "name")
		if want, found := expected[name]; found {
			if want == "" || text(item, "value") != want || value(item, "valueFrom") != nil {
				return false
			}
			expected[name] = ""
		}
		if seen, found := credentials[name]; found {
			if seen || value(item, "value") != nil ||
				text(item, "valueFrom", "secretKeyRef", "name") != rustFSAteletSecret ||
				text(item, "valueFrom", "secretKeyRef", "key") != name ||
				value(item, "valueFrom", "secretKeyRef", "optional") == true {
				return false
			}
			credentials[name] = true
		}
	}
	for _, missing := range expected {
		if missing != "" {
			return false
		}
	}
	return credentials["AWS_ACCESS_KEY_ID"] && credentials["AWS_SECRET_ACCESS_KEY"]
}

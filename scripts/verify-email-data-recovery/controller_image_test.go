package main

import (
	"strings"
	"testing"
)

func TestBackupControllerImageRefusesRegistryLookalikes(t *testing.T) {
	for _, image := range []string{
		"velero/velero:v1.18.5",
		"docker.io/velero/velero:v1.18.5",
		"docker.io/velero/velero:v1.18.5@sha256:" + strings.Repeat("a", 64),
	} {
		if !approvedBackupControllerImage(image) {
			t.Errorf("approved controller refused: %s", image)
		}
	}
	for _, image := range []string{
		"dockerXio/velero/velero:v1.18.5",
		"docker-io/velero/velero:v1.18.5",
		"evildocker.io/velero/velero:v1.18.5",
		"docker.io.example.test/velero/velero:v1.18.5",
		"docker.io/velero/velero:v1.18.50",
		"docker.io/velero/velero:v1.18.5@sha256:" + strings.Repeat("a", 63),
		"docker.io/velero/velero:v1.18.5\n",
	} {
		if approvedBackupControllerImage(image) {
			t.Errorf("unapproved controller accepted: %s", image)
		}
	}
}

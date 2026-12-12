package main

import (
	"encoding/json"
	"errors"

	"github.com/devantler-tech/platform/internal/strictjson"
)

var errIngressEvidence = errors.New("inconclusive ingress evidence")

type ingressCluster struct{ UID, Revision, Name string }

func bindIngressCluster(raw []byte) (ingressCluster, error) {
	fields := map[string][]string{"": {"apiVersion", "kind", "metadata", "data"}, "metadata": {"name", "namespace", "uid", "resourceVersion", "deletionTimestamp"}, "data": {"cluster-name", "enable-hubble"}}
	var object struct {
		APIVersion, Kind string
		Metadata         struct {
			Name, Namespace, UID, ResourceVersion string
			DeletionTimestamp                     *string
		}
		Data map[string]string
	}
	if len(raw) == 0 || len(raw) > maxAPIOutput || strictjson.Validate(raw, fields) != nil || json.Unmarshal(raw, &object) != nil || object.APIVersion != "v1" || object.Kind != "ConfigMap" || object.Metadata.Name != "cilium-config" || object.Metadata.Namespace != "kube-system" || !uuidPattern.MatchString(object.Metadata.UID) || object.Metadata.ResourceVersion == "" || object.Metadata.DeletionTimestamp != nil || object.Data["enable-hubble"] != "true" || !nodeName.MatchString(object.Data["cluster-name"]) {
		return ingressCluster{}, errIngressEvidence
	}
	return ingressCluster{UID: object.Metadata.UID, Revision: object.Metadata.ResourceVersion, Name: object.Data["cluster-name"]}, nil
}

func ingressDaemonUID(raw []byte) (string, error) {
	fields := map[string][]string{"": {"apiVersion", "kind", "metadata"}, "metadata": {"name", "namespace", "uid", "deletionTimestamp"}}
	if len(raw) == 0 || len(raw) > maxAPIOutput || strictjson.Validate(raw, fields) != nil {
		return "", errIngressEvidence
	}
	var object struct {
		APIVersion, Kind string
		Metadata         struct {
			Name, Namespace, UID string
			DeletionTimestamp    *string
		}
	}
	if json.Unmarshal(raw, &object) != nil || object.APIVersion != "apps/v1" || object.Kind != "DaemonSet" || object.Metadata.Name != "cilium" || object.Metadata.Namespace != "kube-system" || !uuidPattern.MatchString(object.Metadata.UID) || object.Metadata.DeletionTimestamp != nil {
		return "", errIngressEvidence
	}
	return object.Metadata.UID, nil
}

package main

import (
	"errors"
	"regexp"
	"time"
)

type object map[string]any

const (
	cnpgAPI       = "postgresql.cnpg.io/v1"
	archiveAPI    = "barmancloud.cnpg.io/v1"
	archivePlugin = "barman-cloud.cloudnative-pg.io"
	namespace     = "umami"
	clusterName   = "umami-db"
	archiveSecret = "umami-db-backup-r2"
	sessionKey    = "SESSION_TOKEN"
)

type identity struct {
	Name              string     `json:"name"`
	Namespace         string     `json:"namespace"`
	UID               string     `json:"uid"`
	CreationTimestamp time.Time  `json:"creationTimestamp"`
	DeletionTimestamp *time.Time `json:"deletionTimestamp"`
}

type plugin struct {
	Name          string            `json:"name"`
	IsWALArchiver bool              `json:"isWALArchiver"`
	Enabled       *bool             `json:"enabled"`
	Parameters    map[string]string `json:"parameters"`
}

type secretKey struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

type observation struct {
	Cluster struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Metadata   identity `json:"metadata"`
		Spec       struct {
			ImageName string `json:"imageName"`
			Storage   struct {
				Size         string `json:"size"`
				StorageClass string `json:"storageClass"`
			} `json:"storage"`
			Plugins []plugin `json:"plugins"`
		} `json:"spec"`
	} `json:"cluster"`
	Store struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Metadata   identity `json:"metadata"`
		Spec       struct {
			Configuration struct {
				DestinationPath string `json:"destinationPath"`
				EndpointURL     string `json:"endpointURL"`
				S3Credentials   struct {
					AccessKeyID     secretKey  `json:"accessKeyId"`
					SecretAccessKey secretKey  `json:"secretAccessKey"`
					Region          secretKey  `json:"region"`
					SessionToken    *secretKey `json:"sessionToken"`
				} `json:"s3Credentials"`
			} `json:"configuration"`
		} `json:"spec"`
	} `json:"store"`
}

type archive struct {
	name, endpoint, path, server, image, size, storageClass string
	clusterUID, storeUID                                    string
	useSessionToken                                         bool
}

var (
	r2Endpoint   = regexp.MustCompile(`^https://[a-f0-9]{32}\.r2\.cloudflarestorage\.com$`)
	r2Path       = regexp.MustCompile(`^s3://[a-z0-9][a-z0-9-]{1,61}[a-z0-9]/cnpg/umami-db$`)
	serverName   = regexp.MustCompile(`^umami-db(-dr-[1-9][0-9]{0,15}-[1-9][0-9]{0,5})?$`)
	walName      = regexp.MustCompile(`^[A-F0-9]{24}$`)
	pgImage      = regexp.MustCompile(`^ghcr\.io/cloudnative-pg/postgresql:18\.[0-9]+-system-trixie(@sha256:[a-f0-9]{64})?$`)
	capacity     = regexp.MustCompile(`^[1-9][0-9]{0,2}Gi$`)
	uid          = regexp.MustCompile(`^[a-f0-9]{8}-([a-f0-9]{4}-){3}[a-f0-9]{12}$`)
	runIdentity  = regexp.MustCompile(`^[1-9][0-9]{0,15}-[1-9][0-9]{0,5}$`)
	sidecarImage = regexp.MustCompile(`^ghcr\.io/cloudnative-pg/plugin-barman-cloud-sidecar:v[0-9]+\.[0-9]+\.[0-9]+@sha256:[a-f0-9]{64}$`)
)

func bindArchive(input observation, cutoff time.Time) (archive, error) {
	cluster, store := input.Cluster, input.Store
	validIdentity := func(id identity) bool {
		return id.Name == clusterName && id.Namespace == namespace && uid.MatchString(id.UID) &&
			id.DeletionTimestamp == nil && !id.CreationTimestamp.Before(cutoff)
	}
	if cluster.APIVersion != cnpgAPI || cluster.Kind != "Cluster" || store.APIVersion != archiveAPI || store.Kind != "ObjectStore" ||
		!validIdentity(cluster.Metadata) || !validIdentity(store.Metadata) || !pgImage.MatchString(cluster.Spec.ImageName) || !capacity.MatchString(cluster.Spec.Storage.Size) ||
		cluster.Spec.Storage.StorageClass != "longhorn-v2" || len(cluster.Spec.Plugins) != 1 {
		return archive{}, errors.New("recovery requires the fresh rebuild's Umami database and archive store")
	}
	writer := cluster.Spec.Plugins[0]
	server := writer.Parameters["serverName"]
	if server == "" {
		server = clusterName
	}
	conf := store.Spec.Configuration
	keys := conf.S3Credentials
	if writer.Name != archivePlugin || !writer.IsWALArchiver || writer.Enabled != nil && !*writer.Enabled || writer.Parameters["barmanObjectName"] != store.Metadata.Name ||
		!serverName.MatchString(server) || !r2Endpoint.MatchString(conf.EndpointURL) || !r2Path.MatchString(conf.DestinationPath) ||
		keys.AccessKeyID != (secretKey{archiveSecret, "ACCESS_KEY_ID"}) || keys.SecretAccessKey != (secretKey{archiveSecret, "SECRET_ACCESS_KEY"}) ||
		keys.Region != (secretKey{archiveSecret, "REGION"}) || keys.SessionToken != nil && *keys.SessionToken != (secretKey{archiveSecret, sessionKey}) {
		return archive{}, errors.New("cannot bind the reviewed Barman archive for Umami recovery")
	}
	return archive{
		name: store.Metadata.Name, endpoint: conf.EndpointURL, path: conf.DestinationPath, server: server,
		image: cluster.Spec.ImageName, size: cluster.Spec.Storage.Size, storageClass: cluster.Spec.Storage.StorageClass,
		clusterUID: cluster.Metadata.UID, storeUID: store.Metadata.UID, useSessionToken: keys.SessionToken != nil,
	}, nil
}

func recoveryMetadata(name, run string, source archive) object {
	return object{
		"name": name, "namespace": namespace,
		"labels": object{"platform.devantler.tech/umami-rebuild": run},
		"annotations": object{
			"platform.devantler.tech/rebuild-target-uid":  source.clusterUID,
			"platform.devantler.tech/rebuild-archive-uid": source.storeUID,
		},
	}
}

func catalogueJob(run, image string, source archive) (object, error) {
	if !runIdentity.MatchString(run) || !sidecarImage.MatchString(image) {
		return nil, errors.New("archive catalogue requires a rebuild run and the pinned Barman image")
	}
	secret := func(env, key string) object {
		return object{"name": env, "valueFrom": object{"secretKeyRef": secretKey{archiveSecret, key}}}
	}
	credentials := []object{secret("AWS_ACCESS_KEY_ID", "ACCESS_KEY_ID"), secret("AWS_SECRET_ACCESS_KEY", "SECRET_ACCESS_KEY"), secret("AWS_DEFAULT_REGION", "REGION")}
	if source.useSessionToken {
		credentials = append(credentials, secret("AWS_SESSION_TOKEN", sessionKey))
	}
	return object{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": recoveryMetadata("umami-catalogue-"+run, run, source),
		"spec": object{
			"activeDeadlineSeconds": 180, "backoffLimit": 0,
			"template": object{"spec": object{
				"restartPolicy": "Never", "automountServiceAccountToken": false,
				"securityContext": object{"runAsNonRoot": true, "runAsUser": 26, "runAsGroup": 26, "seccompProfile": object{"type": "RuntimeDefault"}},
				"containers": []object{{
					"name": "catalogue", "image": image,
					"command":         []string{"barman-cloud-backup-list"},
					"args":            []string{"--format", "json", "--endpoint-url", source.endpoint, source.path, source.server},
					"env":             credentials,
					"securityContext": object{"runAsNonRoot": true, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": object{"drop": []string{"ALL"}}},
					"resources":       object{"requests": object{"cpu": "25m", "memory": "128Mi"}, "limits": object{"memory": "512Mi"}},
				}},
			}},
		},
	}, nil
}

func recoveredCluster(run, backup string, cutoff time.Time, source archive) (object, error) {
	parsed, err := time.Parse(backupIDLayout, backup)
	if !runIdentity.MatchString(run) || err != nil || parsed.Format(backupIDLayout) != backup || !parsed.Before(cutoff) {
		return nil, errors.New("recovery requires an exact backup from before the rebuild")
	}
	return object{
		"apiVersion": cnpgAPI, "kind": "Cluster",
		"metadata": recoveryMetadata("umami-recovered-"+run, run, source),
		"spec": object{
			"instances": 1, "imageName": source.image, "enablePDB": false, "enableSuperuserAccess": false,
			"storage": object{"size": source.size, "storageClass": source.storageClass},
			"plugins": []object{{"name": archivePlugin, "enabled": false, "isWALArchiver": false}},
			"bootstrap": object{"recovery": object{
				"source": "retained-umami", "database": "umami", "owner": "umami", "recoveryTarget": object{"backupID": backup},
			}},
			"externalClusters": []object{{"name": "retained-umami", "plugin": object{
				"name": archivePlugin, "enabled": true, "parameters": object{"barmanObjectName": source.name, "serverName": source.server},
			}}},
		},
	}, nil
}

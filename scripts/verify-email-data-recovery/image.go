package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const recoveryBaseImage = "ghcr.io/stalwartlabs/stalwart:v0.16.27@sha256:c429b311c93db5606598abc1c68225a85a6953183848ae01bee9c6a98885836c"
const recoveryRuntimeRepository = "ghcr.io/devantler-tech/platform-private-mail-bootstrap"

// The 1.x server has its own image repository, which the declaration selects by a
// new name. Its base is the one its publisher builds from.
const (
	recoveryV1Repository = recoveryRuntimeRepository + "-candidate"
	recoveryV1Server     = "v1.2.1@sha256:ed3153af935f0125ed0424b2a6d7d5891915a9249189dda76860a27f906b64ea"
)

// storeV1 says that an accepted image reads a store of 1.x.
func storeV1(image string) bool { return strings.HasPrefix(image, recoveryV1Repository+"@") }

// The deployed bootstrap digest has one reviewed declarative owner. Its
// underlying server binary must still match the datastore format proved here.
func declaredRecoveryImage(declaration, dockerfile, publisher io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(declaration, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return "", errors.New("image-declaration")
	}
	var config struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Images     []struct {
			Name    string `yaml:"name"`
			Digest  string `yaml:"digest"`
			NewName string `yaml:"newName"`
			NewTag  string `yaml:"newTag"`
		} `yaml:"images"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if decoder.Decode(&config) != nil || config.APIVersion != "kustomize.config.k8s.io/v1beta1" || config.Kind != "Kustomization" {
		return "", errors.New("image-declaration")
	}
	var trailing yaml.Node
	if !errors.Is(decoder.Decode(&trailing), io.EOF) {
		return "", errors.New("image-declaration-count")
	}
	image := ""
	for _, entry := range config.Images {
		if entry.Name != recoveryRuntimeRepository {
			continue
		}
		repository := entry.Name
		if entry.NewName == recoveryV1Repository {
			repository = entry.NewName
		}
		if image != "" || (entry.NewName != "" && entry.NewName != repository) || entry.NewTag != "" || !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(entry.Digest) {
			return "", errors.New("image-pin")
		}
		image = repository + "@" + entry.Digest
	}
	if image == "" {
		return "", errors.New("image-missing")
	}
	if storeV1(image) {
		return image, publishedV1Server(publisher)
	}
	data, err = io.ReadAll(io.LimitReader(dockerfile, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return "", errors.New("binary-base")
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	lastBase := ""
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) > 0 && strings.EqualFold(fields[0], "FROM") {
			if len(fields) != 2 && (len(fields) != 4 || !strings.EqualFold(fields[2], "AS")) {
				return "", errors.New("binary-base")
			}
			lastBase = fields[1]
		}
	}
	if scanner.Err() != nil || lastBase != recoveryBaseImage {
		return "", errors.New("binary-compatibility")
	}
	return image, nil
}

// publishedV1Server requires that the publisher builds the 1.x image, in both of its
// jobs, from the server whose store format is proved here.
func publishedV1Server(publisher io.Reader) error {
	data, err := io.ReadAll(io.LimitReader(publisher, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return errors.New("binary-base")
	}
	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []struct{ Server, Image string }
				}
			}
		}
	}
	if yaml.Unmarshal(data, &workflow) != nil {
		return errors.New("binary-base")
	}
	for _, job := range []string{"verify", "publish"} {
		found := 0
		for _, profile := range workflow.Jobs[job].Strategy.Matrix.Include {
			if profile.Image != recoveryV1Repository {
				continue
			}
			if found++; profile.Server != recoveryV1Server {
				return errors.New("binary-compatibility")
			}
		}
		if found != 1 {
			return errors.New("binary-compatibility")
		}
	}
	return nil
}

func openPublisher() (*os.File, error) {
	publisher, err := os.Open(".github/workflows/publish-private-mail-bootstrap.yaml")
	if err != nil {
		return nil, errors.New("binary-base")
	}
	return publisher, nil
}

func loadRecoveryImage() (string, error) {
	declaration, err := os.Open("k8s/bases/apps/private-mail-administration/kustomization.yaml")
	if err != nil {
		return "", errors.New("image-declaration")
	}
	defer func() { _ = declaration.Close() }()
	dockerfile, err := os.Open("scripts/private-mail-config/Dockerfile")
	if err != nil {
		return "", errors.New("binary-base")
	}
	defer func() { _ = dockerfile.Close() }()
	publisher, err := openPublisher()
	if err != nil {
		return "", err
	}
	defer func() { _ = publisher.Close() }()
	return declaredRecoveryImage(declaration, dockerfile, publisher)
}

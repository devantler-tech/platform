// Package recipient binds production encryption to the reviewed SOPS recipient.
package recipient

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

// ProductionResource is covered by the production SOPS creation rule.
const ProductionResource = "k8s/clusters/prod/bootstrap/secret-variables-gateway-receiver.enc.yaml"

// Keep the identity pin independent of the policy that supplies the public key.
const productionSHA256 = "baeecf4aa54d64335b5e62e4e98c145e911aaddef23e477e1aef5048145e4906"

// MatchesProduction reports whether candidate is the approved production recipient.
func MatchesProduction(candidate string) bool {
	digest := sha256.Sum256([]byte(candidate))
	return hex.EncodeToString(digest[:]) == productionSHA256
}

// ReadProduction returns the pinned recipient from the effective SOPS rule for resource.
func ReadProduction(configPath, resource string) (string, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return "", errors.New("cannot read SOPS creation rules")
	}

	var config struct {
		Rules []struct {
			PathRegex string `yaml:"path_regex"`
			Age       string `yaml:"age"`
		} `yaml:"creation_rules"`
	}
	if err := yaml.Unmarshal(raw, &config); err != nil {
		return "", errors.New("cannot parse SOPS creation rules")
	}

	for _, rule := range config.Rules {
		matches, err := regexp.MatchString(rule.PathRegex, resource)
		if err != nil {
			return "", errors.New("invalid SOPS path expression")
		}
		if matches {
			if !MatchesProduction(rule.Age) {
				return "", errors.New("SOPS rule does not name the approved production recipient")
			}
			return rule.Age, nil
		}
	}
	return "", errors.New("no SOPS creation rule for the production resource")
}

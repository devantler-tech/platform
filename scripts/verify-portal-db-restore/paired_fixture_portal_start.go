package main

import (
	"crypto/x509"
	"encoding/base64"
	"net/url"
	"regexp"
	"strings"
)

const (
	fixturePortalRuntime             = "portal-app-restore"
	fixturePortalPort                = 8080
	fixturePortalSettingsSecret      = "paired-fixture-portal-settings"
	fixturePortalSettingsDirectory   = "/run/fixture-portal-settings"
	fixturePortalOIDCDirectory       = "/run/fixture-portal-oidc"
	fixturePortalDatabaseCADirectory = "/run/fixture-portal-db"
	fixturePortalDatabaseHost        = "portal-restore-rw"
)

var (
	fixturePortalDatabaseCA = regexp.MustCompile(`^portal-restore-[a-z0-9](?:[a-z0-9-]{0,40}[a-z0-9])?$`)
	fixturePortalPassword   = regexp.MustCompile(`^[A-Z2-7]{26,64}$`)
	fixturePortalWorkload   = pairedFixtureWorkload{fixturePortalRuntime, "fixture-portal", "portal", "portal"}
)

type pairedFixturePortalInput struct {
	Import pairedFixtureImportReceipt `json:"import"`
	Broker pairedFixtureBrokerStart   `json:"broker"`
}

type pairedFixturePortalStart struct {
	Binding    pairedRestoreBinding  `json:"binding"`
	Deployment pairedRestoreRevision `json:"deployment"`
	Service    pairedRestoreService  `json:"service"`
	PodUID     string                `json:"podUid"`
}

func (k client) startPairedFixturePortal(run string, input pairedFixturePortalInput) (pairedFixturePortalStart, error) {
	binding := input.Import.Binding
	image := input.Import.Source.Image
	if !digits.MatchString(run) || run != binding.Run || input.Import.Source.Run != run ||
		!input.Import.Imported || input.Broker.Binding != binding || !pairedReplayImage.MatchString(image) ||
		!k.matchesPairedRestoreBinding(binding) || !k.matchesFixturePortalBroker(input.Broker) {
		return pairedFixturePortalStart{}, refusal{"fixture-portal-binding"}
	}
	namespace := pairedRestoreNamespace + run
	pods, err := k.fixtureWorkloadPods(run, namespace, fixturePortalWorkload.component)
	if err != nil || len(pods) != 0 {
		return pairedFixturePortalStart{}, refusal{"fixture-portal-existing"}
	}
	caSecret, runtime, err := k.fixturePortalDatabaseInputs(binding)
	if err != nil {
		return pairedFixturePortalStart{}, err
	}
	settings := fixturePortalSettings(binding, runtime)
	if settings == nil || !k.matchesPairedRestoreBinding(binding) {
		return pairedFixturePortalStart{}, refusal{"fixture-portal-settings"}
	}
	settingsUID, err := k.installHeldFixtureSecret(binding, fixturePortalWorkload, settings)
	if err != nil {
		return pairedFixturePortalStart{}, err
	}
	if !k.matchesPairedRestoreBinding(binding) {
		return pairedFixturePortalStart{}, refusal{"fixture-portal-route-hold"}
	}
	service, err := k.create(pairedFixturePortalService(run, namespace))
	if err != nil || !matchesFixturePortalService(service, binding) {
		return pairedFixturePortalStart{}, refusal{"fixture-portal-service"}
	}
	serviceRef := pairedServiceRef(service)
	policies := pairedFixturePortalPolicies(run, namespace)
	var policyUIDs [3]string
	for index, policy := range policies {
		if !k.matchesPairedRestoreBinding(binding) {
			return pairedFixturePortalStart{}, refusal{"fixture-portal-policy-hold"}
		}
		policyUIDs[index], err = k.installHeldFixturePolicy(binding, fixturePortalWorkload, policy)
		if err != nil {
			return pairedFixturePortalStart{}, err
		}
	}
	readyInputs := func() bool {
		liveCA, liveRuntime, err := k.fixturePortalDatabaseInputs(binding)
		if err != nil || liveCA != caSecret || str(liveRuntime, "metadata", "uid") != str(runtime, "metadata", "uid") {
			return false
		}
		live, err := k.get(namespace, "services", fixturePortalRuntime)
		if err != nil || !matchesFixturePortalService(live, binding) || serviceRef != pairedServiceRef(live) ||
			!k.matchHeldFixtureSecret(binding, settings, settingsUID) || !k.matchesFixturePortalBroker(input.Broker) {
			return false
		}
		for index, policy := range policies {
			if !k.matchHeldFixturePolicy(binding, policy, policyUIDs[index]) {
				return false
			}
		}
		return k.matchesPairedRestoreBinding(binding)
	}
	if !readyInputs() {
		return pairedFixturePortalStart{}, refusal{"fixture-portal-before-start"}
	}
	expected := fixturePortalDeployment(run, namespace, image, caSecret)
	deployment, err := k.create(expected)
	revision := pairedRestoreRevision{UID: str(deployment, "metadata", "uid"), Generation: 1}
	if err != nil || !pairedFixtureDeploymentMatches(deployment, expected, binding, revision) {
		return pairedFixturePortalStart{}, refusal{"fixture-portal-deployment"}
	}
	if err := k.waitForHeldFixtureDeployment(binding, fixturePortalWorkload, revision, deployment["spec"]); err != nil {
		return pairedFixturePortalStart{}, err
	}
	spec, _ := value(deployment, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, fixturePortalWorkload, revision, spec)
	if err != nil || !readyInputs() || !distinctPairedResourceUIDs(binding.NamespaceUID, input.Broker.Service.UID,
		input.Broker.Deployment.UID, input.Broker.PodUID, input.Broker.PortalSecretUID, settingsUID, serviceRef.UID, revision.UID, podUID) {
		return pairedFixturePortalStart{}, refusal{"fixture-portal-ready-binding"}
	}
	return pairedFixturePortalStart{Binding: binding, Deployment: revision, Service: serviceRef, PodUID: podUID}, nil
}

func (k client) matchesFixturePortalBroker(broker pairedFixtureBrokerStart) bool {
	return k.checkFixturePortalBroker(broker) == nil
}

func (k client) checkFixturePortalBroker(broker pairedFixtureBrokerStart) error {
	binding := broker.Binding
	namespace := pairedRestoreNamespace + binding.Run
	live, err := k.get(namespace, "deployments.apps", pairedFixtureDexServiceName)
	if err != nil || broker.Deployment.Generation != 1 ||
		!pairedFixtureDeploymentMatches(live, pairedFixtureBrokerDeployment(binding.Run, namespace), binding, broker.Deployment) ||
		!fixtureDeploymentAvailable(live, broker.Deployment) {
		return refuseObject("fixture-broker-deployment", err)
	}
	if err := k.checkHeldBrokerService(binding, broker.Service); err != nil {
		return err
	}
	spec, _ := value(live, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, pairedBrokerWorkload, broker.Deployment, spec)
	if err != nil {
		return err
	}
	if podUID != broker.PodUID {
		return refusal{"fixture-broker-pod-changed"}
	}
	secret, err := k.get(namespace, "secrets", pairedFixturePortalOIDCSecret)
	if err != nil {
		return refuseObject("fixture-broker-portal-secret", err)
	}
	trust, client := decodedFixtureSecret(secret, "ca.crt"), decodedFixtureSecret(secret, "client-secret")
	decodedClient, clientErr := base64.RawURLEncoding.DecodeString(client)
	if clientErr != nil || len(decodedClient) != 32 || !x509.NewCertPool().AppendCertsFromPEM([]byte(trust)) ||
		!matchesFixtureSecret(pairedFixtureSecret(binding, namespace, pairedFixturePortalOIDCSecret, "Opaque",
			map[string]string{"ca.crt": trust, "client-secret": client}), secret, binding, namespace, broker.PortalSecretUID) {
		return refusal{"fixture-broker-portal-secret"}
	}
	return nil
}

func (k client) fixturePortalDatabaseInputs(binding pairedRestoreBinding) (string, object, error) {
	namespace := pairedRestoreNamespace + binding.Run
	caSecret, err := k.fixturePortalDatabaseCAName(binding)
	if err != nil {
		return "", nil, err
	}
	runtime, err := k.get(namespace, "secrets", pairedFixtureRuntimeSecret)
	if err != nil {
		return "", nil, refusal{"fixture-portal-database-secret"}
	}
	return caSecret, runtime, nil
}

func (k client) fixturePortalDatabaseCAName(binding pairedRestoreBinding) (string, error) {
	namespace := pairedRestoreNamespace + binding.Run
	cluster, err := k.pairedRestoreCluster(binding.Run, namespace, "portal-restore", binding.Portal)
	caSecret := str(cluster, "status", "certificates", "serverCASecret")
	names, _ := value(cluster, "status", "certificates", "serverAltDNSNames").([]any)
	roles, _ := value(cluster, "spec", "managed", "roles").([]any)
	if err != nil || !fixturePortalDatabaseCA.MatchString(caSecret) ||
		!pairedFixtureDatabaseNameVerified(names, fixturePortalDatabaseHost) || !matchesFixturePortalRuntimeRole(roles) {
		return "", refusal{"fixture-portal-database"}
	}
	return caSecret, nil
}

func decodedFixtureSecret(secret object, key string) string {
	data, _ := base64.StdEncoding.DecodeString(str(secret, "data", key))
	return string(data)
}

func fixturePortalRuntimePassword(binding pairedRestoreBinding, runtime object) string {
	namespace := pairedRestoreNamespace + binding.Run
	role, password := decodedFixtureSecret(runtime, "username"), decodedFixtureSecret(runtime, "password")
	asserted := pairedFixtureSecret(binding, namespace, pairedFixtureRuntimeSecret,
		"kubernetes.io/basic-auth", map[string]string{"username": role, "password": password})
	if role != "portal_runtime" || !fixturePortalPassword.MatchString(password) ||
		str(runtime, "metadata", "labels", "cnpg.io/reload") != "true" ||
		!matchesFixtureSecret(asserted, runtime, binding, namespace, str(runtime, "metadata", "uid")) {
		return ""
	}
	return password
}

func fixturePortalSettings(binding pairedRestoreBinding, runtime object) object {
	namespace := pairedRestoreNamespace + binding.Run
	password := fixturePortalRuntimePassword(binding, runtime)
	if password == "" {
		return nil
	}
	connection := url.URL{
		Scheme: "postgresql", Host: fixturePortalDatabaseHost + ":5432", Path: "/portal",
		User:     url.UserPassword("portal_runtime", password),
		RawQuery: url.Values{"sslmode": {"verify-full"}, "sslrootcert": {fixturePortalDatabaseCADirectory + "/ca.crt"}}.Encode(),
	}
	settings := strings.Join([]string{
		"PORTAL_DATABASE_URL=" + connection.String(),
		"PORTAL_OIDC_ISSUER=https://" + pairedFixtureHost(pairedFixtureDexServiceName, binding.Run),
		"PORTAL_OIDC_CLIENT_ID=" + pairedFixturePortalClientID,
		"PORTAL_CALLBACK_URL=https://" + pairedFixtureHost(pairedFixturePortalAppName, binding.Run) + "/callback",
		"PORTAL_CLIENT_SECRET_PROJECTION_FILE=" + fixturePortalOIDCDirectory + "/client-secret",
		"PORTAL_IDENTITY_PROFILE=production",
		`PORTAL_IDENTITY_FLAG={"defaultVariant":"on","variants":[{"name":"on","value":true}]}`,
		"",
	}, "\n")
	return pairedFixtureSecret(binding, namespace, fixturePortalSettingsSecret, "Opaque", map[string]string{
		"disclosure": "Example & Partners Road 1\n1234 Exampletown", "settings": settings,
	})
}

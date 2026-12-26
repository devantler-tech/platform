package main

import "context"

var platformStorageProviders = []string{
	"devantler-tech-provider-anthropic",
	"devantler-tech-provider-cloudflare",
	"devantler-tech-provider-healthchecks",
	"devantler-tech-provider-kagent",
	"devantler-tech-provider-stalwart",
	"devantler-tech-provider-umami",
	"loafoe-provider-zitadel",
	"provider-aws-iam",
	"provider-upjet-github",
	"provider-upjet-unifi",
	"upbound-provider-aws-sesv2",
	"upbound-provider-family-aws",
	"upbound-provider-vault",
}

var platformStorageDatabases = []cnpgSource{
	{Namespace: "business-site", Name: "business-site-portal-db"},
	{Namespace: "observability", Name: "coroot-db"},
	{Namespace: "customer-identity", Name: "customer-identity-db"},
	{Namespace: "kagent", Name: "kagent-db"},
	{Namespace: "business-site-dev", Name: "portal-preview-db"},
	{Namespace: "ate-system", Name: "substrate-db"},
	{Namespace: "testkube", Name: "testkube-db"},
	{Namespace: "umami", Name: "umami-db"},
	{Namespace: "wedding-app", Name: "wedding-db"},
}

// Keep storage operations independent of unrelated GitHub credential rollouts.
// Check the same native resources and predicates as the platform health alert.
func (c client) platformStorageHealthy(ctx context.Context) bool {
	for _, name := range platformStorageProviders {
		provider, err := c.get(ctx, "providers.pkg.crossplane.io", "", name, false)
		if err != nil || !recoveredNativeObject(provider, "pkg.crossplane.io/v1", "Provider", "") ||
			text(provider, "metadata", "name") != name || !conditionsTrue(valueObject(provider, "status"), "Healthy") {
			return false
		}
	}
	for _, database := range platformStorageDatabases {
		cluster, err := c.get(ctx, "clusters.postgresql.cnpg.io", database.Namespace, database.Name, false)
		if err != nil || !recoveredNativeObject(cluster, "postgresql.cnpg.io/v1", "Cluster", database.Namespace) ||
			text(cluster, "metadata", "name") != database.Name || !platformStorageDatabaseHealthy(cluster) {
			return false
		}
	}
	return true
}

func platformStorageDatabaseHealthy(cluster object) bool {
	desired, desiredKnown := nativeObservationUint(value(cluster, "spec", "instances"))
	ready, readyKnown := nativeObservationUint(value(cluster, "status", "readyInstances"))
	if !desiredKnown || !readyKnown || desired == 0 || ready < desired || !cnpgCondition(cluster, "Ready") {
		return false
	}
	archiveConfigured := value(cluster, "spec", "backup", "barmanObjectStore") != nil
	plugins, _ := value(cluster, "spec", "plugins").([]any)
	for _, plugin := range plugins {
		config, _ := plugin.(object)
		if value(config, "enabled") == false {
			continue
		}
		archiveConfigured = archiveConfigured || value(config, "isWALArchiver") == true
	}
	return !archiveConfigured || cnpgCondition(cluster, "ContinuousArchiving")
}

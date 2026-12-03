package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
)

const pairedFixtureArchiveDirectory = "paired-fixture-archives"

type pairedFixtureSourceReceipt struct {
	Run            string `json:"run"`
	SourceRevision string `json:"sourceRevision"`
	Image          string `json:"image"`
	PortalSHA256   string `json:"portalSha256"`
	IdentitySHA256 string `json:"identitySha256"`
}

func readPairedFixtureStage(directory, run, source, version string) (pairedFixtureSourceReceipt, error) {
	if !filepath.IsAbs(directory) || !digits.MatchString(run) ||
		!pairedReleaseVersion.MatchString(version) || !commit.MatchString(source) {
		return pairedFixtureSourceReceipt{}, errRefused
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return pairedFixtureSourceReceipt{}, errRefused
	}
	defer func() { _ = root.Close() }()
	published, err := pairedFixtureSeedFile(root, "paired-publication.json")
	var publication pairedPublication
	if err != nil || !readPairedRestoreInput(strings.NewReader(published), &publication) ||
		!matchesFixtureRelease(publication, source, version) {
		return pairedFixtureSourceReceipt{}, refusal{"fixture-publication-receipt"}
	}
	data, err := pairedFixtureSeedFile(root, filepath.Join(pairedFixtureArchiveDirectory, "receipt.json"))
	var receipt pairedFixtureSourceReceipt
	if err != nil || !readPairedRestoreInput(strings.NewReader(data), &receipt) ||
		receipt.Run != run || receipt.SourceRevision != publication.SourceRevision || receipt.Image != publication.Image ||
		!pairedReplaySHA256.MatchString(receipt.PortalSHA256) || !pairedReplaySHA256.MatchString(receipt.IdentitySHA256) ||
		receipt.PortalSHA256 == receipt.IdentitySHA256 {
		return pairedFixtureSourceReceipt{}, refusal{"fixture-archive-receipt"}
	}
	return receipt, nil
}

func matchesFixtureRelease(paired pairedPublication, source, version string) bool {
	repository := "ghcr.io/" + pairedPublisherRepo
	image, imageOK := strings.CutPrefix(paired.Image, repository+"@")
	manifests, manifestsOK := strings.CutPrefix(paired.Manifests, repository+"/manifests@")
	signer := "https://github.com/" + pairedPublisherRepo + "/" + pairedPublishPath + "@refs/tags/v" + version
	return paired.SourceRevision == source && paired.Version == version && paired.Publisher == signer &&
		digits.MatchString(paired.CIRunID) && digits.MatchString(paired.PublicationRunID) &&
		imageOK && manifestsOK && pairedOCIDigest.MatchString(image) && pairedOCIDigest.MatchString(manifests)
}

func (k client) stagePairedFixtureImport(run, directory string, authority pairedRestoreAuthority, receipt pairedFixtureSourceReceipt) (pairedRestoreBinding, error) {
	if receipt.Run != run {
		return pairedRestoreBinding{}, errRefused
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return pairedRestoreBinding{}, errRefused
	}
	defer func() { _ = root.Close() }()
	if err := verifyPairedFixtureIdentityMaterial(root, run); err != nil {
		return pairedRestoreBinding{}, err
	}
	users, err := pairedFixtureSeedFile(root, "users.json")
	if err != nil {
		return pairedRestoreBinding{}, refusal{"fixture-user-authority"}
	}
	plan, err := planPairedFixturePortal(run, strings.NewReader(users))
	if err != nil {
		return pairedRestoreBinding{}, refusal{"fixture-user-authority"}
	}
	binding, err := k.reservePairedFixtureIdentityRoute(run, authority)
	if err != nil {
		return pairedRestoreBinding{}, refusal{"fixture-held-route"}
	}
	input := pairedFixtureImport{Binding: binding, PortalSHA256: receipt.PortalSHA256, IdentitySHA256: receipt.IdentitySHA256}
	if err := k.importPairedFixture(run, directory, input); err != nil {
		return pairedRestoreBinding{}, refusal{"fixture-archive-import"}
	}
	if !k.verifyRestoredPairedPortal(binding, plan.VerifySQL) {
		return pairedRestoreBinding{}, refusal{"fixture-portal-readback"}
	}
	return binding, nil
}

func (k client) verifyRestoredPairedPortal(binding pairedRestoreBinding, sql string) bool {
	ns := pairedRestoreNamespace + binding.Run
	dest := pairedFixtureDestination{cluster: "portal-restore", database: databaseName, revision: binding.Portal}
	if !strings.HasPrefix(sql, "BEGIN READ ONLY;\n") || !k.matchesPairedRestoreBinding(binding) ||
		!k.fixtureIdentityAbsent(binding.Run, ns) {
		return false
	}
	before, err := k.pairedFixturePrimary(binding.Run, ns, dest)
	if err != nil {
		return false
	}
	verify := strings.Replace(sql, "BEGIN READ ONLY;", "BEGIN READ ONLY;\nSET LOCAL ROLE portal_runtime;", 1)
	output, err := k.call(ns, []byte(verify), "exec", before.name, "--stdin", "--container=postgres", "--",
		"psql", "--username=postgres", "--dbname="+dest.database, "--no-password", "--no-psqlrc",
		"--set=ON_ERROR_STOP=1", "--tuples-only", "--no-align", "--quiet", "--file=-")
	if err != nil || !bytes.Equal(output, []byte("t\n")) {
		return false
	}
	after, err := k.pairedFixturePrimary(binding.Run, ns, dest)
	return err == nil && before == after && k.matchesPairedRestoreBinding(binding) && k.fixtureIdentityAbsent(binding.Run, ns)
}

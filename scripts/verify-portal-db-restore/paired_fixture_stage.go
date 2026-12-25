package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const pairedFixtureArchiveDirectory = "paired-fixture-archives"

type pairedFixtureSourceReceipt struct {
	Run             string `json:"run"`
	SourceRevision  string `json:"sourceRevision"`
	Image           string `json:"image"`
	PortalSHA256    string `json:"portalSha256"`
	IdentitySHA256  string `json:"identitySha256"`
	DexClientSHA256 string `json:"dexClientSha256"`
	GuardSHA256     string `json:"guardSha256"`
	UsersSHA256     string `json:"usersSha256"`
}

type pairedFixtureImportReceipt struct {
	Imported               bool                       `json:"pairedFixtureImported"`
	Binding                pairedRestoreBinding       `json:"binding"`
	Source                 pairedFixtureSourceReceipt `json:"source"`
	IdentityMaterialSHA256 string                     `json:"identityMaterialSha256"`
	Guard                  pairedFixtureGuardRoute    `json:"guard"`
}

func openBoundPairedFixtureArchives(run string, imported pairedFixtureImportReceipt) (*os.Root, error) {
	if !imported.Imported || imported.Binding.Run != run || imported.Binding.NamespaceUID != os.Getenv("PORTAL_PAIRED_NAMESPACE_UID") {
		return nil, errRefused
	}
	directory := os.Getenv("RUNNER_TEMP")
	receipt, err := readPairedFixtureStage(directory, run, os.Getenv("PORTAL_PAIRED_RELEASE_SOURCE"), os.Getenv("PORTAL_PAIRED_RELEASE_VERSION"))
	if err != nil || imported.Source != receipt {
		return nil, errRefused
	}
	return os.OpenRoot(filepath.Join(directory, pairedFixtureArchiveDirectory))
}

func openBoundPairedFixtureReplayRoots(run string, imported pairedFixtureImportReceipt) (*os.Root, *os.Root, error) {
	archives, err := openBoundPairedFixtureArchives(run, imported)
	if err != nil {
		return nil, nil, refusal{"fixture-replay-source"}
	}
	runner, err := os.OpenRoot(os.Getenv("RUNNER_TEMP"))
	if err != nil {
		_ = archives.Close()
		return nil, nil, refusal{"fixture-replay-journal-root"}
	}
	return archives, runner, nil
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
		receipt.PortalSHA256 == receipt.IdentitySHA256 || !pairedReplaySHA256.MatchString(receipt.DexClientSHA256) ||
		!pairedReplaySHA256.MatchString(receipt.GuardSHA256) || !pairedReplaySHA256.MatchString(receipt.UsersSHA256) {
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

func (k client) stagePairedFixtureImport(run, directory string, authority pairedRestoreAuthority, receipt pairedFixtureSourceReceipt) (pairedFixtureImportReceipt, error) {
	if receipt.Run != run {
		return pairedFixtureImportReceipt{}, errRefused
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return pairedFixtureImportReceipt{}, errRefused
	}
	defer func() { _ = root.Close() }()
	material, err := readPairedFixtureIdentityMaterial(root, run)
	if err != nil {
		return pairedFixtureImportReceipt{}, err
	}
	if _, err := readPairedFixtureDexCredential(root, run, receipt.DexClientSHA256); err != nil {
		return pairedFixtureImportReceipt{}, err
	}
	users, err := readPairedFixtureArchiveUsers(root, receipt)
	if err != nil {
		return pairedFixtureImportReceipt{}, err
	}
	if _, err := readPairedFixtureGuard(root, users, receipt.GuardSHA256); err != nil {
		return pairedFixtureImportReceipt{}, err
	}
	binding, err := k.reservePairedFixtureIdentityRoute(run, authority)
	if err != nil {
		return pairedFixtureImportReceipt{}, refusal{"fixture-held-route"}
	}
	guard, err := k.reserveFixtureGuardRoute(binding)
	if err != nil {
		return pairedFixtureImportReceipt{}, err
	}
	input := pairedFixtureImport{Binding: binding, PortalSHA256: receipt.PortalSHA256, IdentitySHA256: receipt.IdentitySHA256}
	if err := k.importPairedFixture(run, directory, input); err != nil {
		var named refusal
		if errors.As(err, &named) {
			return pairedFixtureImportReceipt{}, named
		}
		return pairedFixtureImportReceipt{}, refusal{"fixture-archive-import"}
	}
	if !k.verifyRestoredPairedPortal(binding, pairedFixturePortalPlanForUsers(users).VerifySQL) {
		return pairedFixtureImportReceipt{}, refusal{"fixture-portal-readback"}
	}
	if !k.matchesFixtureGuardRoute(binding, guard) {
		return pairedFixtureImportReceipt{}, refusal{"fixture-guard-after-import"}
	}
	return pairedFixtureImportReceipt{Imported: true, Binding: binding, Source: receipt, IdentityMaterialSHA256: material.digest(), Guard: guard}, nil
}

func (k client) verifyRestoredPairedPortal(binding pairedRestoreBinding, sql string) bool {
	ns := pairedRestoreNamespace + binding.Run
	return k.fixtureIdentityAbsent(binding.Run, ns) && k.readPairedFixturePortal(binding, sql) && k.fixtureIdentityAbsent(binding.Run, ns)
}

func (k client) readPairedFixturePortal(binding pairedRestoreBinding, sql string) bool {
	ns := pairedRestoreNamespace + binding.Run
	dest := pairedFixtureDestination{cluster: "portal-restore", database: databaseName, revision: binding.Portal}
	if !strings.HasPrefix(sql, "BEGIN READ ONLY;\n") || !k.matchesPairedRestoreBinding(binding) {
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
	return err == nil && before == after && k.matchesPairedRestoreBinding(binding)
}

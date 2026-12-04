package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"unicode"
)

const (
	fixtureReplayJournalFile = "paired-fixture-journal.json"
	// This subject supplies the required reserved-operator input. The fixture
	// has no platform connector, so the sentinel cannot sign in.
	fixtureReplayReservedOperator = "ChBmaXh0dXJlLW9wZXJhdG9yEghwbGF0Zm9ybQ"
)

var fixtureJournalBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

type fixtureReplayJournal struct {
	Account     string `json:"account"`
	Bucket      string `json:"bucket"`
	Namespace   string `json:"namespace"`
	Access      string `json:"accessKeyId"`
	Secret      string `json:"secretAccessKey"`
	IndexKey    string `json:"indexKey"`
	EnvelopeKey string `json:"envelopeKey"`
}

type pairedFixtureReplayPrepareInput struct {
	Import       pairedFixtureImportReceipt `json:"import"`
	Identity     pairedFixtureIdentityStart `json:"identity"`
	Guard        pairedFixtureGuardStart    `json:"guard"`
	JournalScope string                     `json:"journalScopeSha256"`
}

// Keep these file references compatible with the released portal's one-shot
// replay command. No credential appears in this command's result.
type pairedFixtureReplayProjection struct {
	Hold         pairedRestoreBinding `json:"hold"`
	Issuer       string               `json:"issuer"`
	Organization string               `json:"organization"`
	Operators    []string             `json:"operators"`
	DatabaseFile string               `json:"databaseProjection"`
	ProviderCA   string               `json:"providerCAProjection"`
	GuardFile    string               `json:"guardProjection"`
	WriterFile   string               `json:"writerProjection"`
	JournalFile  string               `json:"journalProjection"`
	JournalScope string               `json:"journalScopeSha256"`
}

func readFixtureReplayJournal(root *os.Root, run, scope string) (fixtureReplayJournal, error) {
	raw, err := pairedFixtureSeedBytes(root, fixtureReplayJournalFile)
	var journal fixtureReplayJournal
	if err != nil || !readPairedRestoreInput(bytes.NewReader(raw), &journal) || !journal.matchesScope(run, scope) ||
		!validFixtureJournalCredential(journal.Access) || !validFixtureJournalCredential(journal.Secret) ||
		!validFixtureJournalKey(journal.IndexKey) || !validFixtureJournalKey(journal.EnvelopeKey) ||
		strings.EqualFold(journal.IndexKey, journal.EnvelopeKey) {
		return fixtureReplayJournal{}, refusal{"fixture-replay-journal-scope"}
	}
	return journal, nil
}

func (journal fixtureReplayJournal) matchesScope(run, scope string) bool {
	return pairedJournalAccount.MatchString(journal.Account) && fixtureJournalBucket.MatchString(journal.Bucket) &&
		journal.Namespace == pairedRestoreNamespace+run &&
		pairedPolicyDigest([]byte(journal.Account+"/"+journal.Bucket+"/"+journal.Namespace)) == scope
}

func validFixtureJournalCredential(value string) bool {
	return value != "" && strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func validFixtureJournalKey(value string) bool {
	key, err := hex.DecodeString(value)
	return err == nil && len(key) == 32 && !bytes.Equal(key, make([]byte, 32))
}

func (k client) preparePairedFixtureReplay(run string, input pairedFixtureReplayPrepareInput, archives, runner *os.Root) (pairedReplayLaunch, error) {
	imported := input.Import
	binding, image := imported.Binding, imported.Source.Image
	if !digits.MatchString(run) || run != binding.Run || run != imported.Source.Run || !imported.Imported ||
		binding != input.Identity.Binding || binding != input.Guard.Binding ||
		imported.Guard != input.Identity.Guard || imported.Guard != input.Guard.Route ||
		!pairedReplayImage.MatchString(image) || !pairedReplaySHA256.MatchString(input.JournalScope) {
		return pairedReplayLaunch{}, refusal{"fixture-replay-binding"}
	}
	journal, err := readFixtureReplayJournal(runner, run, input.JournalScope)
	if err != nil {
		return pairedReplayLaunch{}, err
	}
	authorities, ca, err := readFixtureGuardInputs(archives, imported)
	if err != nil || !fixturePublicCABundle(ca) {
		return pairedReplayLaunch{}, refusal{"fixture-replay-provider-trust"}
	}
	reader, err := fixtureGuardReaderSecret(binding, authorities.Reader, ca)
	if err != nil {
		return pairedReplayLaunch{}, err
	}
	database, err := k.fixtureReplayDatabase(binding)
	if err != nil {
		return pairedReplayLaunch{}, err
	}
	secret, err := fixtureReplaySecret(input, reader, authorities, database, journal)
	if err != nil {
		return pairedReplayLaunch{}, err
	}
	currentDatabase, err := k.fixtureReplayDatabase(binding)
	if err != nil || currentDatabase != database || !k.matchesFixtureReplayGuard(input, reader) {
		return pairedReplayLaunch{}, refusal{"fixture-replay-held-authority"}
	}
	workload := pairedFixtureWorkload{phase: "replay"}
	uid, err := k.installHeldFixtureSecret(binding, workload, secret)
	data, marshalErr := json.Marshal(secret["data"])
	launch := pairedReplayLaunch{
		Binding: binding, Image: image, JournalAccount: journal.Account, JournalScope: input.JournalScope,
		Inputs: pairedReplayInputs{UID: uid, SHA256: pairedPolicyDigest(data)},
	}
	if err != nil || marshalErr != nil || !k.matchesPairedReplayInputs(binding, launch.Inputs) ||
		!k.matchesPairedRestoreBinding(binding) {
		return pairedReplayLaunch{}, refusal{"fixture-replay-projection-readback"}
	}
	return launch, nil
}

func fixtureReplaySecret(input pairedFixtureReplayPrepareInput, reader object, authorities pairedFixtureGuardAuthorities,
	database pairedFixtureReplayDatabase, journal fixtureReplayJournal,
) (object, error) {
	binding := input.Import.Binding
	projection := pairedFixtureReplayProjection{
		Hold: binding, Issuer: "https://" + pairedFixtureHost(pairedFixtureDexServiceName, binding.Run),
		Organization: authorities.Reader.Organization, Operators: []string{fixtureReplayReservedOperator},
		DatabaseFile: pairedReplayInputDir + "/database.dsn", ProviderCA: pairedReplayInputDir + "/provider-ca.crt",
		GuardFile: pairedReplayInputDir + "/provider-guard.json", WriterFile: pairedReplayInputDir + "/provider-writer.json",
		JournalFile: pairedReplayInputDir + "/journal.json", JournalScope: input.JournalScope,
	}
	settings, err := json.Marshal(projection)
	writer, writerErr := json.Marshal(authorities.Writer)
	journalData, journalErr := json.Marshal(journal)
	if err != nil || writerErr != nil || journalErr != nil {
		return nil, refusal{"fixture-replay-projection"}
	}
	return pairedFixtureSecret(binding, pairedRestoreNamespace+binding.Run, pairedReplaySecret, "Opaque", map[string]string{
		pairedReplayInput: string(settings), "database.dsn": database.connection, "database-ca.crt": database.ca,
		"provider-ca.crt": decodedFixtureSecret(reader, "provider-ca.crt"), "provider-guard.json": decodedFixtureSecret(reader, "reader.json"),
		"provider-writer.json": string(writer), "journal.json": string(journalData),
	}), nil
}

func (k client) matchesFixtureReplayGuard(input pairedFixtureReplayPrepareInput, reader object) bool {
	binding, guard := input.Import.Binding, input.Guard
	run, namespace := binding.Run, pairedRestoreNamespace+binding.Run
	if !k.matchesFixtureIdentity(input.Identity) || !k.matchHeldFixtureSecret(binding, reader, guard.ReaderSecretUID) ||
		!distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, guard.Route.Service.UID, guard.ReaderSecretUID,
			guard.Deployment.UID, guard.PodUID, guard.Policies[0], guard.Policies[1], guard.Policies[2]) {
		return false
	}
	for index, policy := range pairedFixtureGuardPolicies(run, namespace) {
		if !k.matchHeldFixturePolicy(binding, policy, guard.Policies[index]) {
			return false
		}
	}
	expected := pairedFixtureGuardDeployment(run, namespace, input.Import.Source.Image)
	live, err := k.get(namespace, "deployments.apps", pairedGuardWorkload.deployment)
	if err != nil || guard.Deployment.Generation != 1 || !pairedFixtureDeploymentMatches(live, expected, binding, guard.Deployment) ||
		!fixtureDeploymentAvailable(live, guard.Deployment) {
		return false
	}
	spec, _ := value(live, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, pairedGuardWorkload, guard.Deployment, spec)
	return err == nil && podUID == guard.PodUID && k.matchesPairedRestoreBinding(binding)
}

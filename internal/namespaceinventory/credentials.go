package namespaceinventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/devantler-tech/platform/internal/strictjson"
)

var benchmarkCredentialPath = regexp.MustCompile(`^/dev/shm/longhorn-v2\.[A-Za-z0-9]+/kubeconfig$`)
var sourcePattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var runPattern = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
var cnpgStreamingBackupConfirm = regexp.MustCompile(`^backup-v2-database-stream:(substrate-db|kagent-db):[a-f0-9]{64}:prod-worker-[123]$`)
var cnpgNameRecoveryPattern = regexp.MustCompile(`^(recover-(?:umami|wedding|provider-cnpg)-standby-name):((?:umami|wedding|customer-identity|business-site-portal)-db)-[1-9][0-9]*:([1-9][0-9]{0,18}):[0-9a-f]{40}:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}:[1-9][0-9]{0,18}:[0-9a-f]{40}:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}(?::[1-9][0-9]{0,18})?$`)

var emailRecoveryCredentialPath = regexp.MustCompile(`^/dev/shm/email-data-recovery\.[A-Za-z0-9]+/kubeconfig$`)

var cnpgV1NameRecoveryPattern = regexp.MustCompile(`^(recover-cnpg-v1-standby-name):((?:substrate|kagent)-db)-[1-9][0-9]*:([1-9][0-9]{0,18}):[0-9a-f]{40}:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}:[1-9][0-9]{0,18}:[0-9a-f]{40}:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}(?::[1-9][0-9]{0,18})?$`)

// LoadEmailRecoveryClient reads only the private memory-backed credential of
// the confirmed first-attempt Email recovery dispatch. It validates the
// dispatch before loading its explicitly scoped client configuration.
func LoadEmailRecoveryClient(getenv func(string) string) (*http.Client, *url.URL, error) {
	for key, want := range map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_ACTOR":        "devantler",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/verify-email-data-recovery.yaml@refs/heads/main",
	} {
		if getenv(key) != want {
			return nil, nil, errors.New("protected Email recovery dispatch is unverified")
		}
	}
	confirm := getenv("EMAIL_DATA_RECOVERY_CONFIRM")
	if confirm != "verify-email-data-recovery" && confirm != "verify-email-data-recovery-preflight" && confirm != "rehearse-email-store-migration" && confirm != "verify-email-nightly-copy" {
		return nil, nil, errors.New("protected Email recovery dispatch is unverified")
	}
	if !sourcePattern.MatchString(getenv("GITHUB_SHA")) || !runPattern.MatchString(getenv("GITHUB_RUN_ID")) {
		return nil, nil, errors.New("email recovery source and run are required")
	}
	path := getenv("KUBECONFIG")
	if !emailRecoveryCredentialPath.MatchString(path) || filepath.Clean(path) != path {
		return nil, nil, errors.New("fixed private Email recovery kubeconfig is required")
	}
	raw, err := readPrivateKubeconfig(path)
	if err != nil {
		return nil, nil, err
	}
	config, err := clientcmd.Load(raw)
	if err != nil {
		return nil, nil, errors.New("protected Email recovery kubeconfig could not be decoded")
	}
	return newProductionClient(config)
}

// LoadBenchmarkAdmissionClient admits verified storage admission dry-runs for
// the protected workflow. The caller must first join the
// selected address to its serving process and verified Hetzner server.
func LoadBenchmarkAdmissionClient(getenv func(string) string, directIP netip.Addr, originalRun string) (*http.Client, *url.URL, error) {
	operation, confirmation := "benchmark-v1", "benchmark-longhorn-storage"
	database := ""
	workflow := ".github/workflows/prepare-longhorn-v2-node.yaml"
	switch {
	case getenv("LONGHORN_V2_OPERATION") == HistoricalRootRestoreOperation:
		operation, confirmation = HistoricalRootRestoreOperation, getenv("LONGHORN_V2_CONFIRM")
		fields := historicalRootRestoreConfirm.FindStringSubmatch(confirmation)
		if originalRun != "" || fields == nil || fields[1] == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected historical snapshot restore admission dispatch is unverified")
		}
		workflow = HistoricalRootArchiveWorkflow
	case getenv("LONGHORN_V2_OPERATION") == "backup-v2-database-stream":
		operation, confirmation = "backup-v2-database-stream", getenv("LONGHORN_V2_CONFIRM")
		database = getenv("LONGHORN_V2_DATABASE")
		fields := cnpgStreamingBackupConfirm.FindStringSubmatch(confirmation)
		if originalRun != "" || fields == nil || fields[1] != database {
			return nil, nil, errors.New("protected CNPG streaming admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "migrate-openbao-v2-pair":
		operation, confirmation = "migrate-openbao-v2-pair", getenv("LONGHORN_V2_CONFIRM")
		fields := openBaoPairCutoverConfirm.FindStringSubmatch(confirmation)
		if originalRun != "" || fields == nil || (fields[1] != "" && fields[1] == getenv("GITHUB_RUN_ID")) {
			return nil, nil, errors.New("protected OpenBao admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "resume-openbao-v2-pair":
		operation, confirmation = "resume-openbao-v2-pair", getenv("LONGHORN_V2_CONFIRM")
		fields := openBaoPairResumeConfirm.FindStringSubmatch(confirmation)
		if fields == nil || fields[1] != originalRun || originalRun == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected OpenBao admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "retire-openbao-stage":
		operation, confirmation = "retire-openbao-stage", getenv("LONGHORN_V2_CONFIRM")
		fields := openBaoStageRetirementConfirm.FindStringSubmatch(confirmation)
		if fields == nil || fields[1] != originalRun || originalRun == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected OpenBao stage retirement admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == KubescapeReplayOperation:
		operation, confirmation = KubescapeReplayOperation, getenv("LONGHORN_V2_CONFIRM")
		if originalRun != "" || !kubescapeReplayConfirm.MatchString(confirmation) {
			return nil, nil, errors.New("protected Kubescape replay admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == KubescapeResumeOperation:
		operation, confirmation = KubescapeResumeOperation, getenv("LONGHORN_V2_CONFIRM")
		fields := kubescapeResumeConfirm.FindStringSubmatch(confirmation)
		if fields == nil || fields[1] != originalRun || originalRun == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected Kubescape replay resume inventory is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "replay-openbao-audit":
		operation, confirmation = "replay-openbao-audit", getenv("LONGHORN_V2_CONFIRM")
		fields := openBaoAuditReplayConfirm.FindStringSubmatch(confirmation)
		if originalRun != "" || fields == nil || fields[1] == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected OpenBao audit replay admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "recover-openbao-audit-replay":
		operation, confirmation = "recover-openbao-audit-replay", getenv("LONGHORN_V2_CONFIRM")
		fields := openBaoAuditRecoveryConfirm.FindStringSubmatch(confirmation)
		if fields == nil || fields[1] != originalRun || originalRun == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected OpenBao audit replay recovery inventory is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "replay-coroot-prometheus-offsite":
		operation, confirmation = "replay-coroot-prometheus-offsite", getenv("LONGHORN_V2_CONFIRM")
		if originalRun != "" || !corootPrometheusReplayConfirm.MatchString(confirmation) {
			return nil, nil, errors.New("protected Prometheus replay admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "replay-actual-budget-offsite":
		operation, confirmation = "replay-actual-budget-offsite", getenv("LONGHORN_V2_CONFIRM")
		if originalRun != "" || !actualBudgetOffsiteReplayConfirm.MatchString(confirmation) {
			return nil, nil, errors.New("protected Actual Budget offsite replay admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "recover-actual-budget-offsite":
		operation, confirmation = "recover-actual-budget-offsite", getenv("LONGHORN_V2_CONFIRM")
		fields := actualBudgetOffsiteRecoveryConfirm.FindStringSubmatch(confirmation)
		if fields == nil || fields[1] != originalRun || originalRun == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected Actual Budget offsite recovery inventory is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "recover-coroot-prometheus-offsite":
		operation, confirmation = "recover-coroot-prometheus-offsite", getenv("LONGHORN_V2_CONFIRM")
		fields := corootPrometheusReplayRecoveryConfirm.FindStringSubmatch(confirmation)
		if fields == nil || fields[1] != originalRun || originalRun == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected Prometheus replay recovery inventory is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "replay-rustfs-v2":
		operation, confirmation = "replay-rustfs-v2", getenv("LONGHORN_V2_CONFIRM")
		fields := rustFSReplayConfirm.FindStringSubmatch(confirmation)
		if originalRun != "" || fields == nil || fields[1] == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected RustFS replay admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "recover-rustfs-v2-replay":
		operation, confirmation = "recover-rustfs-v2-replay", getenv("LONGHORN_V2_CONFIRM")
		fields := rustFSReplayRecoveryConfirm.FindStringSubmatch(confirmation)
		if fields == nil || fields[1] != originalRun || originalRun == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected RustFS replay recovery inventory is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "copy-codex-sign-in-v2":
		operation, confirmation = "copy-codex-sign-in-v2", getenv("LONGHORN_V2_CONFIRM")
		if originalRun != "" || !codexSignInCopyConfirm.MatchString(confirmation) {
			return nil, nil, errors.New("protected Codex sign-in admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "migrate-fleetdm-mysql-v2",
		getenv("LONGHORN_V2_OPERATION") == "resume-fleetdm-mysql-v2":
		operation, confirmation = getenv("LONGHORN_V2_OPERATION"), getenv("LONGHORN_V2_CONFIRM")
		pattern := fleetDMCutoverConfirm
		if operation == "resume-fleetdm-mysql-v2" {
			pattern = fleetDMResumeConfirm
		}
		fields := pattern.FindStringSubmatch(confirmation)
		if originalRun != "" || fields == nil || fields[1] == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected FleetDM admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "migrate-coroot-clickhouse-v2":
		operation, confirmation = "migrate-coroot-clickhouse-v2", getenv("LONGHORN_V2_CONFIRM")
		if originalRun != "" || !clickHouseCutoverConfirm.MatchString(confirmation) {
			return nil, nil, errors.New("protected ClickHouse admission dispatch is unverified")
		}
	case getenv("LONGHORN_V2_OPERATION") == "resume-coroot-clickhouse-v2":
		operation, confirmation = "resume-coroot-clickhouse-v2", getenv("LONGHORN_V2_CONFIRM")
		fields := clickHouseResumeConfirm.FindStringSubmatch(confirmation)
		if originalRun != "" || fields == nil || fields[1] == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected ClickHouse admission dispatch is unverified")
		}
	case originalRun != "":
		if !runPattern.MatchString(originalRun) || originalRun == getenv("GITHUB_RUN_ID") {
			return nil, nil, errors.New("protected benchmark admission dispatch is unverified")
		}
		operation, confirmation = "recover-bound-v1-benchmark", "recover-bound-longhorn-v1-benchmark:"+originalRun
		switch getenv("LONGHORN_V2_OPERATION") {
		case "reclaim-native-v2-seed":
			operation, confirmation = "reclaim-native-v2-seed", "reclaim-longhorn-native-v2-seed:"+originalRun
		case "migrate-rustfs-v2":
			operation, confirmation = "migrate-rustfs-v2", "migrate-rustfs-v2:"+originalRun
		case "adopt-rustfs-v2":
			operation, confirmation = "adopt-rustfs-v2", getenv("LONGHORN_V2_CONFIRM")
			cutover, ok := strings.CutPrefix(confirmation, operation+":")
			if !ok || !runPattern.MatchString(cutover) || cutover == originalRun || cutover == getenv("GITHUB_RUN_ID") {
				return nil, nil, errors.New("protected RustFS handback admission dispatch is unverified")
			}
		case "resume-rustfs-v2", "restore-rustfs-original":
			operation = getenv("LONGHORN_V2_OPERATION")
			prefix := operation + ":" + originalRun + ":"
			prior, ok := strings.CutPrefix(getenv("LONGHORN_V2_CONFIRM"), prefix)
			if !ok || !runPattern.MatchString(prior) || prior == originalRun || prior == getenv("GITHUB_RUN_ID") {
				return nil, nil, errors.New("protected RustFS admission dispatch is unverified")
			}
			confirmation = prefix + prior
		case "resume-native-v2-reclaim":
			prefix := "resume-longhorn-native-v2-reclaim:" + originalRun + ":"
			prior, ok := strings.CutPrefix(getenv("LONGHORN_V2_CONFIRM"), prefix)
			if !ok || !runPattern.MatchString(prior) || prior == originalRun || prior == getenv("GITHUB_RUN_ID") {
				return nil, nil, errors.New("protected benchmark admission dispatch is unverified")
			}
			operation, confirmation = "resume-native-v2-reclaim", prefix+prior
		case "recover-umami-standby-name", "recover-wedding-standby-name", "recover-provider-cnpg-standby-name", "recover-cnpg-v1-standby-name":
			pattern := cnpgNameRecoveryPattern
			operation = getenv("LONGHORN_V2_OPERATION")
			database = strings.TrimSuffix(strings.TrimPrefix(operation, "recover-"), "-standby-name") + "-db"
			if operation == "recover-provider-cnpg-standby-name" {
				database = getenv("LONGHORN_V2_DATABASE")
				if database != "customer-identity-db" && database != "business-site-portal-db" {
					return nil, nil, errors.New("protected provider CNPG database is unverified")
				}
			}
			if operation == "recover-cnpg-v1-standby-name" {
				pattern = cnpgV1NameRecoveryPattern
				database = getenv("LONGHORN_V2_DATABASE")
				if database != "substrate-db" && database != "kagent-db" {
					return nil, nil, errors.New("protected Longhorn CNPG database is unverified")
				}
			}
			confirmation = getenv("LONGHORN_V2_CONFIRM")
			fields := pattern.FindStringSubmatch(confirmation)
			if fields == nil || fields[1] != operation || fields[2] != database || fields[3] != originalRun {
				return nil, nil, errors.New("protected CNPG name recovery dispatch is unverified")
			}
		}
	case getenv("LONGHORN_V2_OPERATION") == "prepare-native-v1-seed":
		operation, confirmation = "prepare-native-v1-seed", "prepare-longhorn-native-v1-seed"
	case getenv("LONGHORN_V2_OPERATION") == "migrate-coroot-keeper-v2":
		operation, confirmation = "migrate-coroot-keeper-v2", getenv("LONGHORN_V2_CONFIRM")
		if !corootKeeperCutoverConfirm.MatchString(confirmation) {
			return nil, nil, errors.New("protected Keeper admission dispatch is unverified")
		}
	}
	if operation != "benchmark-v1" && (getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != database) {
		return nil, nil, errors.New("protected benchmark admission dispatch is unverified")
	}
	for key, want := range map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF":   "devantler-tech/platform/" + workflow + "@refs/heads/main",
		"LONGHORN_V2_CONFIRM":   confirmation,
		"LONGHORN_V2_OPERATION": operation,
	} {
		if getenv(key) != want {
			return nil, nil, errors.New("protected benchmark admission dispatch is unverified")
		}
	}
	config, err := protectedDirectAPIConfig(getenv, directIP)
	if err != nil {
		return nil, nil, err
	}
	var scope directCreateScope
	switch operation {
	case HistoricalRootRestoreOperation:
		scope = directCreateScope(historicalRootReplayScopePrefix + getenv("GITHUB_RUN_ID"))
	case "backup-v2-database-stream":
		scope = directSubstrateStream
		if database == "kagent-db" {
			scope = directKagentStream
		}
	case "migrate-rustfs-v2", "resume-rustfs-v2", "restore-rustfs-original":
		scope = directRustFSCopy
	case "adopt-rustfs-v2":
		scope = directRustFSAdoption
	case "reclaim-native-v2-seed", "resume-native-v2-reclaim":
		scope = directReclaimCreate
	case "recover-umami-standby-name":
		scope = directUmamiCreate
	case "recover-wedding-standby-name":
		scope = directWeddingCreate
	case "recover-provider-cnpg-standby-name":
		scope = directIdentityCreate
		if database == "business-site-portal-db" {
			scope = directPortalCreate
		}
	case "recover-cnpg-v1-standby-name":
		scope = directSubstrateNameRecovery
		if database == "kagent-db" {
			scope = directKagentNameRecovery
		}
	case "migrate-coroot-keeper-v2":
		scope = directKeeperCreate
	case "migrate-coroot-clickhouse-v2", "resume-coroot-clickhouse-v2":
		scope = directClickHouseCreate
	case "migrate-openbao-v2-pair", "resume-openbao-v2-pair":
		scope = directOpenBaoCreate
	case "retire-openbao-stage":
		scope = directOpenBaoStageRetirement
	case KubescapeReplayOperation:
		scope = directCreateScope(kubescapeReplayScopePrefix + getenv("GITHUB_RUN_ID"))
	case KubescapeResumeOperation:
		scope = directCreateScope(kubescapeReplayScopePrefix + originalRun)
	case "replay-openbao-audit":
		scope = directCreateScope(openBaoAuditReplayScopePrefix + getenv("GITHUB_RUN_ID"))
	case "recover-openbao-audit-replay":
		scope = directOpenBaoAuditRecoveryRead
	case "replay-rustfs-v2":
		scope = directCreateScope(rustFSReplayScopePrefix + getenv("GITHUB_RUN_ID"))
	case "recover-rustfs-v2-replay":
		scope = directCreateScope(rustFSReplayRecoveryScopePrefix + originalRun)
	case "replay-coroot-prometheus-offsite":
		scope = directCreateScope(corootPrometheusReplayScopePrefix + getenv("GITHUB_RUN_ID"))
	case "replay-actual-budget-offsite":
		scope = directCreateScope(actualBudgetOffsiteReplayScopePrefix + getenv("GITHUB_RUN_ID"))
	case "recover-actual-budget-offsite":
		scope = directCreateScope(actualBudgetOffsiteRecoveryScopePrefix + originalRun)
	case "recover-coroot-prometheus-offsite":
		scope = directCreateScope(corootPrometheusRecoveryScopePrefix + originalRun)
	case "copy-codex-sign-in-v2":
		scope = directCodexSignInCopy
	case "migrate-fleetdm-mysql-v2", "resume-fleetdm-mysql-v2":
		scope = directFleetDMCreate
	}
	return newProductionClientAt(config, directIP, scope)
}

func protectedDirectAPIConfig(getenv func(string) string, directIP netip.Addr) (*clientcmdapi.Config, error) {
	path := getenv("KUBECONFIG")
	if !sourcePattern.MatchString(getenv("GITHUB_SHA")) || !runPattern.MatchString(getenv("GITHUB_RUN_ID")) ||
		!benchmarkCredentialPath.MatchString(path) || filepath.Dir(path) != getenv("LONGHORN_V2_CREDENTIAL_DIR") ||
		!directIP.Is4() || !directIP.IsGlobalUnicast() || directIP.IsPrivate() {
		return nil, errors.New("fixed benchmark admission credentials and direct IPv4 peer are required")
	}
	raw, err := readPrivateKubeconfig(path)
	if err != nil {
		return nil, err
	}
	config, err := clientcmd.Load(raw)
	if err != nil {
		return nil, errors.New("protected benchmark kubeconfig could not be decoded")
	}
	return config, nil
}

func readPrivateKubeconfig(path string) (raw []byte, err error) {
	directory := filepath.Dir(path)
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("credential directory is not private")
	}
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("credential file is not private and regular")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, errors.New("credential directory could not be opened")
	}
	defer func() {
		if root.Close() != nil {
			raw = nil
			err = errors.New("credential directory cleanup failed")
		}
	}()
	file, err := root.Open("kubeconfig")
	if err != nil {
		return nil, errors.New("credential file could not be opened within its private directory")
	}
	defer func() {
		if file.Close() != nil {
			raw = nil
			err = errors.New("credential file cleanup failed")
		}
	}()
	raw, err = io.ReadAll(io.LimitReader(file, 1024*1024+1))
	if err != nil || len(raw) == 0 || len(raw) > 1024*1024 {
		return nil, errors.New("credential file is incomplete or oversized")
	}
	return raw, nil
}

func newProductionClient(raw *clientcmdapi.Config) (*http.Client, *url.URL, error) {
	return newProductionClientAt(raw, netip.Addr{}, "")
}

type directCreateScope string

// KubescapeReplayOperation identifies the protected isolated restore dispatch.
const KubescapeReplayOperation = "replay-kubescape-offsite"

// KubescapeResumeOperation identifies a protected continuation of a submitted restore.
const KubescapeResumeOperation = "resume-kubescape-offsite"
const kubescapeReplayScopePrefix = "kubescape-replay:"

var kubescapeReplayConfirm = regexp.MustCompile("^" + KubescapeReplayOperation + ":[a-f0-9]{64}$")
var kubescapeResumeConfirm = regexp.MustCompile("^" + KubescapeResumeOperation + ":([1-9][0-9]{0,18}):[a-f0-9]{64}$")

const directClickHouseCreate directCreateScope = "clickhouse"

const (
	directSubstrateStream          directCreateScope = "cnpg-stream:ate-system"
	directKagentStream             directCreateScope = "cnpg-stream:kagent"
	directReclaimCreate            directCreateScope = "reclaim"
	directUmamiCreate              directCreateScope = "umami"
	directWeddingCreate            directCreateScope = "wedding-app"
	directKeeperCreate             directCreateScope = "keeper"
	directIdentityCreate           directCreateScope = "customer-identity"
	directPortalCreate             directCreateScope = "business-site"
	directSubstrateNameRecovery    directCreateScope = "ate-system"
	directKagentNameRecovery       directCreateScope = "kagent"
	directOpenBaoCreate            directCreateScope = "openbao"
	directOpenBaoStageRetirement   directCreateScope = "openbao-stage-retirement"
	directCodexSignInCopy          directCreateScope = "codex-sign-in"
	directFleetDMCreate            directCreateScope = "fleetdm"
	directOpenBaoAuditRecoveryRead directCreateScope = "openbao-audit-recovery-read"
)

var corootKeeperCutoverConfirm = regexp.MustCompile(`^migrate-coroot-keeper-v2:[0-2]:[a-f0-9]{64}$`)
var clickHouseCutoverConfirm = regexp.MustCompile(`^migrate-coroot-clickhouse-v2:[01]:[a-f0-9]{64}$`)
var clickHouseResumeConfirm = regexp.MustCompile(`^resume-coroot-clickhouse-v2:[01]:[a-f0-9]{64}:([1-9][0-9]{0,18})$`)
var openBaoPairCutoverConfirm = regexp.MustCompile(`^migrate-openbao-v2-pair:openbao-[0-2]:[a-f0-9]{64}(?::([1-9][0-9]{0,18}))?$`)
var openBaoPairResumeConfirm = regexp.MustCompile(`^resume-openbao-v2-pair:openbao-[0-2]:[a-f0-9]{64}:([1-9][0-9]{0,18})$`)
var openBaoStageRetirementConfirm = regexp.MustCompile(`^retire-openbao-stage:openbao-[0-2]:([1-9][0-9]{0,18}):(data|audit)$`)
var openBaoAuditReplayConfirm = regexp.MustCompile(`^replay-openbao-audit:openbao-[0-2]:([1-9][0-9]{0,18}):[a-f0-9]{64}$`)
var openBaoAuditRecoveryConfirm = regexp.MustCompile(`^recover-openbao-audit-replay:([1-9][0-9]{0,18}):[a-f0-9]{40}:[a-f0-9]{64}$`)
var corootPrometheusReplayRecoveryConfirm = regexp.MustCompile(`^recover-coroot-prometheus-offsite:([1-9][0-9]{0,18}):[a-f0-9]{40}:[a-f0-9]{64}$`)
var corootPrometheusReplayConfirm = regexp.MustCompile(`^replay-coroot-prometheus-offsite:[a-f0-9]{64}$`)
var actualBudgetOffsiteReplayConfirm = regexp.MustCompile(`^replay-actual-budget-offsite:[a-f0-9]{64}$`)
var actualBudgetOffsiteRecoveryConfirm = regexp.MustCompile(`^recover-actual-budget-offsite:([1-9][0-9]{0,18}):[a-f0-9]{40}:[a-f0-9]{64}$`)

const openBaoAuditReplayScopePrefix = "openbao-audit-replay:"
const corootPrometheusReplayScopePrefix = "coroot-prometheus-replay:"
const actualBudgetOffsiteReplayScopePrefix = "actual-budget-offsite-replay:"
const actualBudgetOffsiteRecoveryScopePrefix = "actual-budget-offsite-recovery:"

const (
	// HistoricalRootArchiveWorkflow owns the protected archive operations.
	HistoricalRootArchiveWorkflow = ".github/workflows/archive-longhorn-v1-root-snapshot.yaml"
	// HistoricalRootRestoreOperation admits only the isolated restore dry-runs.
	HistoricalRootRestoreOperation  = "restore-longhorn-v1-root-snapshot"
	historicalRootReplayScopePrefix = "historical-root-replay:"
)

var historicalRootRestoreConfirm = regexp.MustCompile(`^restore-longhorn-v1-root-snapshot:([1-9][0-9]{0,18}):[a-f0-9]{40}$`)

var rustFSReplayConfirm = regexp.MustCompile(`^replay-rustfs-v2:([1-9][0-9]{0,18}):[a-f0-9]{64}$`)
var rustFSReplayRecoveryConfirm = regexp.MustCompile(`^recover-rustfs-v2-replay:([1-9][0-9]{0,18}):[a-f0-9]{40}:[a-f0-9]{64}$`)

const rustFSReplayScopePrefix = "rustfs-replay:"
const rustFSReplayRecoveryScopePrefix = "rustfs-replay-recovery:"
const corootPrometheusRecoveryScopePrefix = "coroot-prometheus-recovery:"

var openBaoStageReclaimPV = regexp.MustCompile(`^/api/v1/persistentvolumes/pvc-[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
var codexSignInCopyConfirm = regexp.MustCompile(`^copy-codex-sign-in-v2:[a-f0-9]{64}:prod-worker-[123]$`)
var fleetDMCutoverConfirm = regexp.MustCompile(`^migrate-fleetdm-mysql-v2:([1-9][0-9]{0,18}):[a-f0-9]{40}:[a-f0-9]{64}$`)
var fleetDMResumeConfirm = regexp.MustCompile(`^resume-fleetdm-mysql-v2:([1-9][0-9]{0,18})$`)

func newProductionClientAt(raw *clientcmdapi.Config, directIP netip.Addr, scope directCreateScope) (*http.Client, *url.URL, error) {
	if raw == nil || raw.Contexts["admin@prod"] == nil {
		return nil, nil, errors.New("fixed production context is missing")
	}
	selected := raw.Contexts["admin@prod"]
	cluster, auth := raw.Clusters[selected.Cluster], raw.AuthInfos[selected.AuthInfo]
	if cluster == nil || auth == nil || selected.Cluster == "" || selected.AuthInfo == "" {
		return nil, nil, errors.New("production credential binding is incomplete")
	}
	if cluster.InsecureSkipTLSVerify || cluster.ProxyURL != "" || cluster.CertificateAuthority != "" || len(cluster.CertificateAuthorityData) == 0 {
		return nil, nil, errors.New("production TLS trust must be inline and verified without proxy overrides")
	}
	if auth.Exec != nil || auth.AuthProvider != nil || auth.TokenFile != "" || auth.ClientCertificate != "" || auth.ClientKey != "" || auth.Impersonate != "" || auth.ImpersonateUID != "" || len(auth.ImpersonateGroups) != 0 || len(auth.ImpersonateUserExtra) != 0 || auth.Username != "" || auth.Password != "" {
		return nil, nil, errors.New("dynamic, external or impersonated credentials are forbidden")
	}
	hasToken, hasCertificate := auth.Token != "", len(auth.ClientCertificateData) > 0 && len(auth.ClientKeyData) > 0
	if hasToken == hasCertificate || (len(auth.ClientCertificateData) > 0) != (len(auth.ClientKeyData) > 0) {
		return nil, nil, errors.New("exactly one complete inline production credential is required")
	}
	endpoint, err := url.Parse(cluster.Server)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.Opaque != "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, nil, errors.New("production API must be a fixed HTTPS root")
	}
	endpoint.Path, endpoint.RawPath = "", ""
	config, err := clientcmd.NewNonInteractiveClientConfig(*raw, "admin@prod", &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, nil, errors.New("production REST credential could not be constructed")
	}
	config.Host = endpoint.String()
	config.Timeout = 20 * time.Second
	config.DisableCompression = true
	config.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	if directIP.IsValid() {
		if !directIP.Is4() || !directIP.IsGlobalUnicast() || directIP.IsPrivate() {
			return nil, nil, errors.New("benchmark direct API address is unverified")
		}
		endpoint.Host = net.JoinHostPort(directIP.String(), "6443")
		config.Host, config.ServerName = endpoint.String(), directIP.String()
	}
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, nil, errors.New("verified production HTTP transport could not be constructed")
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if directIP.IsValid() {
		client.Transport = directAPIPeer{host: endpoint.Host, transport: client.Transport, createScope: scope}
	}
	return client, endpoint, nil
}

type directAPIPeer struct {
	host            string
	transport       http.RoundTripper
	createScope     directCreateScope
	proofRetirement proofRetirementDryRuns
}

const (
	directRustFSCopy     directCreateScope = "rustfs-copy"
	directRustFSAdoption directCreateScope = "rustfs-adoption"
)

const rustFSHelmStatusPath = "/apis/helm.toolkit.fluxcd.io/v2/namespaces/ate-system/helmreleases/substrate/status"

var rustFSShutdownPodPath = regexp.MustCompile(`^/api/v1/namespaces/ate-system/pods/rustfs-[a-z0-9][a-z0-9-]{0,62}$`)

func (peer directAPIPeer) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != peer.host || req.URL.User != nil || req.URL.Opaque != "" ||
		(req.Host != "" && req.Host != peer.host) {
		return nil, errors.New("direct API request addressed another peer")
	}
	if run, kubescapeReplay := strings.CutPrefix(string(peer.createScope), kubescapeReplayScopePrefix); kubescapeReplay {
		namespace := KubescapeReplayNamespacePrefix + run
		dryRun := req.Method == http.MethodPost && req.URL.RawPath == "" && req.URL.Fragment == "" &&
			req.URL.Path == "/api/v1/namespaces/"+namespace+"/pods" && req.URL.RawQuery == "dryRun=All" &&
			req.Header.Get("Content-Type") == "application/json"
		if !runPattern.MatchString(run) || !dryRun && !permitsReplayNamespaceInventory(req, namespace) {
			return nil, errors.New("direct Kubescape replay API permits only its namespace inventory and Pod dry-runs")
		}
		return peer.transport.RoundTrip(req)
	}
	if namespace, run := peer.createScope.replayInventoryNamespace(); namespace != "" {
		if !runPattern.MatchString(run) || !permitsReplayNamespaceInventory(req, namespace) {
			return nil, errors.New("direct replay recovery API permits only the original namespace inventory")
		}
		return peer.transport.RoundTrip(req)
	}
	create := req.Method == http.MethodPost && req.URL.RawPath == "" &&
		req.Header.Get("Content-Type") == "application/json" && peer.createScope.permits(req.URL.Path)
	patch := req.Method == http.MethodPatch && (peer.createScope == "" || peer.createScope == directReclaimCreate ||
		(peer.createScope == directOpenBaoStageRetirement && req.URL.RawPath == "" &&
			req.Header.Get("Content-Type") == "application/json-patch+json" && openBaoStageReclaimPV.MatchString(req.URL.Path)) ||
		(peer.createScope == directRustFSCopy && req.URL.RawPath == "" &&
			req.Header.Get("Content-Type") == "application/json-patch+json" && req.URL.Path == rustFSHelmStatusPath))
	remove := req.Method == http.MethodDelete && peer.createScope == directRustFSCopy && req.URL.RawPath == "" &&
		req.Header.Get("Content-Type") == "application/json" && rustFSShutdownPodPath.MatchString(req.URL.Path)
	allowed := patch || create || remove
	if peer.proofRetirement.claims != "" {
		allowed = peer.proofRetirement.permits(req)
	}
	if req.Method != http.MethodGet && (req.URL.RawQuery != "dryRun=All" || !allowed) {
		return nil, errors.New("direct API client permits only observations and server dry-runs")
	}
	if remove {
		bound, err := bindDirectDeleteDryRun(req)
		if err != nil {
			return nil, err
		}
		req = bound
	}
	return peer.transport.RoundTrip(req)
}

func (scope directCreateScope) replayInventoryNamespace() (namespace, run string) {
	if run, exact := strings.CutPrefix(string(scope), rustFSReplayRecoveryScopePrefix); exact {
		return RustFSReplayNamespacePrefix + run, run
	}
	if run, exact := strings.CutPrefix(string(scope), corootPrometheusRecoveryScopePrefix); exact {
		return CorootPrometheusReplayNamespacePrefix + run, run
	}
	if run, exact := strings.CutPrefix(string(scope), actualBudgetOffsiteRecoveryScopePrefix); exact {
		return ActualBudgetOffsiteReplayNamespacePrefix + run, run
	}
	return "", ""
}

func permitsReplayNamespaceInventory(req *http.Request, namespace string) bool {
	if req.Method != http.MethodGet || req.URL.RawPath != "" || req.URL.ForceQuery || req.URL.Fragment != "" {
		return false
	}
	accept := req.Header.Values("Accept")
	if len(accept) != 1 {
		return false
	}
	path := req.URL.Path
	if path == "/api/v1/namespaces/"+namespace {
		return req.URL.RawQuery == "" && accept[0] == metadataObjectAccept
	}
	if path == "/api" || path == "/apis" || path == "/apis/apiregistration.k8s.io/v1/apiservices" {
		return req.URL.RawQuery == "" && accept[0] == "application/json"
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	var tail []string
	switch {
	case len(parts) >= 2 && parts[0] == "api" && versionPattern.MatchString(parts[1]):
		tail = parts[2:]
	case len(parts) >= 3 && parts[0] == "apis" && groupPattern.MatchString(parts[1]) && versionPattern.MatchString(parts[2]):
		tail = parts[3:]
	default:
		return false
	}
	if len(tail) == 0 {
		return req.URL.RawQuery == "" && accept[0] == "application/json"
	}
	return len(tail) == 3 && tail[0] == "namespaces" && tail[1] == namespace && namePattern.MatchString(tail[2]) &&
		req.URL.RawQuery == "limit=256" && accept[0] == metadataListAccept
}

func bindDirectDeleteDryRun(req *http.Request) (*http.Request, error) {
	const limit = 2048
	refused := errors.New("direct DeleteOptions must include an exact dry-run directive")
	if req.Body == nil {
		return nil, refused
	}
	raw, readErr := io.ReadAll(io.LimitReader(req.Body, limit+1))
	closeErr := req.Body.Close()
	var options struct {
		Kind, APIVersion string
		DryRun           []string
	}
	if readErr != nil || closeErr != nil || len(raw) > limit ||
		strictjson.Validate(raw, map[string][]string{"": {"kind", "apiVersion", "dryRun"}}) != nil ||
		json.Unmarshal(raw, &options) != nil || options.Kind != "DeleteOptions" || options.APIVersion != "v1" ||
		len(options.DryRun) != 1 || options.DryRun[0] != "All" {
		return nil, refused
	}
	// Send the validated bytes, including if the HTTP transport retries.
	bound := req.Clone(req.Context())
	bound.Body = io.NopCloser(bytes.NewReader(raw))
	bound.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	bound.ContentLength = int64(len(raw))
	return bound, nil
}

func (scope directCreateScope) permits(path string) bool {
	switch scope {
	case directSubstrateStream:
		return path == "/api/v1/namespaces/ate-system/pods"
	case directKagentStream:
		return path == "/api/v1/namespaces/kagent/pods"
	case directRustFSCopy:
		return path == "/api/v1/namespaces/ate-system/pods" || path == "/api/v1/persistentvolumes"
	case directRustFSAdoption:
		return path == "/api/v1/namespaces/ate-system/pods"
	case directReclaimCreate:
		return path == "/api/v1/persistentvolumes" || path == "/api/v1/namespaces/longhorn-benchmark/persistentvolumeclaims"
	case directUmamiCreate, directWeddingCreate, directIdentityCreate, directPortalCreate,
		directSubstrateNameRecovery, directKagentNameRecovery:
		base := "/api/v1/namespaces/" + string(scope)
		return path == base+"/pods" || path == base+"/persistentvolumeclaims" || path == "/apis/batch/v1/namespaces/"+string(scope)+"/jobs"
	case directKeeperCreate, directClickHouseCreate:
		return path == "/api/v1/namespaces/observability/pods" || path == "/api/v1/namespaces/observability/persistentvolumeclaims"
	case directOpenBaoCreate:
		return path == "/api/v1/namespaces/openbao/pods" || path == "/api/v1/namespaces/openbao/persistentvolumeclaims"
	case directOpenBaoStageRetirement:
		return path == "/api/v1/persistentvolumes" || directOpenBaoCreate.permits(path)
	case directCodexSignInCopy:
		return path == "/api/v1/namespaces/codex-engineer/pods"
	case directFleetDMCreate:
		return path == "/api/v1/namespaces/fleetdm/pods" || path == "/api/v1/namespaces/fleetdm/persistentvolumeclaims"
	default:
		for prefix, namespace := range map[string]string{
			openBaoAuditReplayScopePrefix:        openBaoAuditRestoreNamespacePrefix,
			corootPrometheusReplayScopePrefix:    CorootPrometheusReplayNamespacePrefix,
			actualBudgetOffsiteReplayScopePrefix: ActualBudgetOffsiteReplayNamespacePrefix,
			rustFSReplayScopePrefix:              RustFSReplayNamespacePrefix,
			historicalRootReplayScopePrefix:      HistoricalRootReplayNamespacePrefix,
		} {
			run, exact := strings.CutPrefix(string(scope), prefix)
			if exact && runPattern.MatchString(run) && path == "/api/v1/namespaces/"+namespace+run+"/pods" {
				return true
			}
		}
		return false
	}
}

func (peer directAPIPeer) CloseIdleConnections() {
	if transport, ok := peer.transport.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}
}

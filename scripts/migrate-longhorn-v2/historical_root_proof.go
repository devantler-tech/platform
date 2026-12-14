package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

const (
	verifyHistoricalRootOperation = "verify-longhorn-v1-root-snapshot"
	historicalRootWorkflow        = ".github/workflows/verify-longhorn-v1-root-snapshot.yaml"
	// Review pins the original volume and point, then the durable replica,
	// node, address, disk and directory identities. No dispatch argument
	// supplies a host or file path.
	historicalRootLookup = "7f22cefc32d96cd84c113d5fcf56d2f896e3b397f901ff889b48cccd542cf8c2"
	historicalRootPlan   = "840c7541291d26f796140e186286b66e9071e8aebb0912953b8437d1b6644cad"
)

var errHistoricalRootProof = errors.New("retained Longhorn root snapshot digest is unverified")

type historicalRootTarget struct {
	Address string
	File    longhorninventory.HistoricalRoot
}

type historicalRootTargets struct {
	Copies                         [3]historicalRootTarget
	VolumeVersion, SnapshotVersion string
}

func historicalCommitment(values ...string) string {
	for _, value := range values {
		if value == "" || strings.ContainsAny(value, "\r\n") {
			return ""
		}
	}
	digest := sha256.Sum256([]byte(strings.Join(values, "\n") + "\n"))
	return hex.EncodeToString(digest[:])
}

func runHistoricalRootProof(getenv func(string) string) error {
	if getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errHistoricalRootProof
	}
	if err := authorizeWorkflowRef(getenv, verifyHistoricalRootOperation, historicalRootWorkflow); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Minute)
	defer cancel()
	c := client{run: detachedV1SourceReadCommand, context: "admin@prod"}
	producer := getenv("GITHUB_SHA")
	bind := func() (historicalRootTargets, error) {
		if err := sourceCurrent(ctx, c.run, producer); err != nil {
			return historicalRootTargets{}, errHistoricalRootProof
		}
		return c.historicalRootProofTargets(ctx, historicalRootLookup, historicalRootPlan)
	}
	connection, err := openInventoryTalosClient(ctx)
	if err != nil {
		return errHistoricalRootProof
	}
	read := func(target historicalRootTarget) (string, error) {
		native := longhorninventory.Native{API: connection.MachineClient, Target: target.Address}
		return native.HistoricalRootDigest(ctx, target.File)
	}
	digest, proofErr := compareHistoricalRootCopies(bind, read)
	if closeErr := connection.Close(); proofErr != nil || closeErr != nil {
		return errHistoricalRootProof
	}
	fmt.Printf("HISTORICAL_ROOT_DIGEST=VERIFIED bytes=%d copies=2 sha256=%s writes=0\n",
		longhorninventory.HistoricalRootBytes, digest)
	return nil
}

// Requalify all replicas after each byte stream. Two independent copies must
// agree before the workflow emits a digest.
func compareHistoricalRootCopies(bind func() (historicalRootTargets, error),
	read func(historicalRootTarget) (string, error)) (string, error) {
	targets, err := bind()
	if err != nil {
		return "", errHistoricalRootProof
	}
	var digest string
	for i, target := range targets.Copies[:2] {
		seen, err := read(target)
		if err != nil || !retentionDigest.MatchString(seen) || (i > 0 && digest != seen) {
			return "", errHistoricalRootProof
		}
		digest = seen
		if current, err := bind(); err != nil || current != targets {
			return "", errHistoricalRootProof
		}
	}
	return digest, nil
}

func (c client) historicalRootProofTargets(ctx context.Context, lookup, plan string) (historicalRootTargets, error) {
	const ns = "longhorn-system"
	if !retentionDigest.MatchString(lookup) || !retentionDigest.MatchString(plan) {
		return historicalRootTargets{}, errHistoricalRootProof
	}
	snapshots, err := c.list(ctx, "snapshots.longhorn.io", ns)
	if err != nil {
		return historicalRootTargets{}, err
	}
	var selected object
	for _, point := range snapshots {
		if historicalCommitment(historicalLookupFields(point)...) != lookup {
			continue
		}
		if selected != nil {
			return historicalRootTargets{}, errHistoricalRootProof
		}
		selected = point
	}
	fields := historicalLookupFields(selected)
	if !benchmarkDynamicVolume.MatchString(fields[0]) || !validDetachedV1SnapshotName(fields[1]) {
		return historicalRootTargets{}, errHistoricalRootProof
	}
	source, err := c.readDetachedV1SourceObjects(ctx, fields[0])
	if err != nil {
		return historicalRootTargets{}, err
	}
	engines, err := c.list(ctx, "engines.longhorn.io", ns)
	if err != nil {
		return historicalRootTargets{}, err
	}
	replicas, err := c.list(ctx, "replicas.longhorn.io", ns)
	if err != nil {
		return historicalRootTargets{}, err
	}
	nodes, err := c.list(ctx, "nodes", "")
	if err != nil {
		return historicalRootTargets{}, err
	}
	return bindHistoricalRootProof(source, engines, selected, replicas, nodes, plan)
}

func historicalLookupFields(point object) []string {
	return []string{text(point, "spec", "volume"), text(point, "metadata", "name"), text(point, "metadata", "uid")}
}

func bindHistoricalRootProof(source detachedV1SourceObjects, engines []object, snapshot object,
	replicas, nodes []object, plan string) (historicalRootTargets, error) {
	var targets historicalRootTargets
	fields := historicalLookupFields(snapshot)
	point, copies, err := planDetachedV1ReplicaSnapshot(source, engines, snapshot, fields[1], replicas, nodes)
	if err != nil || point.Encrypted || point.Layers != 1 || point.Bytes != longhorninventory.HistoricalRootBytes ||
		len(copies) != len(targets.Copies) || text(source.pv, "spec", "csi", "fsType") != "ext4" {
		return targets, errHistoricalRootProof
	}
	nodeByName, err := indexed(nodes)
	if err != nil {
		return targets, errHistoricalRootProof
	}
	created := text(snapshot, "status", "creationTime")
	targets.VolumeVersion = text(source.volume, "metadata", "resourceVersion")
	targets.SnapshotVersion = text(snapshot, "metadata", "resourceVersion")
	fields = append(fields, text(source.volume, "metadata", "uid"), created)
	addresses := map[string]bool{}
	for i, replica := range copies {
		directory := path.Base(replica.Path)
		address, err := workerPrivateAddress(nodeByName[replica.Node.Name])
		if err != nil || addresses[address] || path.Dir(replica.Path) != longhorninventory.ReplicaRoot {
			return historicalRootTargets{}, errHistoricalRootProof
		}
		addresses[address] = true
		fields = append(fields, replica.Replica.UID, replica.Node.UID, address, replica.Disk, directory)
		targets.Copies[i] = historicalRootTarget{Address: address, File: longhorninventory.HistoricalRoot{
			Directory: directory, Point: text(snapshot, "metadata", "name"), Created: created, Boot: replica.Boot,
		}}
	}
	if historicalCommitment(fields...) != plan {
		return historicalRootTargets{}, errHistoricalRootProof
	}
	return targets, nil
}

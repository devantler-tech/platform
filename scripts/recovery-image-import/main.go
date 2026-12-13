// recovery-image-import prepares OCI archives and imports them into a verified Talos target.
package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
	talos "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
)

var (
	targetPattern = regexp.MustCompile(`^dr-[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?$`)
	uidPattern    = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
	errApproval   = errors.New("unverified image import approval")
)

type permit struct {
	Architecture       string   `json:"architecture"`
	ExpiresAt          string   `json:"expires_at"`
	Generation         string   `json:"generation_sha256"`
	Images             []string `json:"image_refs"`
	NodeIP             string   `json:"node_ip"`
	NodeName           string   `json:"node_name"`
	NodeUID            string   `json:"node_uid"`
	NotBefore          string   `json:"not_before"`
	Operation          string   `json:"operation"`
	Schema             int      `json:"schema"`
	StoragePlanDigest  string   `json:"storage_plan_sha256,omitempty"`
	TalosCADigest      string   `json:"talos_ca_sha256"`
	TargetConfigDigest string   `json:"target_config_sha256"`
	TargetID           string   `json:"target_id"`
}

func digestBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func boundedFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit {
		return nil, errBundle
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errBundle
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errBundle
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) != info.Size() {
		return nil, errBundle
	}
	return raw, nil
}

func verifiedCatalog(directory, generation string) (catalog, error) {
	var result catalog
	var manifest struct {
		Platform struct {
			Closure string `json:"artifact_closure_sha256"`
		} `json:"platform"`
	}
	raw, err := boundedFile(filepath.Join(directory, "generation.json"), 16384)
	if err != nil || digestBytes(raw) != generation || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &manifest) != nil {
		return result, errBundle
	}
	raw, err = boundedFile(filepath.Join(directory, "platform-artifacts.json"), maxMetadata)
	if err != nil || digestBytes(raw) != manifest.Platform.Closure ||
		strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &result) != nil {
		return result, errBundle
	}
	return result, nil
}

func openMedia(directory string) (*os.Root, error) {
	for _, path := range []string{directory, filepath.Join(directory, "blobs"), filepath.Join(directory, "blobs", "sha256")} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return nil, errBundle
		}
	}
	return os.OpenRoot(filepath.Join(directory, "blobs", "sha256"))
}

func readKey(path string) (*rsa.PublicKey, error) {
	raw, err := boundedFile(path, 8192)
	if err != nil {
		return nil, errApproval
	}
	block, remaining := pem.Decode(raw)
	if block == nil || block.Type != "PUBLIC KEY" || strings.TrimSpace(string(remaining)) != "" {
		return nil, errApproval
	}
	public, err := x509.ParsePKIXPublicKey(block.Bytes)
	key, ok := public.(*rsa.PublicKey)
	if err != nil || !ok || key.N.BitLen() < 2048 {
		return nil, errApproval
	}
	return key, nil
}

func approvedPermit(path, signaturePath, approverPath, signerPath, generation string, now time.Time) (permit, time.Time, error) {
	var request permit
	var deadline time.Time
	raw, err := boundedFile(path, 8192)
	if err != nil || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &request) != nil {
		return request, deadline, errApproval
	}
	canonical, err := json.Marshal(request)
	if err != nil || string(canonical) != string(raw) {
		return request, deadline, errApproval
	}
	approver, err := readKey(approverPath)
	if err != nil {
		return request, deadline, err
	}
	signer, err := readKey(signerPath)
	if err != nil || approver.Equal(signer) {
		return request, deadline, errApproval
	}
	signature, err := boundedFile(signaturePath, 1024)
	sum := sha256.Sum256(raw)
	if err != nil || rsa.VerifyPSS(approver, crypto.SHA256, sum[:], signature, &rsa.PSSOptions{SaltLength: 32}) != nil {
		return request, deadline, errApproval
	}
	start, startErr := time.Parse(time.RFC3339, request.NotBefore)
	end, endErr := time.Parse(time.RFC3339, request.ExpiresAt)
	address, addrErr := netip.ParseAddr(request.NodeIP)
	if startErr != nil || endErr != nil || start.UTC().Format(time.RFC3339) != request.NotBefore ||
		end.UTC().Format(time.RFC3339) != request.ExpiresAt || now.Before(start) || !now.Before(end) ||
		end.Sub(start) > 4*time.Hour || addrErr != nil || address.String() != request.NodeIP ||
		!netip.MustParsePrefix("10.0.0.0/8").Contains(address) || !request.validSchema() ||
		request.Operation != "import_recovery_images" || request.Generation != generation ||
		!checksumPattern.MatchString(generation) || !checksumPattern.MatchString(request.TargetConfigDigest) ||
		!checksumPattern.MatchString(request.TalosCADigest) ||
		!targetPattern.MatchString(request.TargetID) || !uidPattern.MatchString(request.NodeUID) ||
		!strings.HasPrefix(request.NodeName, request.TargetID+"-") || len(request.Images) < 1 || len(request.Images) > 64 ||
		!slices.IsSorted(request.Images) || len(slices.Compact(slices.Clone(request.Images))) != len(request.Images) {
		return request, deadline, errApproval
	}
	return request, end, nil
}

func (p permit) validSchema() bool {
	return p.Schema == 1 && p.StoragePlanDigest == "" || p.Schema == 2 && checksumPattern.MatchString(p.StoragePlanDigest)
}

func readTalosConfig(path, target string) (*clientconfig.Context, error) {
	raw, err := boundedFile(path, 65536)
	if err != nil {
		return nil, errApproval
	}
	configuration, err := clientconfig.FromBytes(raw)
	if err != nil || configuration == nil {
		return nil, errApproval
	}
	selected := configuration.Contexts[target]
	if selected == nil || selected.ProxyURL != "" || selected.Cluster != "" ||
		selected.Auth.Basic != nil || selected.Auth.SideroV1 != nil || selected.CA == "" {
		return nil, errApproval
	}
	return &clientconfig.Context{CA: selected.CA, Crt: selected.Crt, Key: selected.Key}, nil
}

func credentials(selected *clientconfig.Context, now time.Time) ([]byte, *x509.Certificate, error) {
	cert, certErr := base64.StdEncoding.DecodeString(selected.Crt)
	key, keyErr := base64.StdEncoding.DecodeString(selected.Key)
	ca, caErr := base64.StdEncoding.DecodeString(selected.CA)
	if certErr != nil || keyErr != nil || caErr != nil {
		return nil, nil, errApproval
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil || pair.Leaf == nil || now.Before(pair.Leaf.NotBefore) || !now.Before(pair.Leaf.NotAfter) {
		return nil, nil, errApproval
	}
	return ca, pair.Leaf, nil
}

func directTalosConfig(path, target, caDigest string, now time.Time) (*clientconfig.Context, time.Time, error) {
	config, err := readTalosConfig(path, target)
	if err != nil {
		return nil, time.Time{}, errApproval
	}
	ca, leaf, err := credentials(config, now)
	if err != nil || digestBytes(ca) != caDigest || leaf.NotAfter.Sub(leaf.NotBefore) > 4*time.Hour {
		return nil, time.Time{}, errApproval
	}
	return config, leaf.NotAfter, nil
}

func run(args []string, output io.Writer) error {
	if len(args) == 5 && args[0] == "lease" {
		return lease(args[1], args[2], args[3], args[4], output)
	}
	if len(args) < 1 || args[0] == "bundle" && len(args) != 6 || args[0] == "import" && len(args) != 9 ||
		args[0] != "bundle" && args[0] != "import" {
		return errApproval
	}
	directory, generation, media := args[1], args[2], args[3]
	data, err := verifiedCatalog(directory, generation)
	if err != nil {
		return err
	}
	blobs, err := openMedia(media)
	if err != nil {
		return err
	}
	defer func() { _ = blobs.Close() }()
	if args[0] == "bundle" {
		bundle, err := newArchive(blobs, data, args[4], args[5])
		if err != nil {
			return err
		}
		return bundle.writeTo(output)
	}
	if os.Getenv("RECOVERY_IMAGE_IMPORT_APPROVED") != "yes" {
		return errApproval
	}
	now := time.Now()
	request, deadline, err := approvedPermit(args[4], args[5], args[6], args[7], generation, now)
	if err != nil {
		return err
	}
	archives := make([]*archive, 0, len(request.Images))
	for _, reference := range request.Images {
		image, err := newArchive(blobs, data, reference, request.Architecture)
		if err != nil {
			return err
		}
		archives = append(archives, image)
	}
	config, expiry, err := directTalosConfig(args[8], request.TargetID, request.TalosCADigest, time.Now())
	if err != nil {
		return err
	}
	if expiry.Before(deadline) {
		deadline = expiry
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return errApproval
	}
	target, err := talos.New(ctx, talos.WithConfigContext(config), talos.WithEndpoints(request.NodeIP))
	if err != nil {
		return errTarget
	}
	defer func() { _ = target.Close() }()
	if err := importArchives(talos.WithNode(ctx, request.NodeIP), target.ImageClient, archives); err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(map[string]any{
		"status": "target_images_cached", "generation_sha256": generation, "image_count": len(archives),
	})
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		// Native client errors can contain private endpoint or image details.
		fmt.Fprintln(os.Stderr, errClass(err))
		os.Exit(1)
	}
}

func errClass(err error) string {
	switch {
	case errors.Is(err, errApproval):
		return "RECOVERY_IMAGES=REFUSED stage=approval"
	case errors.Is(err, errTarget):
		return "RECOVERY_IMAGES=REFUSED stage=target"
	default:
		return "RECOVERY_IMAGES=REFUSED stage=media"
	}
}

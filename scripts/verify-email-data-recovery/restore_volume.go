package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
)

const (
	incomingMailVolume = ".mail-incoming"
	restoredMailVolume = "recovered-mail"
)

var (
	mailTransferDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
	kopiaSnapshotID    = regexp.MustCompile(`^[a-f0-9]{32}$`)
	errMailVolume      = errors.New("invalid or unavailable mail recovery volume")
)

type mailVolumeReceipt struct {
	Schema           int    `json:"schema"`
	GenerationSHA256 string `json:"generation_sha256"`
	KopiaSnapshotID  string `json:"kopia_snapshot_id"`
	StalwartVersion  string `json:"stalwart_version"`
}

func restoreMailboxVolume(ctx context.Context, mount, candidate, generation, kopia, helper string, handshake bool, input io.Reader, output io.Writer) int {
	stage := "volume_inputs"
	err := exec.CommandContext(ctx, "/usr/bin/mountpoint", "-q", "--", mount).Run()
	var receipt mailVolumeReceipt
	if err == nil {
		receipt, err = mailVolumeInputs(candidate, generation, kopia, helper)
	}
	var ready io.Writer
	if handshake {
		ready = output
	}
	if err == nil {
		stage, err = commitMailVolume(ctx, mount, receipt, func(dir string) error {
			return restoreVolumeFromKopia(ctx, candidate, generation, kopia, helper, dir, input, ready)
		}, verifyNativeMailVolume)
	}
	if err != nil {
		// Network, filesystem, and message details stay within the worker.
		_, _ = fmt.Fprintln(output, "RECOVERY_MAIL=REFUSED stage="+stage)
		return 2
	}
	if _, err := fmt.Fprintln(output, "RECOVERY_MAIL=TARGET_MAILBOX_READ"); err != nil {
		return 2
	}
	return 0
}

// Verify the approved generation and exact helpers again inside the workload.
// The native Kopia helper also opens the candidate's archive by its bound digest.
func mailVolumeInputs(candidate, generation, kopia, helper string) (mailVolumeReceipt, error) {
	var receipt mailVolumeReceipt
	var manifest struct {
		Schema   int `json:"schema"`
		Platform struct {
			Catalog string `json:"artifact_closure_sha256"`
			Version string `json:"stalwart_version"`
		} `json:"platform"`
		Mail struct {
			Snapshot string `json:"snapshot_id"`
		} `json:"mail"`
	}
	if !filepath.IsAbs(candidate) || !mailTransferDigest.MatchString(generation) ||
		readMailVolumeJSON(filepath.Join(candidate, "generation.json"), generation, 16384, &manifest) != nil ||
		manifest.Schema != 1 || manifest.Platform.Version != "1.2.1" || !kopiaSnapshotID.MatchString(manifest.Mail.Snapshot) {
		return receipt, errMailVolume
	}
	var catalog struct {
		Artifacts []struct {
			Kind   string `json:"kind"`
			Name   string `json:"name"`
			Digest string `json:"sha256"`
		} `json:"artifacts"`
	}
	if err := readMailVolumeJSON(filepath.Join(candidate, "platform-artifacts.json"), manifest.Platform.Catalog, 2097152, &catalog); err != nil {
		return receipt, err
	}
	for name, binary := range map[string]string{"kopia": kopia, "restore-recovery-kopia": helper} {
		var expected string
		for _, artifact := range catalog.Artifacts {
			if artifact.Kind == "tool" && artifact.Name == name {
				if expected != "" || !mailTransferDigest.MatchString(artifact.Digest) {
					return receipt, errMailVolume
				}
				expected = artifact.Digest
			}
		}
		info, err := os.Lstat(binary)
		if !filepath.IsAbs(binary) || expected == "" || err != nil || !info.Mode().IsRegular() ||
			info.Size() > 128<<20 || info.Mode().Perm()&0111 == 0 {
			return receipt, errMailVolume
		}
		file, err := os.Open(binary)
		if err != nil {
			return receipt, err
		}
		hash := sha256.New()
		_, copyErr := io.Copy(hash, file)
		if file.Close() != nil || copyErr != nil || hex.EncodeToString(hash.Sum(nil)) != expected {
			return receipt, errMailVolume
		}
	}
	return mailVolumeReceipt{1, generation, manifest.Mail.Snapshot, manifest.Platform.Version}, nil
}

func readMailVolumeJSON(name, digest string, maximum int64, destination any) error {
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maximum {
		return errMailVolume
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	actual := sha256.Sum256(data)
	if hex.EncodeToString(actual[:]) != digest {
		return errMailVolume
	}
	return json.Unmarshal(data, destination)
}

func restoreVolumeFromKopia(ctx context.Context, candidate, generation, kopia, helper, target string, input io.Reader, ready io.Writer) error {
	tmp := os.TempDir()
	filesystem, err := exec.CommandContext(ctx, "/usr/bin/stat", "-f", "-c", "%T", "--", tmp).Output()
	swaps, swapsErr := os.ReadFile("/proc/swaps")
	core, coreErr := os.ReadFile("/proc/sys/kernel/core_pattern")
	if err != nil || string(filesystem) != "tmpfs\n" || swapsErr != nil || len(bytes.Split(bytes.TrimSpace(swaps), []byte("\n"))) != 1 ||
		!bytes.HasPrefix(swaps, []byte("Filename")) || coreErr != nil || len(core) == 0 || core[0] == '|' ||
		syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}) != nil {
		return errMailVolume
	}
	if ready != nil {
		if _, err := fmt.Fprintln(ready, "RECOVERY_MAIL=READY_FOR_STDIN"); err != nil {
			return err
		}
	}
	password, err := io.ReadAll(io.LimitReader(input, 4097))
	defer clear(password)
	if err != nil || len(password) == 0 || len(password) > 4096 || bytes.ContainsAny(password, "\x00\r\n") {
		return errMailVolume
	}
	work, err := os.MkdirTemp(tmp, "kopia-volume.")
	if err != nil {
		return err
	}
	passFile := filepath.Join(work, "password")
	if err := os.WriteFile(passFile, password, 0600); err != nil {
		return errors.Join(err, os.RemoveAll(work))
	}
	clear(password)
	// Wait for the native helper and its Kopia child before removing their
	// workspace. The workload deadline is the outer process-group boundary.
	command := exec.Command(helper, kopia, candidate, generation, passFile, work, target)
	command.Dir = work
	command.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + work, "TMPDIR=" + work}
	result, commandErr := command.Output()
	cleanupErr := os.RemoveAll(work)
	if commandErr != nil || ctx.Err() != nil || string(result) != "RECOVERY_KOPIA=RESTORED_BYTES\n" {
		return errors.Join(errMailVolume, cleanupErr)
	}
	return cleanupErr
}

// Publish the recovered store only after native Kopia restore, authenticated
// mailbox readback, and clean shutdown. The fixed directory excludes a second
// writer. A previous publication or an interrupted write holds the volume.
func commitMailVolume(ctx context.Context, mount string, receipt mailVolumeReceipt, restore func(string) error, verify func(context.Context, string) error) (stage string, err error) {
	if !filepath.IsAbs(mount) || mount == "/" {
		return "volume_inputs", errMailVolume
	}
	resolved, err := filepath.EvalSymlinks(mount)
	if err != nil || resolved != mount {
		return "volume_inputs", errMailVolume
	}
	volume, err := os.OpenRoot(mount)
	if err != nil {
		return "volume_inputs", err
	}
	defer func() { _ = volume.Close() }()
	if _, err := volume.Lstat(restoredMailVolume); !errors.Is(err, os.ErrNotExist) {
		return "volume_occupied", errMailVolume
	}
	if err := volume.Mkdir(incomingMailVolume, 0700); err != nil {
		return "volume_occupied", err
	}
	committed := false
	defer func() {
		if !committed {
			if cleanupErr := volume.RemoveAll(incomingMailVolume); cleanupErr != nil {
				stage, err = "volume_cleanup", cleanupErr
			}
		}
	}()
	target := filepath.Join(mount, incomingMailVolume)
	if err := restore(target); err != nil {
		return "volume_kopia", err
	}
	if err := fs.WalkDir(volume.FS(), incomingMailVolume+"/mail", func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && !entry.Type().IsRegular() {
			return errMailVolume
		}
		return err
	}); err != nil {
		return "volume_readback", err
	}
	if err := verify(ctx, filepath.Join(target, "mail")); err != nil {
		return "volume_readback", err
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return "volume_commit", err
	}
	receiptFile, err := volume.OpenFile(incomingMailVolume+"/receipt.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "volume_commit", err
	}
	_, writeErr := receiptFile.Write(data)
	if err := errors.Join(writeErr, receiptFile.Close()); err != nil {
		return "volume_commit", err
	}
	if err := flushMailVolume(ctx, mount); err != nil {
		return "volume_commit", err
	}
	if _, err := volume.Lstat(restoredMailVolume); !errors.Is(err, os.ErrNotExist) {
		return "volume_occupied", errMailVolume
	}
	if err := volume.Rename(incomingMailVolume, restoredMailVolume); err != nil {
		return "volume_commit", err
	}
	committed = true
	if err := flushMailVolume(ctx, mount); err != nil {
		return "volume_commit", err
	}
	return "", nil
}

func flushMailVolume(ctx context.Context, mount string) error {
	return exec.CommandContext(ctx, "/usr/bin/sync", "-f", "--", mount).Run()
}

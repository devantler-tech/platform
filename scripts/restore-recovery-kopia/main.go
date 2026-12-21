// restore-recovery-kopia opens a closed Kopia archive and stages exactly the
// snapshot named by the admitted Velero receipt for an isolated mail reader.
package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

var (
	hashPattern     = regexp.MustCompile(`^[a-f0-9]{64}$`)
	manifestPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
	objectPattern   = regexp.MustCompile(`^(I{1,255}|Z)?[g-z]?([a-f0-9]{2}){16,32}$`)
	errRecovery     = errors.New("invalid or unavailable recovery input")
)

type generationMail struct {
	ArchiveSHA string `json:"archive_sha256"`
	SnapshotID string `json:"snapshot_id"`
}

func main() {
	if len(os.Args) != 7 {
		fmt.Fprintln(os.Stderr, "RECOVERY_KOPIA=REFUSED stage=arguments")
		os.Exit(2)
	}
	stage, err := restore(os.Args[1], os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6])
	if err != nil {
		// Parser and provider errors can contain credential-bearing paths and
		// recovered metadata. Return only the worker's fixed stage vocabulary.
		fmt.Fprintln(os.Stderr, "RECOVERY_KOPIA=REFUSED stage="+stage)
		os.Exit(1)
	}
	fmt.Println("RECOVERY_KOPIA=RESTORED_BYTES")
}

func restore(kopia, candidate, generation, passwordFile, volatile, encryptedStage string) (stage string, resultErr error) {
	if !hashPattern.MatchString(generation) || !filepath.IsAbs(kopia) ||
		!privateDir(candidate) || !privateDir(volatile) || !privateDir(encryptedStage) || !onTmpfs(volatile) ||
		containsPath(candidate, encryptedStage) || containsPath(encryptedStage, candidate) {
		return "inputs", errRecovery
	}
	destination := filepath.Join(encryptedStage, "mail")
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		return "destination", errRecovery
	}
	relative, err := filepath.Rel(volatile, passwordFile)
	if err != nil || relative == "." || !filepath.IsLocal(relative) {
		return "inputs", errRecovery
	}
	mail, err := admittedMail(candidate, generation)
	if err != nil {
		return "manifest", err
	}
	secretRoot, err := os.OpenRoot(volatile)
	if err != nil {
		return "inputs", err
	}
	defer func() { _ = secretRoot.Close() }()
	password, err := privatePassword(secretRoot, relative)
	if err != nil {
		return "password", err
	}
	defer clear(password)
	work, err := os.MkdirTemp(volatile, "kopia.")
	if err != nil {
		return "workspace", err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil && resultErr == nil {
			stage, resultErr = "cleanup", err
		}
	}()
	repository, err := os.MkdirTemp(encryptedStage, ".kopia-repository.")
	if err != nil {
		return "workspace", err
	}
	defer func() {
		if err := os.RemoveAll(repository); err != nil && resultErr == nil {
			stage, resultErr = "cleanup", err
		}
	}()
	if err := extractRepository(filepath.Join(candidate, "kopia-repository.tar"), repository, mail.ArchiveSHA); err != nil {
		return "archive", err
	}

	run := func(out io.Writer, args ...string) error {
		flags := []string{"--config-file", filepath.Join(work, "repo.config"), "--log-dir", filepath.Join(work, "logs"), "--no-persist-credentials"}
		cmd := exec.Command(kopia, append(flags, args...)...)
		cmd.Dir = work
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "HOME=" + work, "TMPDIR=" + work, "KOPIA_PASSWORD=" + string(password)}
		cmd.Stdout = out
		return cmd.Run()
	}
	if err := run(io.Discard, "repository", "connect", "filesystem", "--path="+repository, "--readonly",
		"--no-check-for-updates", "--no-enable-actions", "--cache-directory="+filepath.Join(work, "cache")); err != nil {
		return "repository", err
	}
	list := &boundedBuffer{max: 64 << 20}
	if err := run(list, "snapshot", "list", "--all", "--json", "--manifest-id", "--no-retention", "--show-identical"); err != nil {
		return "snapshot", err
	}
	object, err := snapshotRoot(list.Bytes(), mail.SnapshotID)
	if err != nil {
		return "snapshot", err
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return "destination", err
	}
	// No pre-existing destination can be replaced. On failure discard only
	// the directory this invocation created under the worker's private mount.
	if err := run(io.Discard, "snapshot", "restore", "--write-files-atomically", object, destination); err != nil {
		if removeErr := os.RemoveAll(destination); removeErr != nil {
			return "cleanup", removeErr
		}
		return "restore", err
	}
	return "", nil
}

func privateDir(name string) bool {
	info, err := os.Lstat(name)
	if err != nil || !filepath.IsAbs(name) || !info.IsDir() || info.Mode().Perm() != 0700 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	physical, err := filepath.EvalSymlinks(name)
	return ok && stat.Uid == uint32(os.Geteuid()) && err == nil && physical == name
}

func containsPath(parent, name string) bool {
	relative, err := filepath.Rel(parent, name)
	return err == nil && filepath.IsLocal(relative)
}

func onTmpfs(name string) bool {
	b, err := exec.Command("stat", "-f", "-c", "%T", "--", name).Output()
	return err == nil && string(b) == "tmpfs\n"
}

func admittedMail(dir, expected string) (generationMail, error) {
	var m struct {
		Schema int            `json:"schema"`
		Mail   generationMail `json:"mail"`
	}
	f, err := os.Open(filepath.Join(dir, "generation.json"))
	if err != nil {
		return m.Mail, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil || len(b) > 16384 {
		return m.Mail, errRecovery
	}
	got := sha256.Sum256(b)
	if hex.EncodeToString(got[:]) != expected || json.Unmarshal(b, &m) != nil || m.Schema != 1 ||
		!hashPattern.MatchString(m.Mail.ArchiveSHA) || !manifestPattern.MatchString(m.Mail.SnapshotID) {
		return m.Mail, errRecovery
	}
	return m.Mail, nil
}

func privatePassword(root *os.Root, name string) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errRecovery
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(data) == 0 || len(data) > 4096 || bytes.ContainsAny(data, "\x00\r\n") {
		clear(data)
		return nil, errRecovery
	}
	return data, nil
}

type boundedBuffer struct {
	data bytes.Buffer
	max  int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.max-b.data.Len() {
		return 0, errRecovery
	}
	return b.data.Write(p)
}

func (b *boundedBuffer) Bytes() []byte { return b.data.Bytes() }

func snapshotRoot(b []byte, id string) (string, error) {
	var snaps []struct {
		ID         string `json:"id"`
		Incomplete string `json:"incomplete"`
		Root       struct {
			Object string `json:"obj"`
			Type   string `json:"type"`
		} `json:"rootEntry"`
	}
	if json.Unmarshal(b, &snaps) != nil {
		return "", errRecovery
	}
	var object string
	for _, snap := range snaps {
		if snap.ID != id {
			continue
		}
		if object != "" || snap.Incomplete != "" || snap.Root.Type != "d" || !objectPattern.MatchString(snap.Root.Object) {
			return "", errRecovery
		}
		object = snap.Root.Object
	}
	if object == "" {
		return "", errRecovery
	}
	return object, nil
}

func extractRepository(archive, destination, expected string) error {
	info, err := os.Lstat(archive)
	if err != nil || !info.Mode().IsRegular() {
		return errRecovery
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	hasher := sha256.New()
	stream := io.TeeReader(f, hasher)
	reader := tar.NewReader(stream)
	for {
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
		if name == "." && h.Typeflag == tar.TypeDir {
			continue
		}
		if !filepath.IsLocal(name) || path.Clean(name) != name || name == "." {
			return errRecovery
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := unpackBlob(root, name, reader); err != nil {
				return err
			}
		default:
			return errRecovery
		}
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return err
	}
	if hex.EncodeToString(hasher.Sum(nil)) != expected {
		return errRecovery
	}
	return nil
}

func unpackBlob(root *os.Root, name string, reader io.Reader) error {
	if err := root.MkdirAll(path.Dir(name), 0700); err != nil {
		return err
	}
	out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, reader)
	return errors.Join(copyErr, out.Close())
}

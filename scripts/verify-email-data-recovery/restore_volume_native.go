package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const restoredMailboxEndpoint = "http://127.0.0.1:8080"

func verifyNativeMailVolume(ctx context.Context, store string) (resultErr error) {
	marker := filepath.Join(store, ".private-mail-store-generation")
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 2 {
		return errMailVolume
	}
	mark, err := os.ReadFile(marker)
	if err != nil || (string(mark) != "1" && string(mark) != "1\n") {
		return errMailVolume
	}
	data := filepath.Join(store, "data")
	info, err = os.Lstat(data)
	if err != nil || !info.IsDir() {
		return errMailVolume
	}

	work, err := os.MkdirTemp("", "recovery-reader.")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil && resultErr == nil {
			resultErr = errMailVolume
		}
	}()
	config := filepath.Join(work, "config.json")
	settings, err := json.Marshal(object{"@type": "RocksDb", "path": data, "bufferSize": 33554432, "cacheSize": 33554432})
	if err != nil {
		return err
	}
	if err := os.WriteFile(config, settings, 0600); err != nil {
		return err
	}
	password, err := randomRecoveryValue()
	if err != nil {
		return err
	}
	server := exec.Command("/usr/local/bin/stalwart", "--config", config)
	server.Dir = work
	server.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + work, "TMPDIR=" + work,
		"STALWART_RECOVERY_MODE=1", "STALWART_RECOVERY_MODE_PORT=8080", "STALWART_RECOVERY_MODE_BIND=127.0.0.1",
		"STALWART_RECOVERY_ADMIN=restore:" + password}
	if err := server.Start(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	exited := make(chan error, 1)
	go func() {
		exited <- server.Wait()
		cancel()
	}()
	proofErr := errMailVolume
	if awaitPrivateMailListener(ctx) && readRestoredMailbox(ctx, restoredMailboxEndpoint, strings.NewReader(password), io.Discard) == 0 {
		proofErr = nil
	}
	return errors.Join(proofErr, stopNativeMailReader(server.Process, exited))
}

// Refuse a wildcard or IPv6 listener on the recovery port before sending the
// ephemeral Basic auth password even inside the isolated workload.
func awaitPrivateMailListener(ctx context.Context) bool {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		ipv4, err := os.ReadFile("/proc/net/tcp")
		if err != nil {
			return false
		}
		ipv6, err := os.ReadFile("/proc/net/tcp6")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false
		}
		found := false
		for row := range strings.SplitSeq(string(ipv4)+"\n"+string(ipv6), "\n") {
			fields := strings.Fields(row)
			if len(fields) >= 4 && fields[3] == "0A" && strings.HasSuffix(fields[1], ":1F90") {
				if found || fields[1] != "0100007F:1F90" {
					return false
				}
				found = true
			}
		}
		if found {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}

func stopNativeMailReader(process *os.Process, exited <-chan error) error {
	if err := process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return errors.Join(err, killNativeMailReader(process, exited))
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case err := <-exited:
		return err
	case <-timer.C:
		return errors.Join(errMailVolume, killNativeMailReader(process, exited))
	}
}

func killNativeMailReader(process *os.Process, exited <-chan error) error {
	if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return <-exited
}

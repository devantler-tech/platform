package main

import (
	"errors"
	"os"
	"syscall"
)

func checkReceiptDirectory(dir *os.File) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	owner, hasOwner := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm() != 0700 || !hasOwner || int(owner.Uid) != os.Geteuid() {
		return errors.New("receipt directory must be private and owned by the gate")
	}
	return nil
}

// An existing marker always consumes the slot. An interrupted write leaves
// its marker in place so the inference cannot be attempted again.
func saveCanaryRecord(root *os.Root, name string, data []byte) (err error) {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	if err := checkReceiptDirectory(dir); err != nil {
		return err
	}
	marker, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := marker.Write(data)
	if err := errors.Join(writeErr, marker.Sync(), marker.Close()); err != nil {
		return err
	}
	return dir.Sync()
}

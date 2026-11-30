package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// A 1.x server damages a 0.16 store by opening it. This file beside the store says
// that 1.x made it. A 0.16 store has none.
const (
	storeGenerationMarker = ".private-mail-store-generation"
	storeGenerationV1     = "1\n"
)

// verifyStoreGeneration refuses the other generation's store before a server opens
// it, and marks an empty volume for 1.x.
func verifyStoreGeneration(dataDir string, profile runtimeSchema) error {
	marker := filepath.Join(dataDir, storeGenerationMarker)
	info, err := os.Lstat(marker)
	if errors.Is(err, fs.ErrNotExist) {
		if !profile.v1 {
			return nil
		}
		if _, err = os.Lstat(filepath.Join(dataDir, "data")); !errors.Is(err, fs.ErrNotExist) {
			return errConfiguration
		}
		return writeStoreGeneration(marker, storeGenerationV1)
	}
	if err != nil || !profile.v1 || !info.Mode().IsRegular() {
		return errConfiguration
	}
	content, err := os.ReadFile(marker)
	if err != nil || string(content) != storeGenerationV1 {
		return errConfiguration
	}
	return nil
}

// writeStoreGeneration has the marker on the disk before a server can start.
func writeStoreGeneration(marker, generation string) error {
	file, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errConfiguration
	}
	_, err = file.WriteString(generation)
	if errors.Join(err, file.Sync(), file.Close()) != nil {
		return errConfiguration
	}
	return nil
}

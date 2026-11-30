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
		_, err = writeStoreGeneration(marker, storeGenerationV1)
		return err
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

// verifyMigrated refuses, where the deployment asks for a migrated store, every volume
// without a finished one: without it the 1.x setup marks an empty volume as its own.
func verifyMigrated(dataDir string, profile runtimeSchema, required bool) error {
	if !required {
		return nil
	}
	generation, err := markerIn(dataDir, storeGenerationMarker)
	if err != nil || !profile.v1 || generation != storeGenerationV1 {
		return errConfiguration
	}
	if info, err := os.Lstat(filepath.Join(dataDir, "data")); err != nil || !info.IsDir() {
		return errConfiguration
	}
	return nil
}

// writeStoreGeneration has the marker on the disk before a server can start. It never
// replaces one. A marker that it created can be there although it failed.
func writeStoreGeneration(marker, generation string) (created bool, result error) {
	file, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, errConfiguration
	}
	_, err = file.WriteString(generation)
	if errors.Join(err, file.Sync(), file.Close()) != nil {
		return true, errConfiguration
	}
	return true, nil
}

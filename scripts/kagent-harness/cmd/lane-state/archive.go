package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func writeArchive(workspace, destination string) ([sha256.Size]byte, error) {
	return writeArchiveWithPrefix(workspace, destination, nil)
}

// writeArchiveWithPrefix writes the checkpoint envelope without putting it in the tar digest.
func writeArchiveWithPrefix(workspace, destination string, prefix []byte) ([sha256.Size]byte, error) {
	file, err := os.Create(destination)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	if _, err := file.Write(prefix); err != nil {
		return [sha256.Size]byte{}, errors.Join(err, file.Close())
	}
	hash := sha256.New()
	writer := tar.NewWriter(io.MultiWriter(file, hash))
	root, err := os.OpenRoot(workspace)
	if err == nil {
		err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || name == "." {
				return walkErr
			}
			if err := checkStateEntry(name); err != nil {
				return err
			}
			if entry.IsDir() {
				return writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0700})
			}
			if !entry.Type().IsRegular() {
				return errors.New("state can contain only regular files and directories")
			}
			return writeFile(writer, root, name)
		})
		err = errors.Join(err, root.Close())
	}
	if err = errors.Join(err, writer.Close(), file.Close()); err != nil {
		return [sha256.Size]byte{}, err
	}
	var digest [sha256.Size]byte
	copy(digest[:], hash.Sum(nil))
	return digest, nil
}

// checkStateEntry refuses a top-level .claude. The state folder is added to Claude
// Code with --add-dir, which loads that folder's skills, commands, agents and plugin
// settings, so state holding one would configure every later run of the role.
func checkStateEntry(name string) error {
	if name == ".claude" || strings.HasPrefix(name, ".claude/") {
		return errors.New("state cannot contain .claude: Claude Code would load it as configuration")
	}
	return nil
}

func writeFile(writer *tar.Writer, root *os.Root, name string) (err error) {
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("state changed into a non-regular file")
	}
	if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0600, Size: info.Size()}); err != nil {
		return err
	}
	_, err = io.CopyN(writer, file, info.Size())
	return err
}

func restoreArchive(workspace string, stream io.Reader) (err error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	var trailer archiveTrailer
	reader := tar.NewReader(io.TeeReader(stream, &trailer))
	for {
		previous := trailer.total
		entry, err := reader.Next()
		if err == io.EOF {
			return trailer.checkEnd(stream, previous)
		}
		if err != nil {
			return err
		}
		if !fs.ValidPath(entry.Name) || entry.Name == "." || !filepath.IsLocal(entry.Name) {
			return errors.New("state archive contains an invalid entry path")
		}
		if err := checkStateEntry(entry.Name); err != nil {
			return err
		}
		switch entry.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(entry.Name, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := root.MkdirAll(path.Dir(entry.Name), 0700); err != nil {
				return err
			}
			file, err := root.OpenFile(entry.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(file, reader)
			if err := errors.Join(err, file.Close()); err != nil {
				return err
			}
		default:
			return errors.New("state archive contains a link or other unsupported entry")
		}
	}
}

type archiveTrailer struct {
	blocks [1024]byte
	length int
	total  int64
}

func (t *archiveTrailer) Write(input []byte) (int, error) {
	length := len(input)
	t.total += int64(length)
	if length >= len(t.blocks) {
		copy(t.blocks[:], input[length-len(t.blocks):])
		t.length = len(t.blocks)
		return length, nil
	}
	if excess := t.length + length - len(t.blocks); excess > 0 {
		copy(t.blocks[:], t.blocks[excess:t.length])
		t.length -= excess
	}
	t.length += copy(t.blocks[t.length:], input)
	return length, nil
}

func (t *archiveTrailer) checkEnd(stream io.Reader, previous int64) error {
	var padding [1024]byte
	if t.total-previous < int64(len(t.blocks)) || !bytes.Equal(t.blocks[:], padding[:]) {
		return errors.New("state archive is missing its end marker")
	}
	var trailing [1]byte
	n, err := io.ReadFull(stream, trailing[:])
	if n != 0 || err != io.EOF {
		return errors.New("state archive did not end after its marker")
	}
	return nil
}

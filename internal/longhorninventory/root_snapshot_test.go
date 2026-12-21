package longhorninventory

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"testing"

	common "github.com/siderolabs/talos/pkg/machinery/api/common"
	machine "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
)

type historicalFilesFixture struct {
	fileAPI
	copyFile func(context.Context, *machine.CopyRequest) (grpc.ServerStreamingClient[common.Data], error)
}

func (a historicalFilesFixture) Copy(ctx context.Context, req *machine.CopyRequest,
	_ ...grpc.CallOption) (grpc.ServerStreamingClient[common.Data], error) {
	return a.copyFile(ctx, req)
}

func TestHistoricalRootDigestRequiresExactIndependentFileEvidence(t *testing.T) {
	const created = "2026-06-17T01:02:03Z"
	const boot = "730f67f6-ecf4-4a80-aa2d-0c44ee807d19"
	root := HistoricalRoot{Directory: "pvc-421852ca-547b-4fd1-b59f-88594313832e-bc1234",
		Point: "snapshot-e7f1a32b-3870-4ce8-a32b-923da6836942", Created: created, Boot: boot}
	image := "volume-snap-" + root.Point + ".img"
	directory := path.Join(ReplicaRoot, root.Directory)
	content := []byte{1, 0, 0, 4, 5}
	pointMeta := []byte(fmt.Sprintf(`{"Created":%q,"Parent":"","UserCreated":true,"Removed":false}`, created))
	volumeMeta := []byte(`{"Size":5,"SectorSize":512,"BackingFilePath":"","Encrypted":false,"Rebuilding":false}`)
	for _, trial := range []struct {
		name        string
		member      string
		symlink     bool
		extraMember bool
		archiveTail []byte
		changeMeta  bool
		wrongSize   bool
		stage       bool
		held        bool
	}{
		{name: "stable", member: image},
		{name: "stable staged stream", member: image, stage: true},
		{name: "wrong member", member: "different.img", held: true},
		{name: "extra member", member: image, extraMember: true, held: true},
		{name: "trailing archive data", member: image, archiveTail: []byte{1}, held: true},
		{name: "changed metadata", member: image, changeMeta: true, held: true},
		{name: "staged stream with changed metadata", member: image, changeMeta: true, stage: true, held: true},
		{name: "symlink", member: image, symlink: true, held: true},
		{name: "wrong native size", member: image, wrongSize: true, held: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			archives := 0
			api := historicalFilesFixture{fileAPI: fileAPI{
				list: func(_ context.Context, req *machine.ListRequest) (grpc.ServerStreamingClient[machine.FileInfo], error) {
					if req.Root != directory || req.RecursionDepth != 1 {
						t.Fatalf("unexpected directory read: %s", req.Root)
					}
					entries := []*machine.FileInfo{
						{Name: directory, RelativeName: ".", Mode: uint32(os.ModeDir | 0700), IsDir: true},
						{Name: path.Join(directory, image), RelativeName: image, Size: int64(len(content)), Mode: 0600},
						{Name: path.Join(directory, image+".meta"), RelativeName: image + ".meta", Size: int64(len(pointMeta)), Mode: 0600},
						{Name: path.Join(directory, "volume.meta"), RelativeName: "volume.meta", Size: int64(len(volumeMeta)), Mode: 0600},
					}
					if trial.symlink {
						entries[1].Link = "/different/source"
					}
					if trial.wrongSize {
						entries[1].Size++
					}
					return &fileStream{items: entries, err: io.EOF}, nil
				},
				read: func(_ context.Context, req *machine.ReadRequest) (grpc.ServerStreamingClient[common.Data], error) {
					var body []byte
					switch req.Path {
					case "/proc/sys/kernel/random/boot_id":
						body = []byte(boot + "\n")
					case path.Join(directory, image+".meta"):
						body = pointMeta
						if trial.changeMeta && archives > 0 {
							body = bytes.Replace(pointMeta, []byte(`"Removed":false`), []byte(`"Removed":true `), 1)
						}
					case path.Join(directory, "volume.meta"):
						body = volumeMeta
					default:
						t.Fatalf("unexpected byte stream: %s", req.Path)
					}
					return &dataStream{items: []*common.Data{{Bytes: body}}, err: io.EOF}, nil
				},
			}, copyFile: func(_ context.Context, req *machine.CopyRequest) (grpc.ServerStreamingClient[common.Data], error) {
				if req.RootPath != path.Join(directory, image) {
					t.Fatalf("unexpected archive: %s", req.RootPath)
				}
				archives++
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				tarball := tar.NewWriter(gz)
				write := func(name string) {
					t.Helper()
					if err := tarball.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len(content))}); err != nil {
						t.Fatal(err)
					}
					if _, err := tarball.Write(content); err != nil {
						t.Fatal(err)
					}
				}
				write(trial.member)
				if trial.extraMember {
					write("extra")
				}
				if err := tarball.Close(); err != nil {
					t.Fatal(err)
				}
				if err := gz.Close(); err != nil {
					t.Fatal(err)
				}
				buf.Write(trial.archiveTail)
				body := buf.Bytes()
				return &dataStream{items: []*common.Data{{Bytes: body[:8]}, {Bytes: body[8:]}}, err: io.EOF}, nil
			}}
			native := Native{API: api, Target: "10.0.0.4"}
			var stage bytes.Buffer
			var got string
			var err error
			if trial.stage {
				got, err = native.readHistoricalRoot(context.Background(), root, int64(len(content)), &stage)
				if !bytes.Equal(stage.Bytes(), content) {
					t.Fatal("staging did not receive the exact logical image")
				}
			} else {
				got, err = native.historicalRootDigest(context.Background(), root, int64(len(content)))
			}
			sum := sha256.Sum256(content)
			if trial.held {
				if err == nil || got != "" {
					t.Fatal("unsafe observation produced a digest")
				}
				if (trial.symlink || trial.wrongSize) && archives != 0 {
					t.Fatal("read an archive after rejecting file metadata")
				}
			} else if err != nil || got != hex.EncodeToString(sum[:]) || archives != 1 {
				t.Fatalf("expected one complete archive result: %s %v", got, err)
			}
		})
	}
}

package longhorninventory

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	common "github.com/siderolabs/talos/pkg/machinery/api/common"
	machine "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

const (
	// HistoricalRootBytes is the logical size of the selected unencrypted pilot.
	HistoricalRootBytes int64 = 2 << 30
	rootMetadataMax     int64 = 16 << 10
	rootCompressedMax   int64 = 256 << 20
)

var errHistoricalRoot = errors.New("retained root snapshot file evidence is unverified")
var historicalDirectory = regexp.MustCompile("^pvc-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}-[0-9a-f]+$")
var historicalPoint = regexp.MustCompile("^snapshot-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")

// HistoricalRoot identifies an already authorized stopped replica of the
// selected point. Directory is a basename within ReplicaRoot.
type HistoricalRoot struct {
	Directory, Point, Created, Boot string
}

// HistoricalRootDigest hashes the exact root snapshot on one replica. Only a
// digest leaves the reader. Both metadata files and the native boot identity
// must remain stable around the bounded file read.
func (n Native) HistoricalRootDigest(ctx context.Context, root HistoricalRoot) (string, error) {
	return n.historicalRootDigest(ctx, root, HistoricalRootBytes)
}

// StageHistoricalRoot streams the exact image to an already isolated staging
// destination. The caller must wait for the digest and a successful return
// before publishing, since a failed stream may have delivered partial bytes.
func (n Native) StageHistoricalRoot(ctx context.Context, root HistoricalRoot, stage io.Writer) (string, error) {
	if stage == nil {
		return "", errHistoricalRoot
	}
	return n.readHistoricalRoot(ctx, root, HistoricalRootBytes, stage)
}

func (n Native) historicalRootDigest(ctx context.Context, root HistoricalRoot, imageBytes int64) (string, error) {
	return n.readHistoricalRoot(ctx, root, imageBytes, io.Discard)
}

func (n Native) readHistoricalRoot(ctx context.Context, root HistoricalRoot, imageBytes int64, stage io.Writer) (string, error) {
	_, timeErr := time.Parse(time.RFC3339Nano, root.Created)
	if !historicalDirectory.MatchString(root.Directory) || !historicalPoint.MatchString(root.Point) ||
		!bootFormat.MatchString(root.Boot+"\n") || timeErr != nil {
		return "", errHistoricalRoot
	}
	dir := path.Join(ReplicaRoot, root.Directory)
	image := "volume-snap-" + root.Point + ".img"
	before, err := n.readHistoricalMetadata(ctx, root, image, imageBytes)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	if err := n.readHistoricalArchive(ctx, path.Join(dir, image), imageBytes, io.MultiWriter(hash, stage)); err != nil {
		return "", err
	}
	after, err := n.readHistoricalMetadata(ctx, root, image, imageBytes)
	if err != nil || after != before {
		return "", errHistoricalRoot
	}
	boot, err := n.BootID(ctx)
	if err != nil || boot != root.Boot {
		return "", errHistoricalRoot
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

type rootFileStamp struct {
	Mode, UID, GID uint32
	Size, Modified int64
}

type historicalMetadata struct {
	Files      [3]rootFileStamp
	PointHash  [32]byte
	VolumeHash [32]byte
}

func (n Native) readHistoricalMetadata(ctx context.Context, root HistoricalRoot, image string,
	imageBytes int64) (historicalMetadata, error) {
	boot, err := n.BootID(ctx)
	if err != nil || boot != root.Boot {
		return historicalMetadata{}, errHistoricalRoot
	}
	dir := path.Join(ReplicaRoot, root.Directory)
	files, err := n.listHistoricalFiles(ctx, dir, [3]string{image, image + ".meta", "volume.meta"})
	if err != nil || files[0].Size != imageBytes {
		return historicalMetadata{}, errHistoricalRoot
	}
	var point, volume bytes.Buffer
	if err := n.readHistoricalFile(ctx, path.Join(dir, image+".meta"), files[1].Size, &point, 15*time.Second); err != nil {
		return historicalMetadata{}, err
	}
	if err := n.readHistoricalFile(ctx, path.Join(dir, "volume.meta"), files[2].Size, &volume, 15*time.Second); err != nil {
		return historicalMetadata{}, err
	}
	if !historicalMetadataMatches(point.Bytes(), volume.Bytes(), root.Created, imageBytes) {
		return historicalMetadata{}, errHistoricalRoot
	}
	return historicalMetadata{Files: files, PointHash: sha256.Sum256(point.Bytes()), VolumeHash: sha256.Sum256(volume.Bytes())}, nil
}

func historicalMetadataMatches(point, volume []byte, created string, imageBytes int64) bool {
	var snapshot struct {
		Parent, Created      *string
		UserCreated, Removed *bool
	}
	var original struct {
		Size, SectorSize       int64
		BackingFilePath        *string
		BackingFileName, Error string
		Encrypted, Rebuilding  *bool
	}
	return json.Unmarshal(point, &snapshot) == nil &&
		snapshot.Parent != nil && *snapshot.Parent == "" && snapshot.Created != nil && *snapshot.Created == created &&
		snapshot.UserCreated != nil && *snapshot.UserCreated && snapshot.Removed != nil &&
		json.Unmarshal(volume, &original) == nil && original.Size == imageBytes &&
		(original.SectorSize == 512 || original.SectorSize == 4096) &&
		original.BackingFilePath != nil && *original.BackingFilePath == "" && original.BackingFileName == "" &&
		original.Encrypted != nil && !*original.Encrypted && original.Rebuilding != nil && !*original.Rebuilding && original.Error == ""
}

func (n Native) listHistoricalFiles(ctx context.Context, dir string, expected [3]string) ([3]rootFileStamp, error) {
	var stamps [3]rootFileStamp
	var seen [3]bool
	ctx, cancel, err := n.requestContext(ctx)
	if err != nil {
		return stamps, errHistoricalRoot
	}
	defer cancel()
	stream, err := n.API.List(ctx, &machine.ListRequest{Root: dir, RecursionDepth: 1}, grpc.MaxCallRecvMsgSize(maxMessageBytes))
	if err != nil || stream == nil {
		return stamps, errHistoricalRoot
	}
	total, rootSeen := 0, false
	for entries := 0; entries <= MaxEntries; entries++ {
		entry, err := stream.Recv()
		if err == io.EOF && active(ctx) && rootSeen && seen[0] && seen[1] && seen[2] {
			return stamps, nil
		}
		if err != nil || !active(ctx) || entry == nil || !ValidNodeMetadata(n.Target, entry.GetMetadata()) ||
			entry.GetError() != "" || proto.Size(entry) > maxMessageBytes {
			return stamps, errHistoricalRoot
		}
		total += proto.Size(entry)
		name := entry.GetRelativeName()
		if total > MaxMetadataBytes || entry.GetName() != path.Join(dir, name) || (name != "." && !baseName(name)) {
			return stamps, errHistoricalRoot
		}
		if name == "." {
			if rootSeen || !entry.GetIsDir() || !os.FileMode(entry.GetMode()).IsDir() || entry.GetLink() != "" {
				return stamps, errHistoricalRoot
			}
			rootSeen = true
		}
		for i, filename := range expected {
			if name != filename {
				continue
			}
			if seen[i] || entry.GetSize() <= 0 || (i > 0 && entry.GetSize() > rootMetadataMax) ||
				entry.GetLink() != "" || entry.GetIsDir() || !os.FileMode(entry.GetMode()).IsRegular() {
				return stamps, errHistoricalRoot
			}
			seen[i] = true
			stamps[i] = rootFileStamp{Mode: entry.GetMode(), UID: entry.GetUid(), GID: entry.GetGid(),
				Size: entry.GetSize(), Modified: entry.GetModified()}
		}
	}
	return stamps, errHistoricalRoot
}

func (n Native) readHistoricalFile(ctx context.Context, file string, length int64, sink io.Writer, timeout time.Duration) error {
	if !strings.HasPrefix(file, ReplicaRoot+"/") || length <= 0 || length > rootMetadataMax {
		return errHistoricalRoot
	}
	ctx, cancel, err := n.timedRequestContext(ctx, timeout)
	if err != nil {
		return errHistoricalRoot
	}
	defer cancel()
	stream, err := n.API.Read(ctx, &machine.ReadRequest{Path: file}, grpc.MaxCallRecvMsgSize(maxMessageBytes))
	if err != nil || stream == nil {
		return errHistoricalRoot
	}
	var received int64
	for {
		item, err := stream.Recv()
		if err == io.EOF && active(ctx) && received == length {
			return nil
		}
		if err != nil || !active(ctx) || item == nil || proto.Size(item) > maxMessageBytes ||
			!ValidNodeMetadata(n.Target, item.GetMetadata()) || len(item.GetBytes()) == 0 ||
			int64(len(item.GetBytes())) > length-received {
			return errHistoricalRoot
		}
		data := item.GetBytes()
		written, err := sink.Write(data)
		if err != nil || written != len(data) {
			return errHistoricalRoot
		}
		received += int64(written)
	}
}

type historicalCopyAPI interface {
	Copy(context.Context, *machine.CopyRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[common.Data], error)
}

// Use Talos's single-file gzip stream to keep the known sparse image out of
// the raw 1 KiB message stream. Only its validated file payload reaches the sink.
func (n Native) readHistoricalArchive(ctx context.Context, file string, length int64, sink io.Writer) (resultErr error) {
	api, ok := n.API.(historicalCopyAPI)
	if !ok {
		return errHistoricalRoot
	}
	ctx, cancel, err := n.timedRequestContext(ctx, 8*time.Minute)
	if err != nil {
		return errHistoricalRoot
	}
	defer cancel()
	stream, err := api.Copy(ctx, &machine.CopyRequest{RootPath: file}, grpc.MaxCallRecvMsgSize(maxMessageBytes))
	if err != nil || stream == nil {
		return errHistoricalRoot
	}
	transport := bufio.NewReader(&historicalArchiveStream{ctx: ctx, target: n.Target, stream: stream, bytesLeft: rootCompressedMax})
	compressed, err := gzip.NewReader(transport)
	if err != nil {
		return errHistoricalRoot
	}
	defer func() {
		if compressed.Close() != nil {
			resultErr = errHistoricalRoot
		}
	}()
	compressed.Multistream(false)
	bounded := &io.LimitedReader{R: compressed, N: length + (1 << 20)}
	archive := tar.NewReader(bounded)
	header, err := archive.Next()
	if err != nil || header.Typeflag != tar.TypeReg || header.Linkname != "" ||
		header.Name != path.Base(file) || header.Size != length {
		return errHistoricalRoot
	}
	written, err := io.Copy(sink, archive)
	if err != nil || written != length || !active(ctx) {
		return errHistoricalRoot
	}
	if _, err := archive.Next(); err != io.EOF || bounded.N == 0 {
		return errHistoricalRoot
	}
	if _, err := compressed.Read(make([]byte, 1)); err != io.EOF {
		return errHistoricalRoot
	}
	if _, err := transport.ReadByte(); err != io.EOF || !active(ctx) {
		return errHistoricalRoot
	}
	return nil
}

type historicalArchiveStream struct {
	ctx       context.Context
	target    string
	stream    grpc.ServerStreamingClient[common.Data]
	pending   []byte
	bytesLeft int64
}

func (r *historicalArchiveStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !active(r.ctx) {
		return 0, errHistoricalRoot
	}
	if len(r.pending) == 0 {
		item, err := r.stream.Recv()
		if err == io.EOF && active(r.ctx) {
			return 0, io.EOF
		}
		if err != nil || !active(r.ctx) || item == nil || proto.Size(item) > maxMessageBytes ||
			!ValidNodeMetadata(r.target, item.GetMetadata()) || len(item.GetBytes()) == 0 ||
			int64(len(item.GetBytes())) > r.bytesLeft {
			return 0, errHistoricalRoot
		}
		r.pending = item.GetBytes()
		r.bytesLeft -= int64(len(r.pending))
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

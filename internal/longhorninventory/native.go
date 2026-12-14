package longhorninventory

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	common "github.com/siderolabs/talos/pkg/machinery/api/common"
	machine "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talos "github.com/siderolabs/talos/pkg/machinery/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// ReplicaRoot is the fixed V1 replica directory ListReplicas observes.
const ReplicaRoot = "/var/lib/longhorn/replicas"

// Files is the subset of the Talos machine API the observer uses.
type Files interface {
	List(context.Context, *machine.ListRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[machine.FileInfo], error)
	Read(context.Context, *machine.ReadRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[common.Data], error)
}

// Native observes one node, addressed by its IP in Target, through the Talos
// file and block-resource APIs.
type Native struct {
	API    Files
	Target string
	Blocks BlockCollections
}

const maxMessageBytes = 64 << 10

var errNative = errors.New("native file observation is incomplete, changed or outside its reviewed scope")
var bootFormat = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\n$`)
var kernelPartitionName = regexp.MustCompile(`^[a-z][a-z0-9]{0,62}$`)

func (n Native) requestContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	return n.timedRequestContext(ctx, 15*time.Second)
}

func (n Native) timedRequestContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc, error) {
	address, err := netip.ParseAddr(n.Target)
	if err != nil || address.Zone() != "" || address.String() != n.Target || n.API == nil {
		return nil, nil, errNative
	}
	ctx, cancel := context.WithTimeout(talos.WithNode(ctx, n.Target), timeout)
	if !active(ctx) {
		cancel()
		return nil, nil, errNative
	}
	return ctx, cancel, nil
}

func active(ctx context.Context) bool {
	deadline, bounded := ctx.Deadline()
	return bounded && ctx.Err() == nil && time.Now().Before(deadline)
}

// ListReplicas lists the immediate children of ReplicaRoot.
func (n Native) ListReplicas(ctx context.Context) (Listing, error) {
	return n.listFixedRoot(ctx, ReplicaRoot)
}

func (n Native) listFixedRoot(ctx context.Context, root string) (Listing, error) {
	if root != ReplicaRoot && root != StorageRoot {
		return Listing{}, nativeFailure{code: "request"}
	}
	ctx, cancel, err := n.requestContext(ctx)
	if err != nil {
		return Listing{}, nativeFailure{code: "request"}
	}
	defer cancel()
	stream, err := n.API.List(ctx, &machine.ListRequest{Root: root, RecursionDepth: 1}, grpc.MaxCallRecvMsgSize(maxMessageBytes))
	if err != nil || stream == nil {
		return Listing{}, classifyNativeFailure(err, "transport")
	}
	listing := Listing{}
	total := 0
	for {
		item, recvErr := stream.Recv()
		// gRPC defines successful completion as canonical, unwrapped io.EOF.
		// Wrapped or joined EOF may carry a failure and must never clear a disk.
		if recvErr == io.EOF && active(ctx) {
			listing.Complete = true
			if _, _, err = normalizedEntries(listing); err != nil || !active(ctx) {
				return Listing{}, nativeFailure{code: "structure"}
			}
			return listing, nil
		}
		if recvErr != nil || !active(ctx) || item == nil {
			return Listing{}, classifyNativeFailure(recvErr, "stream")
		}
		size := proto.Size(item)
		total += size
		if size > maxMessageBytes || total > MaxMetadataBytes || len(listing.Entries) >= MaxEntries {
			return Listing{}, nativeFailure{code: "bounds"}
		}
		if !ValidNodeMetadata(n.Target, item.GetMetadata()) {
			return Listing{}, nativeFailure{code: "metadata"}
		}
		if item.GetError() != "" {
			return Listing{}, nativeFailure{code: "entry-error"}
		}
		if item.GetLink() != "" || len(item.GetXattrs()) != 0 ||
			(!baseName(item.GetRelativeName()) && item.GetRelativeName() != ".") || item.GetName() != path.Join(root, item.GetRelativeName()) {
			return Listing{}, nativeFailure{code: "entry-shape"}
		}
		listing.Entries = append(listing.Entries, Entry{Name: item.GetRelativeName(), Mode: item.GetMode(), UID: item.GetUid(), GID: item.GetGid(),
			IsDir: item.GetIsDir(), Size: item.GetSize(), Modified: item.GetModified()})
	}
}

func classifyNativeFailure(err error, fallback string) nativeFailure {
	switch status.Code(err) {
	case codes.NotFound:
		return nativeFailure{code: "not-found"}
	case codes.PermissionDenied:
		return nativeFailure{code: "permission"}
	case codes.Unimplemented:
		return nativeFailure{code: "unimplemented"}
	default:
		return nativeFailure{code: fallback}
	}
}

// verifyEmptyPartitionHolders admits only the complete, empty sysfs directory
// for the physical partition named by the native discovery record. It does not
// assert that every possible raw file descriptor on the node is closed.
func (n Native) verifyEmptyPartitionHolders(ctx context.Context, devicePath string) error {
	device, ok := strings.CutPrefix(devicePath, "/dev/")
	refused := nativeFailure{code: "block-holders"}
	if !ok || !kernelPartitionName.MatchString(device) || !active(ctx) {
		return refused
	}
	root := path.Join("/sys/class/block", device, "holders")
	stream, err := n.API.List(ctx, &machine.ListRequest{Root: root, RecursionDepth: 1}, grpc.MaxCallRecvMsgSize(maxMessageBytes))
	if err != nil || stream == nil {
		return refused
	}
	entry, err := stream.Recv()
	if err != nil || !active(ctx) || entry == nil || proto.Size(entry) > maxMessageBytes ||
		!ValidNodeMetadata(n.Target, entry.GetMetadata()) || entry.GetError() != "" || entry.GetLink() != "" ||
		entry.GetRelativeName() != "." || entry.GetName() != root || !entry.GetIsDir() || !os.FileMode(entry.GetMode()).IsDir() {
		return refused
	}
	if _, err = stream.Recv(); err != io.EOF || !active(ctx) {
		return refused
	}
	return nil
}

// BootID reads a fixed, exact-format kernel identity. It does not accept a
// successful stream ending after a partial file, or legacy error envelopes.
func (n Native) BootID(ctx context.Context) (string, error) {
	ctx, cancel, err := n.requestContext(ctx)
	if err != nil {
		return "", err
	}
	defer cancel()
	stream, err := n.API.Read(ctx, &machine.ReadRequest{Path: "/proc/sys/kernel/random/boot_id"}, grpc.MaxCallRecvMsgSize(maxMessageBytes))
	if err != nil || stream == nil {
		return "", errNative
	}
	var content []byte
	for messages := 0; messages < 64; messages++ {
		item, recvErr := stream.Recv()
		if recvErr == io.EOF && active(ctx) {
			if !bootFormat.Match(content) || !active(ctx) {
				return "", errNative
			}
			return strings.TrimSuffix(string(content), "\n"), nil
		}
		if recvErr != nil || !active(ctx) || item == nil || proto.Size(item) > maxMessageBytes ||
			!ValidNodeMetadata(n.Target, item.GetMetadata()) || len(content)+len(item.GetBytes()) > 37 {
			return "", errNative
		}
		content = append(content, item.GetBytes()...)
	}
	return "", errNative
}

// ValidNodeMetadata checks the optional response metadata of a native Talos
// one-to-one request. The caller must independently bracket the host identity.
func ValidNodeMetadata(target string, metadata proto.Message) bool {
	if metadata == nil {
		// Native One2One routing does not inject a metadata envelope. Hardware and
		// boot identity must be bracketed independently by the caller.
		return true
	}
	// Talos 1.13's legacy fields can carry errors even on a successful transport.
	// Inspect their wire descriptors while using the current One2One API rather
	// than switching to the deprecated aggregating routing API.
	message := metadata.ProtoReflect()
	if !message.IsValid() {
		return true
	}
	fields := message.Descriptor().Fields()
	if len(message.GetUnknown()) != 0 || message.Get(fields.ByName("error")).String() != "" {
		return false
	}
	hostname := message.Get(fields.ByName("hostname")).String()
	if hostname != "" && hostname != target {
		return false
	}
	statusField := fields.ByName("status")
	if message.Has(statusField) {
		status := message.Get(statusField).Message()
		if status.Get(status.Descriptor().Fields().ByName("code")).Int() != 0 {
			return false
		}
	}
	return true
}

package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type imageServer struct {
	machine.UnimplementedImageServiceServer
	ref          string
	digest       string
	initial      *machine.ImageServiceListResponse
	cached       *machine.ImageServiceListResponse
	omitReadback bool
	imports      int
}

func inCRI(instance *common.ContainerdInstance) bool {
	return instance.GetDriver() == common.ContainerDriver_CRI &&
		instance.GetNamespace() == common.ContainerdNamespace_NS_CRI
}

func (s *imageServer) List(request *machine.ImageServiceListRequest, stream grpc.ServerStreamingServer[machine.ImageServiceListResponse]) error {
	if !inCRI(request.GetContainerd()) {
		return errors.New("wrong containerd namespace")
	}
	item := s.initial
	if s.cached != nil {
		item = s.cached
	}
	if item == nil || s.cached != nil && s.omitReadback {
		return nil
	}
	return stream.Send(item)
}

func (s *imageServer) Import(stream grpc.ClientStreamingServer[machine.ImageServiceImportRequest, machine.ImageServiceImportResponse]) error {
	begin, err := stream.Recv()
	if err != nil || !inCRI(begin.GetContainerd()) {
		return errors.New("invalid native import start")
	}
	var content bytes.Buffer
	for {
		message, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil || message.GetImageChunk() == nil || len(message.GetImageChunk().GetBytes()) > 32<<10 {
			return errors.New("invalid image chunk")
		}
		content.Write(message.GetImageChunk().GetBytes())
	}
	reader := tar.NewReader(&content)
	first, err := reader.Next()
	if err != nil || first.Name != "oci-layout" {
		return errors.New("missing OCI layout")
	}
	second, err := reader.Next()
	if err != nil || second.Name != "index.json" {
		return errors.New("missing OCI index")
	}
	var doc imageDocument
	if err := json.NewDecoder(reader).Decode(&doc); err != nil || len(doc.Manifests) != 1 ||
		doc.Manifests[0].Digest != s.digest || doc.Manifests[0].Annotations["io.containerd.image.name"] != s.ref {
		return errors.New("unverified image name")
	}
	s.imports++
	s.cached = &machine.ImageServiceListResponse{Name: s.ref, Digest: s.digest, Size: 512}
	return stream.SendAndClose(&machine.ImageServiceImportResponse{Name: s.ref})
}

func TestNativeImportAndReadback(t *testing.T) {
	for _, mode := range []string{"clean node", "matching preexisting data", "changed digest", "lost readback"} {
		t.Run(mode, func(t *testing.T) {
			f := imageFixture(t, "amd64")
			image, err := newArchive(f.blobs, f.data, f.ref, "amd64")
			if err != nil {
				t.Fatal(err)
			}
			backend := &imageServer{ref: f.ref, digest: f.root.Digest}
			wantError, wantImports := false, 1
			switch mode {
			case "changed digest":
				backend.initial = &machine.ImageServiceListResponse{Name: f.ref, Digest: "sha256:wrong"}
				wantError, wantImports = true, 0
			case "matching preexisting data":
				backend.initial = &machine.ImageServiceListResponse{Name: f.ref, Digest: f.root.Digest, Size: 0}
			case "lost readback":
				backend.omitReadback, wantError = true, true
			}
			listener := bufconn.Listen(1 << 20)
			server := grpc.NewServer()
			machine.RegisterImageServiceServer(server, backend)
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			conn, err := grpc.NewClient("passthrough:///synthetic-talos",
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
					return listener.DialContext(ctx)
				}),
				grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = importArchives(ctx, machine.NewImageServiceClient(conn), []*archive{image})
			if (err != nil) != wantError || backend.imports != wantImports {
				t.Fatalf("got %v and %d imports, want error %t and %d imports", err, backend.imports, wantError, wantImports)
			}
		})
	}
}

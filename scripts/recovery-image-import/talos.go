package main

import (
	"context"
	"errors"
	"io"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
)

var errTarget = errors.New("unverified target image cache")

func cri() *common.ContainerdInstance {
	return &common.ContainerdInstance{Driver: common.ContainerDriver_CRI, Namespace: common.ContainerdNamespace_NS_CRI}
}

func readCache(ctx context.Context, client machine.ImageServiceClient, expected map[string]string, complete bool) error {
	list, err := client.List(ctx, &machine.ImageServiceListRequest{Containerd: cri()}, grpc.MaxCallRecvMsgSize(1<<20))
	if err != nil {
		return errTarget
	}
	found := map[string]bool{}
	for count := 0; count <= 16384; count++ {
		row, err := list.Recv()
		if err == io.EOF {
			if complete && len(found) != len(expected) {
				return errTarget
			}
			return nil
		}
		if err != nil || row == nil {
			return errTarget
		}
		if digest, needed := expected[row.GetName()]; needed {
			if found[row.GetName()] || row.GetDigest() != digest || complete && row.GetSize() <= 0 {
				return errTarget
			}
			found[row.GetName()] = true
		}
	}
	return errTarget
}

func importArchives(ctx context.Context, client machine.ImageServiceClient, archives []*archive) error {
	expected := make(map[string]string, len(archives))
	for _, file := range archives {
		expected[file.ref] = file.root.Digest
	}
	if err := readCache(ctx, client, expected, false); err != nil {
		return err
	}
	for _, file := range archives {
		if err := importArchive(ctx, client, file); err != nil {
			return err
		}
	}
	return readCache(ctx, client, expected, true)
}

func importArchive(ctx context.Context, client machine.ImageServiceClient, file *archive) error {
	operation, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.Import(operation, grpc.MaxCallRecvMsgSize(1<<20))
	if err != nil {
		return errTarget
	}
	if err := stream.Send(&machine.ImageServiceImportRequest{
		Request: &machine.ImageServiceImportRequest_Containerd{Containerd: cri()},
	}); err != nil {
		return errTarget
	}
	if err := file.writeTo(chunkWriter{stream: stream}); err != nil {
		return err
	}
	response, err := stream.CloseAndRecv()
	if err != nil || response.GetName() != file.ref {
		return errTarget
	}
	return nil
}

type chunkWriter struct {
	stream grpc.ClientStreamingClient[machine.ImageServiceImportRequest, machine.ImageServiceImportResponse]
}

func (w chunkWriter) Write(data []byte) (int, error) {
	total := 0
	for len(data) != 0 {
		length := min(len(data), 32<<10)
		if err := w.stream.Send(&machine.ImageServiceImportRequest{
			Request: &machine.ImageServiceImportRequest_ImageChunk{ImageChunk: &common.Data{Bytes: data[:length]}},
		}); err != nil {
			return total, errTarget
		}
		data = data[length:]
		total += length
	}
	return total, nil
}

package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

var errHistoricalRootStage = errors.New("retained Longhorn snapshot archive stage is unverified")

// streamHistoricalRootStage leaves the receiver's image unpublished. The
// caller binds the same set of stopped replicas around the transfer. The
// receiver verifies its bytes and returns a receipt for that archive binding.
func streamHistoricalRootStage(ctx context.Context, binding, expected string,
	bind func(context.Context) (historicalRootTargets, error),
	read func(context.Context, historicalRootTarget, io.Writer) (string, error),
	stage func(context.Context, io.Reader) ([]byte, error),
) error {
	if !commandContextActive(ctx) || !retentionDigest.MatchString(binding) || !retentionDigest.MatchString(expected) {
		return errHistoricalRootStage
	}
	targets, err := bind(ctx)
	if err != nil {
		return errHistoricalRootStage
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	defer func() { _ = writer.CloseWithError(errHistoricalRootStage) }()
	defer func() { _ = reader.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	defer stop()

	type stageResult struct {
		output []byte
		err    error
	}
	result := make(chan stageResult, 1)
	go func() {
		output, err := stage(ctx, reader)
		_ = reader.CloseWithError(err)
		result <- stageResult{output: output, err: err}
	}()

	compressed, err := gzip.NewWriterLevel(writer, gzip.BestSpeed)
	if err != nil {
		return errHistoricalRootStage
	}
	digest, err := read(ctx, targets.Copies[0], compressed)
	if err != nil || digest != expected || !commandContextActive(ctx) {
		return errHistoricalRootStage
	}
	if err := compressed.Close(); err != nil {
		return errHistoricalRootStage
	}
	if err := writer.Close(); err != nil {
		return errHistoricalRootStage
	}

	select {
	case staged := <-result:
		if staged.err == nil && commandContextActive(ctx) &&
			string(staged.output) == historicalRootStageReceipt(binding, expected) {
			current, err := bind(ctx)
			if err == nil && current == targets && commandContextActive(ctx) {
				return nil
			}
		}
	case <-ctx.Done():
	}
	return errHistoricalRootStage
}

func historicalRootStageReceipt(binding, digest string) string {
	return fmt.Sprintf("HISTORICAL_ROOT_STREAM=STAGED bytes=%d binding_sha256=%s image_sha256=%s\n",
		longhorninventory.HistoricalRootBytes, binding, digest)
}

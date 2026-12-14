package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestStreamHistoricalRootStageRequiresSourceAndReceiverProof(t *testing.T) {
	image := bytes.Repeat([]byte{1, 0, 0, 0, 0, 35, 255}, 1024)
	sum := sha256.Sum256(image)
	digest := hex.EncodeToString(sum[:])
	binding := strings.Repeat("a", 64)
	receipt := historicalRootStageReceipt(binding, digest)
	target := historicalRootTarget{Address: "10.0.0.4"}
	for _, trial := range []struct {
		name        string
		readback    string
		stageOutput string
		sourceErr   error
		stageErr    error
		drift       bool
		valid       bool
	}{
		{name: "verified", readback: digest, stageOutput: receipt, valid: true},
		{name: "wrong source digest", readback: binding, stageOutput: receipt},
		{name: "source changed after copy", readback: digest, stageOutput: receipt, sourceErr: errHistoricalRootProof},
		{name: "stage detached early", readback: digest, stageErr: errHistoricalRootStage},
		{name: "wrong stage identity", readback: digest, stageOutput: historicalRootStageReceipt(digest, digest)},
		{name: "wrong stage digest", readback: digest, stageOutput: historicalRootStageReceipt(binding, binding)},
		{name: "extra stage output", readback: digest, stageOutput: receipt + receipt},
		{name: "replica identity drift after staging", readback: digest, stageOutput: receipt, drift: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			observations := 0
			bind := func(context.Context) (historicalRootTargets, error) {
				observations++
				set := historicalRootTargets{Copies: [3]historicalRootTarget{target}, VolumeVersion: "1"}
				if trial.drift && observations > 1 {
					set.VolumeVersion = "2"
				}
				return set, nil
			}
			read := func(_ context.Context, source historicalRootTarget, w io.Writer) (string, error) {
				if source != target {
					t.Fatal("attempted to copy from another replica")
				}
				if _, err := w.Write(image); err != nil {
					return "", err
				}
				return trial.readback, trial.sourceErr
			}
			stage := func(_ context.Context, r io.Reader) ([]byte, error) {
				if trial.stageErr != nil {
					return nil, trial.stageErr
				}
				stream, err := gzip.NewReader(r)
				if err != nil {
					return nil, err
				}
				body, readErr := io.ReadAll(stream)
				if err := errors.Join(readErr, stream.Close()); err != nil {
					return nil, err
				}
				if !bytes.Equal(body, image) {
					return nil, errors.New("staged image differs")
				}
				return []byte(trial.stageOutput), nil
			}
			err := streamHistoricalRootStage(t.Context(), binding, digest, bind, read, stage)
			if (err == nil) != trial.valid {
				t.Fatalf("streamHistoricalRootStage() = %v, valid = %v", err, trial.valid)
			}
			if (trial.valid || trial.drift) && observations != 2 {
				t.Fatal("did not confirm the stopped replica set after staging")
			}
		})
	}
}

func TestStreamHistoricalRootStageCancellationUnblocksSender(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	binding := strings.Repeat("a", 64)
	digest := strings.Repeat("b", 64)
	bind := func(context.Context) (historicalRootTargets, error) { return historicalRootTargets{}, nil }
	read := func(_ context.Context, _ historicalRootTarget, w io.Writer) (string, error) {
		_, err := w.Write([]byte("blocked while sending to the receiver"))
		return digest, err
	}
	stage := func(ctx context.Context, _ io.Reader) ([]byte, error) {
		cancel()
		return nil, ctx.Err()
	}
	if err := streamHistoricalRootStage(ctx, binding, digest, bind, read, stage); err == nil {
		t.Fatal("accepted a canceled archive stage")
	}
}

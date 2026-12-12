package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestFleetDMShutdownCaptureRequiresTheCurrentMySQLLogEpoch(t *testing.T) {
	started := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	capture := newFleetDMShutdownCapture(started)
	write := func(line string) {
		t.Helper()
		if n, err := capture.Write([]byte(line)); n != len(line) || err != nil {
			t.Fatalf("capture wrote %d bytes: %v", n, err)
		}
	}
	write("2026-12-04T10:01:00Z some unrelated container output\n")
	write("2026-12-04T10:01:00Z 2026-12-04T09:59:59Z 0 [System] [MY-010931] [Server] ready for connections\n")
	write("2026-12-04T10:00:00.001Z 2026-12-04T10:00:00.000Z 0 [System] [MY-010931] [Server] ready")
	select {
	case <-capture.ready:
		t.Fatal("proved a live log stream from a stale or incomplete line")
	default:
	}
	write(" for connections\n")
	select {
	case <-capture.ready:
	default:
		t.Fatal("did not recognize the complete current MySQL log line")
	}
	log := capture.snapshot()
	if !bytes.Contains(log, []byte("[MY-010931] [Server] ready for connections")) {
		t.Fatal("did not preserve the joined line")
	}
	log[0] = 'x'
	if capture.snapshot()[0] == 'x' {
		t.Fatal("snapshot shares writable memory with the capture")
	}
}

func TestFleetDMShutdownCaptureRejectsAnOverflowedTranscript(t *testing.T) {
	capture := newFleetDMShutdownCapture(time.Now())
	if n, err := capture.Write([]byte(strings.Repeat("x", 65536))); n != 65536 || err != nil {
		t.Fatalf("capture refused its exact byte limit: %d %v", n, err)
	}
	if _, err := capture.Write([]byte("x")); !errors.Is(err, errFleetDMMySQLShutdown) {
		t.Fatalf("overflow returned %v", err)
	}
	if len(capture.snapshot()) != 0 {
		t.Fatal("overflow exposed an incomplete transcript as proof")
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

const fleetDMShutdownLogLimit = 64 << 10

// The kubelet can remove a terminating Pod's log directory before the Pod
// object is gone. Keep a bounded transcript from before the scale-down.
type fleetDMShutdownCapture struct {
	mu        sync.Mutex
	startedAt time.Time
	log       []byte
	scanned   int
	overflow  bool
	ready     chan struct{}
}

func newFleetDMShutdownCapture(startedAt time.Time) *fleetDMShutdownCapture {
	return &fleetDMShutdownCapture{startedAt: startedAt, ready: make(chan struct{})}
}

func (c *fleetDMShutdownCapture) Write(chunk []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.overflow || len(chunk) > fleetDMShutdownLogLimit-len(c.log) {
		c.overflow = true
		return 0, errFleetDMMySQLShutdown
	}
	c.log = append(c.log, chunk...)
	select {
	case <-c.ready:
		return len(chunk), nil
	default:
	}
	for c.scanned < len(c.log) {
		end := bytes.IndexByte(c.log[c.scanned:], '\n')
		if end < 0 {
			break
		}
		line := c.log[c.scanned : c.scanned+end]
		c.scanned += end + 1
		if fleetDMRecognizeLiveMySQLLog(line, c.startedAt) {
			close(c.ready)
			break
		}
	}
	return len(chunk), nil
}

func (c *fleetDMShutdownCapture) snapshot() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.overflow {
		return nil
	}
	return slices.Clone(c.log)
}

func fleetDMRecognizeLiveMySQLLog(line []byte, startedAt time.Time) bool {
	fields := strings.Fields(string(line))
	if len(fields) < 7 || len(fields[4]) != len("[MY-010931]") ||
		!strings.HasPrefix(fields[4], "[MY-") || !strings.HasSuffix(fields[4], "]") || fields[5] != "[Server]" {
		return false
	}
	emitted, runtimeErr := time.Parse(time.RFC3339Nano, fields[0])
	occurred, mysqlErr := time.Parse(time.RFC3339Nano, fields[1])
	return runtimeErr == nil && mysqlErr == nil && !emitted.Before(startedAt) && !occurred.Before(startedAt)
}

// followFleetDMShutdownLog returns only after kubectl has produced a complete
// MySQL record from this running container epoch. No transcript is published.
func (c client) followFleetDMShutdownLog(ctx context.Context, original fleetDMMySQLSource) (*fleetDMShutdownCapture, func(), error) {
	startedAt, err := time.Parse(time.RFC3339Nano, original.StartedAt)
	if err != nil || c.context != "admin@prod" || original.Pod.Name != fleetDMMySQLPod ||
		original.Pod.Namespace != fleetDMNamespace || !isolationUID.MatchString(original.Pod.UID) {
		return nil, nil, errFleetDMMySQLShutdown
	}
	stream, cancel := context.WithTimeout(ctx, 4*time.Minute)
	capture := newFleetDMShutdownCapture(startedAt)
	cmd := exec.CommandContext(stream, "kubectl", "--context="+c.context, "--request-timeout=4m",
		"logs", fleetDMMySQLPod, "--namespace="+fleetDMNamespace, "--container=mysql",
		"--timestamps=true", "--follow", "--tail=100")
	cmd.Stdout, cmd.WaitDelay = capture, 2*time.Second
	if cmd.Start() != nil {
		cancel()
		return nil, nil, errFleetDMMySQLShutdown
	}
	ended := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(ended)
	}()
	stop := func() {
		cancel()
		<-ended
	}
	ready, stopWaiting := context.WithTimeout(ctx, 12*time.Second)
	defer stopWaiting()
	select {
	case <-capture.ready:
		select {
		case <-ended:
		default:
			if commandContextActive(ready) && len(capture.snapshot()) != 0 {
				return capture, stop, nil
			}
		}
	case <-ended:
	case <-ready.Done():
	}
	stop()
	return nil, nil, errors.New("the running Fleet MySQL log stream could not be verified before scale-down")
}

func (c client) verifyFleetDMLogChannel(ctx context.Context, original fleetDMMySQLSource) error {
	_, stop, err := c.followFleetDMShutdownLog(ctx, original)
	if err != nil {
		return err
	}
	stop()
	return nil
}

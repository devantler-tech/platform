// Command zitadel-ses-relay submits customer identity emails through SES using
// the pod's projected workload identity.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	listenAddress = "127.0.0.1:2525"
	senderAddress = "no-reply@devantler.tech"
)

type relayConfig struct {
	region, roleARN, tokenFile string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("zitadel-ses-relay", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	config := relayConfig{}
	flags.StringVar(&config.region, "region", "", "AWS region")
	flags.StringVar(&config.roleARN, "role-arn", "", "SES sender role ARN")
	flags.StringVar(&config.tokenFile, "token-file", "", "path to the projected identity token")
	healthcheck := flags.Bool("healthcheck", false, "check the loopback SMTP listener")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("invalid relay arguments")
	}
	if *healthcheck {
		conn, err := net.DialTimeout("tcp4", listenAddress, time.Second)
		if err != nil {
			return errors.New("SMTP listener unavailable")
		}
		_ = conn.Close()
		return nil
	}
	if config.region == "" || !strings.HasPrefix(config.roleARN, "arn:aws:iam::") || !filepath.IsAbs(config.tokenFile) {
		return errors.New("region, sender role ARN and absolute token path are required")
	}
	if info, err := os.Stat(config.tokenFile); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("projected identity token unavailable")
	}
	listener, err := net.Listen("tcp4", listenAddress)
	if err != nil {
		return errors.New("could not start the loopback SMTP listener")
	}
	defer func() { _ = listener.Close() }()

	server := newSMTPServer(newSESDelivery(config, nil).send)
	serving := make(chan error, 1)
	go func() { serving <- server.Serve(listener) }()
	select {
	case err := <-serving:
		if err != nil {
			return errors.New("SMTP listener stopped unexpectedly")
		}
		return nil
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := server.Shutdown(drain); err != nil {
			_ = server.Close()
			return errors.New("SMTP shutdown did not finish")
		}
		return nil
	}
}

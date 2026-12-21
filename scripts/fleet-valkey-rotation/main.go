package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const openBaoJWTPath = "/var/run/secrets/openbao/token"

func main() {
	period := flag.Duration("period", 0, "minimum interval between verified rotations")
	flag.Parse()
	if *period <= 0 || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "Fleet Valkey credential rotation requires a positive -period")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	result, err := runRotation(ctx, *period)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(result)
}

func runRotation(ctx context.Context, period time.Duration) (rotationResult, error) {
	config, err := rest.InClusterConfig()
	if err != nil || len(config.TLSClientConfig.CAFile) == 0 {
		return "", errors.New("Kubernetes workload identity or CA is unavailable")
	}
	config.Timeout = 10 * time.Second
	kube, err := dynamic.NewForConfig(config)
	if err != nil {
		return "", errors.New("cannot initialize the Fleet workloads client")
	}

	jwt, err := os.ReadFile(openBaoJWTPath)
	if err != nil {
		return "", errors.New("cannot read projected OpenBao workload identity")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	store, err := openBaoLogin(ctx, client, os.Getenv("BAO_ADDR"), strings.TrimSpace(string(jwt)))
	if err != nil {
		return "", err
	}
	r := rotator{store: store, workloads: kubernetesWorkloads{client: kube}, period: period}
	return r.reconcile(ctx, time.Now())
}

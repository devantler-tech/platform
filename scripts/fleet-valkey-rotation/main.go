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
	datastore := flag.String("datastore", "valkey", "Fleet datastore to rotate (valkey or mysql)")
	flag.Parse()
	if *period <= 0 || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "Fleet credential rotation requires a positive -period and no positional arguments")
		os.Exit(2)
	}
	if *datastore != "valkey" && *datastore != "mysql" {
		fmt.Fprintln(os.Stderr, "Fleet credential rotation requires -datastore=valkey or -datastore=mysql")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	result, err := runRotation(ctx, *period, *datastore)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(result)
}

func runRotation(ctx context.Context, period time.Duration, datastore string) (rotationResult, error) {
	config, err := rest.InClusterConfig()
	if err != nil || config.CAFile == "" {
		return "", errors.New("cannot load Kubernetes workload identity or CA")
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
	role, path := openBaoRole, cacheKVPath
	if datastore == "mysql" {
		role, path = mysqlBaoRole, mysqlKVPath
	}
	store, err := openBaoLogin(ctx, client, os.Getenv("BAO_ADDR"), strings.TrimSpace(string(jwt)), role, path)
	if err != nil {
		return "", err
	}
	workloads := kubernetesWorkloads{client: kube}
	if datastore == "mysql" {
		tlsConfig, err := mysqlTLSConfig(mysqlCAFile)
		if err != nil {
			return "", err
		}
		r := mysqlRotator{
			store: store,
			open: func(ctx context.Context, password string) (mysqlRotationSession, error) {
				return workloads.openMySQL(ctx, password, tlsConfig)
			},
			fleetReady: func(ctx context.Context, generation string) (bool, error) {
				return workloads.fleetReadyWithReceipt(ctx, generation, "fleet-mysql-credential-init", "fleet-mysql-generation=")
			},
			period: period,
		}
		return r.reconcile(ctx, time.Now())
	}
	r := rotator{store: store, workloads: workloads, period: period}
	return r.reconcile(ctx, time.Now())
}

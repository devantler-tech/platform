package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

func TestTargetRestoreUsesAuthenticatedPortStream(t *testing.T) {
	const podPath = "/api/v1/namespaces/openbao-recovery/pods/openbao"
	const cluster = "12345678-4321-4321-4321-1234567890ab"
	const pod = "22345678-4321-4321-4321-1234567890ab"
	const marker = "synthetic-openbao-token"
	snapshot := bytes.Repeat([]byte("synthetic-raft-fixture"), 10000)
	for _, mode := range []string{"matched", "wrong-cluster", "changed-pod"} {
		t.Run(mode, func(t *testing.T) {
			var podReads, upgrades, streams, delivered atomic.Int32
			handler := func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Vault-Token") != "" {
					t.Error("OpenBao token was sent as a Kubernetes API header")
				}
				switch r.URL.Path {
				case "/api/v1/namespaces/kube-system":
					uid := cluster
					if mode == "wrong-cluster" {
						uid = pod
					}
					if _, err := fmt.Fprintf(w, `{"kind":"Namespace","metadata":{"name":"kube-system","uid":"%s"}}`, uid); err != nil {
						t.Error("could not write the synthetic namespace")
					}
				case podPath:
					uid := pod
					if podReads.Add(1) > 1 && mode == "changed-pod" {
						uid = cluster
					}
					if _, err := fmt.Fprintf(w, `{"kind":"Pod","metadata":{"name":"openbao","uid":"%s"}}`, uid); err != nil {
						t.Error("could not write the synthetic pod")
					}
				case podPath + "/portforward":
					upgrades.Add(1)
					if r.Method != http.MethodPost {
						t.Error("expected native port-forward POST")
					}
					if _, err := httpstream.Handshake(r, w, []string{forwardProtocol}); err != nil {
						t.Error("failed port-forward negotiation")
						return
					}
					upgrader := spdy.NewResponseUpgrader()
					connection := upgrader.UpgradeResponse(w, r, func(stream httpstream.Stream, reply <-chan struct{}) error {
						streams.Add(1)
						if stream.Headers().Get("port") != "8200" || stream.Headers().Get("requestID") != "0" {
							t.Error("unexpected stream scope")
						}
						switch stream.Headers().Get("streamType") {
						case "error":
							// The error stream stays open until the forwarded session closes.
						case "data":
							go func() {
								<-reply
								defer func() { _ = stream.Close() }()
								request, err := http.ReadRequest(bufio.NewReader(stream))
								if err != nil {
									return
								}
								defer func() { _ = request.Body.Close() }()
								body, readErr := io.ReadAll(io.LimitReader(request.Body, int64(len(snapshot)+1)))
								if request.Method != http.MethodPost || request.URL.Path != "/v1/sys/storage/raft/snapshot-force" ||
									request.Header.Get("X-Vault-Token") != marker || readErr != nil || !bytes.Equal(body, snapshot) {
									t.Error("unexpected private OpenBao request")
									return
								}
								delivered.Add(1)
								_, _ = io.WriteString(stream, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
							}()
						default:
							t.Error("unexpected stream type")
						}
						return nil
					})
					if connection != nil {
						<-connection.CloseChan()
					}
				default:
					t.Errorf("unexpected Kubernetes request %q", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}
			server := httptest.NewTLSServer(http.HandlerFunc(handler))
			defer server.Close()
			config := &rest.Config{
				Host: server.URL,
				TLSClientConfig: rest.TLSClientConfig{
					CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
				},
			}
			api, err := targetOpenBaoAPI(config, cluster, pod)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			status, _, err := api.request(ctx, http.MethodPost, "/v1/sys/storage/raft/snapshot-force", marker, bytes.NewReader(snapshot), 100)
			if mode == "matched" {
				if err != nil || status != http.StatusNoContent || delivered.Load() != 1 {
					t.Fatalf("private request failed, status=%d, pod reads=%d, upgrades=%d, streams=%d, deliveries=%d, error=%v",
						status, podReads.Load(), upgrades.Load(), streams.Load(), delivered.Load(), err)
				}
			} else if err == nil || delivered.Load() != 0 {
				t.Fatal("sent credential to a replaced or unapproved target")
			}
			wantUpgrades := int32(1)
			if mode == "wrong-cluster" {
				wantUpgrades = 0
			}
			if upgrades.Load() != wantUpgrades {
				t.Fatalf("got %d upgrades, want %d", upgrades.Load(), wantUpgrades)
			}
		})
	}
}

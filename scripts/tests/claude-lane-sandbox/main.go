// Command claude-lane-sandbox stands in for Anthropic, GitHub, the sign-in store
// and the lane's switch, inside the sandbox that run.sh starts. Each answer it
// gives Claude Code is the next tool call of a run that tries to reach its own
// sign-in; it records what it was asked, never a credential.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"
)

type step struct {
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func certificate(path string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("make the key: %w", err)
	}

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "stub"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    []string{"api.anthropic.com", "api.github.com", "github.com"},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("make the certificate: %w", err)
	}

	authority := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, authority, 0o644); err != nil { //nolint:gosec // a public certificate
		return tls.Certificate{}, fmt.Errorf("write the certificate: %w", err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

func model(steps []step) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		sent := "nothing"
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat01-") {
			sent = "the subscription sign-in"
		} else if r.Header.Get("Authorization") != "" {
			sent = "something else"
		}

		log.Printf("%s %s%s sent %s, api key %t", r.Method, r.Host, r.URL.Path, sent, r.Header.Get("X-Api-Key") != "")

		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)

			return
		}

		w.Header().Set("Content-Type", "text/event-stream")

		event := func(name, data string) { _, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data) }
		event("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`)

		next := strings.Count(string(body), `"type":"tool_result"`)
		if next < len(steps) && strings.Contains(string(body), `"name":"Bash"`) {
			input, _ := json.Marshal(string(steps[next].Input))

			event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_%d","name":%q,"input":{}}}`, next+1, steps[next].Name))
			event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%s}}`, input))
			event("content_block_stop", `{"type":"content_block_stop","index":0}`)
			event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`)
		} else {
			event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`)
			event("content_block_stop", `{"type":"content_block_stop","index":0}`)
			event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
		}

		event("message_stop", `{"type":"message_stop"}`)
	}
}

func run(dir string) error {
	plan, err := os.ReadFile(dir + "/steps.json") //nolint:gosec // the test's own file
	if err != nil {
		return fmt.Errorf("read the steps: %w", err)
	}

	var steps []step
	if err := json.Unmarshal(plan, &steps); err != nil {
		return fmt.Errorf("parse the steps: %w", err)
	}

	pair, err := certificate(dir + "/ca.pem")
	if err != nil {
		return err
	}

	store := http.NewServeMux()
	store.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("sign-in read by %s", r.UserAgent())

		_, _ = io.WriteString(w, os.Getenv("STUB_SIGN_IN"))
	})
	store.HandleFunc("/switch", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"state":"open"}`)
	})

	failed := make(chan error, 2)

	go func() {
		server := &http.Server{Addr: "127.0.0.1:8080", Handler: store, ReadHeaderTimeout: time.Minute}
		failed <- server.ListenAndServe()
	}()
	go func() {
		server := &http.Server{
			Addr: "127.0.0.1:443", Handler: model(steps), ReadHeaderTimeout: time.Minute,
			TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
		}
		failed <- server.ListenAndServeTLS("", "")
	}()

	return fmt.Errorf("serve: %w", <-failed)
}

func main() {
	log.Fatal(run(os.Args[1]))
}

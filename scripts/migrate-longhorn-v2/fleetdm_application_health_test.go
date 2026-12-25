package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFleetDMApplicationRequiresTheMySQLHealthCheck(t *testing.T) {
	for _, mysql := range []int{http.StatusOK, http.StatusInternalServerError, http.StatusFound} {
		requested := make(chan string, 3)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requested <- r.URL.RequestURI()
			if r.URL.RawQuery == "check=mysql" {
				w.Header().Set("Location", "/healthz")
				w.WriteHeader(mysql)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		err := verifyFleetDMApplicationHTTP(t.Context(), server.URL)
		server.Close()
		if (err == nil) != (mysql == http.StatusOK) {
			t.Fatalf("unexpected result for MySQL status %d: %v", mysql, err)
		}
		if len(requested) != 2 {
			t.Fatalf("unexpected number of probes: %d", len(requested))
		}
		if all, database := <-requested, <-requested; all != "/healthz" || database != "/healthz?check=mysql" {
			t.Fatalf("unexpected probes: %s, %s", all, database)
		}
	}
}

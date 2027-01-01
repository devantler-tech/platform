// Command portal-journal-stand-in answers the few storage requests of the
// customer removal journal on a throwaway test cluster. It keeps records in
// memory and tells the two sessions apart by their token. It checks no
// signature, so it proves nothing about Cloudflare's own access control.
package main

import (
	"crypto/md5" //nolint:gosec // S3 defines the entity tag this way; it protects nothing here.
	"encoding/hex"
	"encoding/xml"
	"flag"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type journal struct {
	bucket, prefix, writer, reader string

	mu      sync.Mutex
	records map[string][]byte
}

type failure struct {
	XMLName xml.Name `xml:"Error"`
	Code    string
}

type listing struct {
	XMLName     xml.Name `xml:"ListBucketResult"`
	Name        string
	Prefix      string
	KeyCount    int
	MaxKeys     int
	IsTruncated bool
	Contents    []listed
}

type listed struct {
	Key  string
	Size int
}

func (j *journal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	status := j.answer(w, r)
	log.Printf("%s %s: %d", r.Method, r.URL.Path, status)
}

func (j *journal) answer(w http.ResponseWriter, r *http.Request) int {
	token := r.Header.Get("X-Amz-Security-Token")
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	list := r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2"
	scope := key
	if list {
		scope = r.URL.Query().Get("prefix")
	}
	if bucket != j.bucket || !strings.HasPrefix(scope, j.prefix) || token != j.writer && token != j.reader {
		return refuse(w, http.StatusForbidden, "AccessDenied")
	}
	switch {
	case list:
		page := listing{Name: bucket, Prefix: scope, MaxKeys: 1000}
		for _, name := range slices.Sorted(maps.Keys(j.records)) {
			if strings.HasPrefix(name, scope) {
				page.Contents = append(page.Contents, listed{name, len(j.records[name])})
			}
		}
		page.KeyCount = len(page.Contents)
		return write(w, http.StatusOK, page)
	case r.Method == http.MethodGet:
		record, found := j.records[key]
		if !found {
			return refuse(w, http.StatusNotFound, "NoSuchKey")
		}
		w.Header().Set("ETag", tag(record))
		_, _ = w.Write(record)
		return http.StatusOK
	case r.Method == http.MethodPut && token == j.writer:
		// The real bucket is locked, so a record is written once and stays.
		if _, found := j.records[key]; found {
			return refuse(w, http.StatusPreconditionFailed, "PreconditionFailed")
		}
		record, err := io.ReadAll(io.LimitReader(r.Body, 8192))
		if err != nil || r.Header.Get("If-None-Match") != "*" || int64(len(record)) != r.ContentLength {
			return refuse(w, http.StatusBadRequest, "InvalidRequest")
		}
		j.records[key] = record
		w.Header().Set("ETag", tag(record))
		w.WriteHeader(http.StatusOK)
		return http.StatusOK
	default:
		return refuse(w, http.StatusForbidden, "AccessDenied")
	}
}

func tag(record []byte) string {
	sum := md5.Sum(record) //nolint:gosec // See the import.
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func refuse(w http.ResponseWriter, status int, code string) int {
	return write(w, status, failure{Code: code})
}

func write(w http.ResponseWriter, status int, body any) int {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(body)
	return status
}

func main() {
	j := &journal{records: map[string][]byte{}}
	flag.StringVar(&j.bucket, "bucket", "", "the only bucket both sessions may use")
	flag.StringVar(&j.prefix, "prefix", "", "the only key prefix both sessions may use")
	flag.StringVar(&j.writer, "writer-session", "", "session token that may write")
	flag.StringVar(&j.reader, "reader-session", "", "session token that may only read")
	certificate := flag.String("certificate", "", "TLS certificate file")
	key := flag.String("key", "", "TLS key file")
	flag.Parse()
	if j.bucket == "" || j.prefix == "" || j.writer == "" || j.reader == "" || j.writer == j.reader {
		log.Fatal("a bucket, a prefix and two different sessions are required")
	}
	server := &http.Server{Addr: ":443", Handler: j, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServeTLS(*certificate, *key))
}

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type rustFSObjectSample struct {
	Bucket, Key, ETag string
	Size              int64
}

func (c client) rustFSObjectWitness(ctx context.Context, pod benchmarkResource) (string, error) {
	var digest string
	if err := c.readRustFSObjectStore(ctx, pod, func(ctx context.Context, address string, credentials aws.Credentials) error {
		var readErr error
		digest, readErr = sampleRustFSObjectStore(ctx, address, credentials)
		return readErr
	}); err != nil {
		return "", err
	}
	if !retentionDigest.MatchString(digest) {
		return "", errRustFSObjectStore
	}
	return digest, nil
}

func (c client) verifyRustFSObjectRead(ctx context.Context, pod benchmarkResource) error {
	return c.readRustFSObjectStore(ctx, pod, checkRustFSObjectStore)
}

func (c client) readRustFSObjectStore(ctx context.Context, pod benchmarkResource,
	read func(context.Context, string, aws.Credentials) error) error {
	credentials, err := c.rustFSAteletCredentials(ctx)
	if err != nil {
		return err
	}
	if err := c.withRustFSPodForward(ctx, pod, func(ctx context.Context, address string) error {
		if err := verifyRustFSReadinessHTTP(ctx, address); err != nil {
			return err
		}
		return read(ctx, address, credentials)
	}); err != nil {
		return err
	}
	after, err := c.rustFSAteletCredentials(ctx)
	if err != nil || after != credentials {
		return errRustFSObjectStore
	}
	return nil
}

func checkRustFSObjectStore(ctx context.Context, address string, credentials aws.Credentials) error {
	client, closeClient, err := rustFSReadOnlyS3(address, credentials)
	if err != nil {
		return err
	}
	defer closeClient()
	names, err := listRustFSBucketNames(ctx, client)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, err := listRustFSFirstObject(ctx, client, name); err != nil {
			return err
		}
	}
	return nil
}

func sampleRustFSObjectStore(ctx context.Context, address string, credentials aws.Credentials) (string, error) {
	s3Client, closeClient, err := rustFSReadOnlyS3(address, credentials)
	if err != nil {
		return "", err
	}
	defer closeClient()
	names, err := listRustFSBucketNames(ctx, s3Client)
	if err != nil {
		return "", err
	}
	witness := make([]string, 0, len(names))
	for _, name := range names {
		objects, err := listRustFSFirstObject(ctx, s3Client, name)
		if err != nil {
			return "", err
		}
		if len(objects.Contents) == 0 {
			continue
		}
		first := objects.Contents[0]
		sample := rustFSObjectSample{Bucket: name, Key: aws.ToString(first.Key), ETag: aws.ToString(first.ETag), Size: aws.ToInt64(first.Size)}
		if first.Size == nil || !sample.valid() {
			return "", errRustFSObjectStore
		}
		digest, err := digestRustFSObject(ctx, s3Client, sample)
		if err != nil {
			return "", err
		}
		witness = append(witness, digest)
	}
	if len(witness) == 0 {
		return "", errRustFSObjectStore
	}
	body, err := json.Marshal(struct {
		Buckets []string
		Objects []string
	}{Buckets: names, Objects: witness})
	if err != nil {
		return "", errRustFSObjectStore
	}
	return fmt.Sprintf("%x", sha256.Sum256(body)), nil
}

func listRustFSBucketNames(ctx context.Context, client *s3.Client) ([]string, error) {
	buckets, err := client.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil || len(buckets.Buckets) > 16 || aws.ToString(buckets.ContinuationToken) != "" {
		return nil, errRustFSObjectStore
	}
	names := make([]string, 0, len(buckets.Buckets))
	for _, bucket := range buckets.Buckets {
		name := aws.ToString(bucket.Name)
		if !kubeName.MatchString(name) || slices.Contains(names, name) {
			return nil, errRustFSObjectStore
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

func listRustFSFirstObject(ctx context.Context, client *s3.Client, bucket string) (*s3.ListObjectsV2Output, error) {
	objects, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &bucket, MaxKeys: aws.Int32(1)})
	if err != nil || aws.ToString(objects.Name) != bucket || len(objects.Contents) > 1 ||
		(len(objects.Contents) == 0 && aws.ToBool(objects.IsTruncated)) {
		return nil, errRustFSObjectStore
	}
	return objects, nil
}

func (s rustFSObjectSample) valid() bool {
	if s.Key == "" || len(s.Key) > 1024 || len(s.ETag) < 3 || len(s.ETag) > 100 || s.Size < 0 ||
		!strings.HasPrefix(s.ETag, "\"") || !strings.HasSuffix(s.ETag, "\"") ||
		strings.ContainsAny(s.ETag[1:len(s.ETag)-1], "\"\r\n\x00") {
		return false
	}
	for _, component := range strings.Split(s.Key, "/") {
		if component == "." || component == ".." {
			return false
		}
	}
	return true
}

func digestRustFSObject(ctx context.Context, client *s3.Client, sample rustFSObjectSample) (string, error) {
	const limit int64 = 64 << 10
	size := min(sample.Size, limit)
	request := &s3.GetObjectInput{Bucket: &sample.Bucket, Key: &sample.Key, IfMatch: &sample.ETag}
	wantRange := ""
	if sample.Size > size {
		request.Range = aws.String(fmt.Sprintf("bytes=0-%d", size-1))
		wantRange = fmt.Sprintf("bytes 0-%d/%d", size-1, sample.Size)
	}
	response, err := client.GetObject(ctx, request)
	if err != nil {
		return "", errRustFSObjectStore
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, size+1))
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil || int64(len(body)) != size || response.ContentLength == nil ||
		aws.ToInt64(response.ContentLength) != size || aws.ToString(response.ContentRange) != wantRange ||
		aws.ToString(response.ETag) != sample.ETag {
		return "", errRustFSObjectStore
	}
	proof, err := json.Marshal(struct {
		Sample  rustFSObjectSample
		Content [32]byte
	}{Sample: sample, Content: sha256.Sum256(body)})
	if err != nil {
		return "", errRustFSObjectStore
	}
	return fmt.Sprintf("%x", sha256.Sum256(proof)), nil
}

func rustFSReadOnlyS3(address string, credentials aws.Credentials) (*s3.Client, func(), error) {
	endpoint, err := url.Parse(address)
	if err != nil || endpoint.Scheme != "http" || endpoint.Hostname() != "127.0.0.1" ||
		endpoint.User != nil || endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.Fragment != "" || !credentials.HasKeys() {
		return nil, nil, errRustFSObjectStore
	}
	port, err := strconv.ParseUint(endpoint.Port(), 10, 16)
	if err != nil || port == 0 {
		return nil, nil, errRustFSObjectStore
	}
	transport := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	httpClient := &http.Client{Timeout: 7 * time.Second, Transport: rustFSS3ReadTransport{base: transport, host: endpoint.Host},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	client := s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: &address, UsePathStyle: true, HTTPClient: httpClient,
		Retryer: aws.NopRetryer{}, Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return credentials, nil
		}),
	})
	return client, transport.CloseIdleConnections, nil
}

type rustFSS3ReadTransport struct {
	base http.RoundTripper
	host string
}

func (t rustFSS3ReadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.Scheme != "http" || req.URL.Host != t.host ||
		(req.Host != "" && req.Host != t.host) || req.URL.User != nil ||
		!strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		return nil, errRustFSObjectStore
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, errRustFSObjectStore
	}
	const limit = 1 << 20
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil || len(raw) > limit {
		return nil, errRustFSObjectStore
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

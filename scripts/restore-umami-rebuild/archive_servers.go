package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type listArchiveObjects func(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)

func connectArchive(source archive) (*s3.Client, func(), error) {
	// The protected caller passes the existing archive credential over a
	// dedicated pipe. The credential never enters argv or the output stream.
	credential := os.NewFile(3, "umami-archive-credential")
	if credential == nil {
		return nil, nil, errors.New("the Umami archive credential pipe is missing")
	}
	credentials, err := readArchiveCredentials(credential, source.useSessionToken)
	if closeErr := credential.Close(); closeErr != nil {
		return nil, nil, errors.New("cannot close the Umami archive credential pipe")
	}
	if err != nil {
		return nil, nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := s3.New(s3.Options{
		Region: "auto", BaseEndpoint: aws.String(source.endpoint), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return credentials, nil
		}),
		HTTPClient: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		Retryer: aws.NopRetryer{},
	})
	return client, transport.CloseIdleConnections, nil
}

func readArchiveCredentials(credential io.Reader, useSessionToken bool) (aws.Credentials, error) {
	var secret struct {
		APIVersion string            `json:"apiVersion"`
		Kind       string            `json:"kind"`
		Metadata   identity          `json:"metadata"`
		Data       map[string][]byte `json:"data"`
	}
	decoder := json.NewDecoder(io.LimitReader(credential, 16384))
	decoded := decoder.Decode(&secret) == nil && errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF)
	if !decoded ||
		secret.APIVersion != "v1" || secret.Kind != "Secret" || secret.Metadata.Name != archiveSecret || secret.Metadata.Namespace != namespace ||
		secret.Metadata.DeletionTimestamp != nil || string(secret.Data["REGION"]) != "auto" ||
		len(secret.Data["ACCESS_KEY_ID"]) == 0 || len(secret.Data["SECRET_ACCESS_KEY"]) == 0 || useSessionToken && len(secret.Data[sessionKey]) == 0 {
		return aws.Credentials{}, errors.New("the expected Umami archive credential is unavailable")
	}
	result := aws.Credentials{
		AccessKeyID: string(secret.Data["ACCESS_KEY_ID"]), SecretAccessKey: string(secret.Data["SECRET_ACCESS_KEY"]), Source: "Umami rebuild",
	}
	if useSessionToken {
		result.SessionToken = string(secret.Data[sessionKey])
	}
	return result, nil
}

func verifyArchivedWAL(ctx context.Context, source archive, wal string, list listArchiveObjects) error {
	if !r2Path.MatchString(source.path) || !serverName.MatchString(source.server) || !walName.MatchString(wal) {
		return errors.New("cannot identify the rebuilt Umami archive WAL segment")
	}
	bucket, root, _ := strings.Cut(strings.TrimPrefix(source.path, "s3://"), "/")
	segment := root + "/" + source.server + "/wals/" + wal[:16] + "/" + wal + ".gz"
	response, err := list(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket), Prefix: aws.String(segment), MaxKeys: aws.Int32(1),
	})
	if err != nil || response == nil || len(response.Contents) != 1 ||
		aws.ToString(response.Contents[0].Key) != segment || aws.ToInt64(response.Contents[0].Size) <= 0 {
		return errors.New("the completed Umami backup's WAL segment was not verified in the new archive")
	}
	return nil
}

// Previous rebuilds may have used distinct Barman server names within the
// same Umami archive. Identify those prefixes without listing other databases
// or modifying any archive objects.
func archiveServers(ctx context.Context, path string, list listArchiveObjects) ([]string, error) {
	if !r2Path.MatchString(path) {
		return nil, errors.New("unexpected Umami archive path")
	}
	bucket, root, _ := strings.Cut(strings.TrimPrefix(path, "s3://"), "/")
	query := &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket), Prefix: aws.String(root + "/umami-db"), Delimiter: aws.String("/"),
	}
	var names []string
	seen := make(map[string]bool)
	tokens := make(map[string]bool)
	for page := 0; page < 10; page++ {
		response, err := list(ctx, query)
		if err != nil || response == nil {
			return nil, errors.New("cannot list the Umami archive prefixes")
		}
		for _, common := range response.CommonPrefixes {
			qualified, found := strings.CutPrefix(aws.ToString(common.Prefix), root+"/")
			name, directory := strings.CutSuffix(qualified, "/")
			if found && directory && serverName.MatchString(name) && !seen[name] {
				names = append(names, name)
				seen[name] = true
			}
		}
		if !aws.ToBool(response.IsTruncated) {
			if len(names) == 0 {
				return nil, errors.New("no Umami archive servers were found")
			}
			sort.Strings(names)
			return names, nil
		}
		token := aws.ToString(response.NextContinuationToken)
		if token == "" || tokens[token] {
			return nil, errors.New("the Umami archive listing pagination did not advance")
		}
		tokens[token] = true
		query.ContinuationToken = aws.String(token)
	}
	return nil, errors.New("the Umami archive listing did not finish within the page limit")
}

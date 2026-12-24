package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
)

var (
	reviewedEndpoint = regexp.MustCompile(`^https://[0-9a-f]{32}\.r2\.cloudflarestorage\.com$`)
	credentialValue  = regexp.MustCompile(`^[A-Za-z0-9/+=_-]{16,128}$`)
)

type bucketStore struct{ client *s3.Client }

// openStore uses the credential Velero itself uses for the location. The
// credential stays in this process and is never printed.
func openStore(ctx context.Context, kube dynamic.Interface) (store, error) {
	live, err := kube.Resource(locations).Namespace(veleroNamespace).Get(ctx, location, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read the backup location: %w", err)
	}
	endpoint := text(live, "spec", "config", "s3Url")
	if !reviewedEndpoint.MatchString(endpoint) {
		return nil, errors.New("the backup location's endpoint is not an R2 endpoint")
	}
	secret, err := kube.Resource(secrets).Namespace(veleroNamespace).Get(ctx, credentialName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read the location's credential: %w", err)
	}
	id, key, err := parseCredential(text(secret, "data", "cloud"))
	if err != nil {
		return nil, err
	}
	return newBucketStore(endpoint, id, key), nil
}

func newBucketStore(endpoint, id, key string) *bucketStore {
	return &bucketStore{client: s3.New(s3.Options{
		Region: "auto", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: id, SecretAccessKey: key, Source: "backup-location"}, nil
		}),
		HTTPClient: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})}
}

// parseCredential reads the one-profile AWS credentials file in the Secret. Its
// errors never carry the content.
func parseCredential(encoded string) (id, key string, err error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", errors.New("the location's credential is not readable")
	}
	for line := range strings.Lines(string(raw)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch strings.TrimSpace(name) {
		case "aws_access_key_id":
			id = strings.TrimSpace(value)
		case "aws_secret_access_key":
			key = strings.TrimSpace(value)
		}
	}
	if !credentialValue.MatchString(id) || !credentialValue.MatchString(key) {
		return "", "", errors.New("the location's credential is incomplete")
	}
	return id, key, nil
}

func (s *bucketStore) list(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(reviewedBucket), Prefix: aws.String(prefix),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, object := range page.Contents {
			keys = append(keys, aws.ToString(object.Key))
		}
	}
	return keys, nil
}

// ownMark is stored as metadata on an archive this program wrote.
const ownMark = "remove-unpackable-backups"

func (s *bucketStore) inspect(ctx context.Context, key string) (exists, ours bool, err error) {
	head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(reviewedBucket), Key: aws.String(key)})
	var missing *types.NotFound
	if errors.As(err, &missing) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, head.Metadata["written-by"] == ownMark, nil
}

func (s *bucketStore) replace(ctx context.Context, key string, content []byte) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(reviewedBucket), Key: aws.String(key), Body: bytes.NewReader(content),
		ContentLength: aws.Int64(int64(len(content))), Metadata: map[string]string{"written-by": ownMark},
	})
	return err
}

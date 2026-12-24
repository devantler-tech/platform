package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestReadArchiveCredentialsUsesOnlyTheDeclaredSession(t *testing.T) {
	for _, test := range []struct {
		name, session, want string
		useSession, refuse  bool
	}{
		{name: "static", session: "unused"},
		{name: "temporary", useSession: true, session: "mock-short-lived-token", want: "mock-short-lived-token"},
		{name: "missing", useSession: true, refuse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			secret := object{"apiVersion": "v1", "kind": "Secret",
				"metadata": identity{Name: archiveSecret, Namespace: namespace},
				"data":     map[string][]byte{"ACCESS_KEY_ID": []byte("example"), "SECRET_ACCESS_KEY": []byte("example"), "REGION": []byte("auto"), sessionKey: []byte(test.session)},
			}
			input, err := json.Marshal(secret)
			if err != nil {
				t.Fatal(err)
			}
			credentials, err := readArchiveCredentials(strings.NewReader(string(input)), test.useSession)
			if (err != nil) != test.refuse || credentials.SessionToken != test.want {
				t.Fatal("resolved the wrong credential for the archive's session selector")
			}
		})
	}
}

func TestArchiveServersEnumeratesHistoricalUmamiPrefixesOnly(t *testing.T) {
	const root = "cnpg/umami-db/"
	var tokens []string
	list := func(_ context.Context, req *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
		if aws.ToString(req.Bucket) != "fixture-archive" || aws.ToString(req.Prefix) != root+"umami-db" || aws.ToString(req.Delimiter) != "/" {
			t.Fatal("archive discovery exceeded the Umami path")
		}
		token := aws.ToString(req.ContinuationToken)
		tokens = append(tokens, token)
		if token == "" {
			return &s3.ListObjectsV2Output{
				IsTruncated: aws.Bool(true), NextContinuationToken: aws.String("next"),
				CommonPrefixes: []types.CommonPrefix{{Prefix: aws.String(root + "umami-db-dr-12-1/")}},
			}, nil
		}
		return &s3.ListObjectsV2Output{CommonPrefixes: []types.CommonPrefix{
			{Prefix: aws.String(root + "umami-db/")},
			{Prefix: aws.String(root + "umami-db-unrelated/")},
			{Prefix: aws.String("cnpg/other/umami-db/")},
		}}, nil
	}
	names, err := archiveServers(t.Context(), "s3://fixture-archive/cnpg/umami-db", list)
	if err != nil || !slices.Equal(names, []string{"umami-db", "umami-db-dr-12-1"}) || !slices.Equal(tokens, []string{"", "next"}) {
		t.Fatalf("archiveServers() = %v, %v; pagination = %v", names, err, tokens)
	}
}

func TestArchiveServersRejectsIncompleteListings(t *testing.T) {
	list := func(_ context.Context, _ *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
		return &s3.ListObjectsV2Output{
			IsTruncated: aws.Bool(true), NextContinuationToken: aws.String("repeated"),
			CommonPrefixes: []types.CommonPrefix{{Prefix: aws.String("cnpg/umami-db/umami-db/")}},
		}, nil
	}
	if names, err := archiveServers(t.Context(), "s3://fixture-archive/cnpg/umami-db", list); err == nil || names != nil {
		t.Fatalf("accepted an incomplete listing: %v, %v", names, err)
	}
}

func TestVerifyArchivedWALRequiresTheExactNonemptySegment(t *testing.T) {
	const wal = "000000010000000000000042"
	const segment = "cnpg/umami-db/umami-db-dr-12-1/wals/0000000100000000/" + wal + ".gz"
	source := archive{path: "s3://fixture-archive/cnpg/umami-db", server: "umami-db-dr-12-1"}
	for _, test := range []struct {
		name string
		key  string
		size int64
		ok   bool
	}{
		{name: "present", key: segment, size: 128, ok: true},
		{name: "partial", key: segment + ".partial", size: 128},
		{name: "empty", key: segment},
		{name: "missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			list := func(_ context.Context, req *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
				if aws.ToString(req.Bucket) != "fixture-archive" || aws.ToString(req.Prefix) != segment || aws.ToInt32(req.MaxKeys) != 1 {
					t.Fatal("WAL verification exceeded the exact new archive key")
				}
				var output s3.ListObjectsV2Output
				if test.key != "" {
					output.Contents = []types.Object{{Key: aws.String(test.key), Size: aws.Int64(test.size)}}
				}
				return &output, nil
			}
			if err := verifyArchivedWAL(t.Context(), source, wal, list); (err == nil) != test.ok {
				t.Fatalf("verifyArchivedWAL() = %v, want success %t", err, test.ok)
			}
		})
	}
}

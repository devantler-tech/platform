package main

import (
	"context"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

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

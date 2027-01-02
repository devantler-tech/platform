// Command ses-relay-rotation manages the SES relay credential rollover.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	sessionName = "ses-relay-rotation-preflight"
	maxUserKeys = 2
)

type relayConfig struct {
	region, roleARN, tokenFile, iamUser, currentKeyFile string
}

func main() {
	config := relayConfig{
		region:         os.Getenv("AWS_REGION"),
		roleARN:        os.Getenv("AWS_ROLE_ARN"),
		tokenFile:      os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE"),
		iamUser:        os.Getenv("SES_RELAY_IAM_USER"),
		currentKeyFile: os.Getenv("SES_RELAY_CURRENT_KEY_ID_FILE"),
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	message, err := run(ctx, config, client, os.Getenv)
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
	fmt.Println(message)
}

func run(ctx context.Context, config relayConfig, client *http.Client, getenv func(string) string) (string, error) {
	mode := getenv("SES_RELAY_ROTATION_MODE")
	switch mode {
	case "", "preflight":
		if err := preflight(ctx, config, client); err != nil {
			return "", err
		}
		return "Relay preflight passed. The current relay key is active and one replacement slot is free.", nil
	case "stage", "probe":
		return runStagedRotation(ctx, config, client, getenv, mode)
	case "promote", "rollback":
		return runRelayHandoff(ctx, config, client, getenv, mode)
	default:
		return "", errors.New("unknown relay rotation mode")
	}
}

func preflight(ctx context.Context, config relayConfig, client aws.HTTPClient) error {
	currentKey, err := config.currentKeyID()
	if err != nil {
		return err
	}
	keys, err := verifiedIAM(ctx, config, client)
	if err != nil {
		return err
	}
	return verifyFreeSlot(ctx, keys, config.iamUser, currentKey)
}

func (config relayConfig) currentKeyID() (string, error) {
	if config.region == "" || config.tokenFile == "" || config.iamUser == "" || config.currentKeyFile == "" {
		return "", errors.New("relay preflight requires a region, token file, IAM user and current key ID file")
	}
	keyBytes, err := os.ReadFile(config.currentKeyFile)
	currentKey := strings.TrimSpace(string(keyBytes))
	if err != nil || currentKey == "" {
		return "", errors.New("relay preflight could not read the current key ID")
	}
	return currentKey, nil
}

func verifiedIAM(ctx context.Context, config relayConfig, client aws.HTTPClient) (*iam.Client, error) {
	role, err := arn.Parse(config.roleARN)
	if err != nil || role.Service != "iam" || role.Region != "" || role.AccountID == "" ||
		!strings.HasPrefix(role.Resource, "role/") || strings.HasSuffix(role.Resource, "/") {
		return nil, errors.New("relay preflight requires an IAM role ARN")
	}

	sdkConfig := aws.Config{Region: config.region, HTTPClient: client}
	provider := stscreds.NewWebIdentityRoleProvider(
		sts.NewFromConfig(sdkConfig), config.roleARN, stscreds.IdentityTokenFile(config.tokenFile),
		func(options *stscreds.WebIdentityRoleOptions) { options.RoleSessionName = sessionName },
	)
	sdkConfig.Credentials = aws.NewCredentialsCache(provider)
	caller, err := sts.NewFromConfig(sdkConfig).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	expectedCaller := arn.ARN{
		Partition: role.Partition,
		Service:   "sts",
		AccountID: role.AccountID,
		Resource:  "assumed-role/" + path.Base(role.Resource) + "/" + sessionName,
	}
	if err != nil || aws.ToString(caller.Account) != role.AccountID || aws.ToString(caller.Arn) != expectedCaller.String() {
		// AWS errors can include credential identifiers and provider details.
		return nil, errors.New("relay preflight could not verify the projected AWS identity")
	}
	return iam.NewFromConfig(sdkConfig), nil
}

type relayKeyLister interface {
	ListAccessKeys(context.Context, *iam.ListAccessKeysInput, ...func(*iam.Options)) (*iam.ListAccessKeysOutput, error)
}

func keyInventory(ctx context.Context, keys relayKeyLister, user string) (*iam.ListAccessKeysOutput, error) {
	entries, err := keys.ListAccessKeys(ctx, &iam.ListAccessKeysInput{
		UserName: aws.String(user),
		MaxItems: aws.Int32(maxUserKeys),
	})
	if err != nil {
		return nil, errors.New("relay preflight could not read the key inventory")
	}
	return entries, nil
}

func verifyFreeSlot(ctx context.Context, lister relayKeyLister, user, currentKey string) error {
	keys, err := keyInventory(ctx, lister, user)
	if err != nil {
		return err
	}
	// Any additional key occupies the one spare slot, even if inactive.
	// A partial response cannot establish that the slot is actually free.
	if keys.IsTruncated || len(keys.AccessKeyMetadata) != 1 {
		return errors.New("relay preflight requires exactly one key in a complete inventory")
	}
	if !activeKey(keys.AccessKeyMetadata[0], user, currentKey) {
		return errors.New("relay preflight could not verify the current serving key")
	}
	return nil
}

func activeKey(key types.AccessKeyMetadata, user, id string) bool {
	return aws.ToString(key.UserName) == user && key.Status == types.StatusTypeActive && aws.ToString(key.AccessKeyId) == id
}

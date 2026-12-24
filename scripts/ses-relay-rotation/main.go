// Command ses-relay-rotation checks that the current SES relay key can remain
// active while a replacement is staged.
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := preflight(ctx, config, client); err != nil {
		log.Print(err)
		os.Exit(1)
	}
	fmt.Println("Relay preflight passed. The current relay key is active and one replacement slot is free.")
}

func preflight(ctx context.Context, config relayConfig, client aws.HTTPClient) error {
	if config.region == "" || config.tokenFile == "" || config.iamUser == "" || config.currentKeyFile == "" {
		return errors.New("relay preflight requires a region, token file, IAM user and current key ID file")
	}
	role, err := arn.Parse(config.roleARN)
	if err != nil || role.Service != "iam" || role.Region != "" || role.AccountID == "" ||
		!strings.HasPrefix(role.Resource, "role/") || strings.HasSuffix(role.Resource, "/") {
		return errors.New("relay preflight requires an IAM role ARN")
	}
	keyBytes, err := os.ReadFile(config.currentKeyFile)
	currentKey := strings.TrimSpace(string(keyBytes))
	if err != nil || currentKey == "" {
		return errors.New("relay preflight could not read the current key ID")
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
		return errors.New("relay preflight could not verify the projected AWS identity")
	}

	keys, err := iam.NewFromConfig(sdkConfig).ListAccessKeys(ctx, &iam.ListAccessKeysInput{
		UserName: aws.String(config.iamUser),
		MaxItems: aws.Int32(maxUserKeys),
	})
	if err != nil {
		return errors.New("relay preflight could not read the key inventory")
	}
	// Any additional key occupies the one spare slot, even if inactive.
	// A partial response cannot establish that the slot is actually free.
	if keys.IsTruncated || len(keys.AccessKeyMetadata) != 1 {
		return errors.New("relay preflight requires exactly one key in a complete inventory")
	}
	serving := keys.AccessKeyMetadata[0]
	if aws.ToString(serving.UserName) != config.iamUser || serving.Status != types.StatusTypeActive ||
		aws.ToString(serving.AccessKeyId) != currentKey {
		return errors.New("relay preflight could not verify the current serving key")
	}
	return nil
}

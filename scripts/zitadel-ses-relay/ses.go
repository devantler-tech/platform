package main

import (
	"context"
	"errors"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/emersion/go-smtp"
)

type sesDelivery struct {
	client      *sesv2.Client
	credentials *aws.CredentialsCache
}

func newSESDelivery(config relayConfig, httpClient aws.HTTPClient) *sesDelivery {
	if httpClient == nil {
		httpClient = awshttp.NewBuildableClient().WithTimeout(10 * time.Second)
	}
	sdkConfig := aws.Config{Region: config.region, HTTPClient: httpClient}
	provider := stscreds.NewWebIdentityRoleProvider(
		sts.NewFromConfig(sdkConfig), config.roleARN, stscreds.IdentityTokenFile(config.tokenFile),
	)
	credentials := aws.NewCredentialsCache(provider, func(options *aws.CredentialsCacheOptions) {
		options.ExpiryWindow = time.Minute
	})
	client := sesv2.NewFromConfig(sdkConfig, func(options *sesv2.Options) {
		// Return delivery failures to the SMTP client without automatically
		// repeating a submission that SES could already have accepted.
		options.Retryer = aws.NopRetryer{}
	})
	return &sesDelivery{client: client, credentials: credentials}
}

func (s *sesDelivery) send(ctx context.Context, recipients []string, raw []byte) error {
	credentials, err := s.credentials.Retrieve(ctx)
	if err != nil {
		return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "workload credentials unavailable"}
	}
	receipt, err := s.client.SendEmail(ctx, &sesv2.SendEmailInput{
		FromEmailAddress: aws.String(senderAddress),
		Destination:      &types.Destination{ToAddresses: recipients},
		Content:          &types.EmailContent{Raw: &types.RawMessage{Data: raw}},
	}, func(options *sesv2.Options) {
		options.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return credentials, nil
		})
	})
	if err == nil && aws.ToString(receipt.MessageId) != "" {
		return nil
	}
	var rejected *types.MessageRejected
	var serviceError smithy.APIError
	if errors.As(err, &rejected) ||
		(errors.As(err, &serviceError) && serviceError.ErrorCode() == "BadRequestException") {
		return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "message rejected by mail provider"}
	}
	return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "provider acceptance unavailable"}
}

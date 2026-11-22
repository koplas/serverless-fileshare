package fileshare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
)

// NewFromEnv configures real S3 storage using the standard AWS credential and
// endpoint chains. No local storage or credential fallback is provided.
func NewFromEnv(ctx context.Context) (*Server, error) {
	bucket := os.Getenv("DATA_BUCKET")
	if bucket == "" {
		return nil, errors.New("DATA_BUCKET is required")
	}
	cleanup := cleanupConfig{
		group: os.Getenv("CLEANUP_SCHEDULE_GROUP"), functionARN: os.Getenv("CLEANUP_FUNCTION_ARN"),
		roleARN: os.Getenv("CLEANUP_ROLE_ARN"), dlqARN: os.Getenv("CLEANUP_DLQ_ARN"),
	}
	if cleanup.group == "" || cleanup.functionARN == "" || cleanup.roleARN == "" || cleanup.dlqARN == "" {
		return nil, errors.New("CLEANUP_SCHEDULE_GROUP, CLEANUP_FUNCTION_ARN, CLEANUP_ROLE_ARN and CLEANUP_DLQ_ARN are required")
	}
	digest := os.Getenv("UPLOAD_PASSWORD_SHA256")
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(digest) != 64 || len(decoded) != sha256.Size {
		return nil, errors.New("UPLOAD_PASSWORD_SHA256 must be a SHA-256 hex digest")
	}
	var passwordHash [sha256.Size]byte
	copy(passwordHash[:], decoded)
	forcePathStyle := false
	if value := os.Getenv("S3_FORCE_PATH_STYLE"); value != "" {
		forcePathStyle, err = strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("S3_FORCE_PATH_STYLE must be a boolean")
		}
	}
	endpoint := os.Getenv("AWS_ENDPOINT_URL_S3")
	if endpoint == "" {
		endpoint = os.Getenv("AWS_ENDPOINT_URL")
	}
	if endpoint != "" {
		u, parseErr := url.Parse(endpoint)
		if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("Invalid S3 endpoint configuration")
		}
		if u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" {
			forcePathStyle = true
		}
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, errors.New("AWS configuration could not be loaded")
	}
	if cfg.Region == "" {
		cfg.Region = "eu-central-1"
	}
	client := s3.NewFromConfig(cfg, func(options *s3.Options) {
		options.UsePathStyle = forcePathStyle
		if endpoint != "" {
			options.BaseEndpoint = &endpoint
		} else {
			options.EndpointOptions.UseDualStackEndpoint = aws.DualStackEndpointStateEnabled
		}
	})
	signer := s3.NewPresignClient(client, func(options *s3.PresignOptions) {
		// Keep SHA-256 in a signed header instead of hoisting it into the URL.
		// The browser receives that header, while Content-Length is supplied
		// implicitly by its Blob request body.
		options.Presigner = v4.NewSigner(func(options *v4.SignerOptions) {
			options.DisableHeaderHoisting = true
			options.DisableURIPathEscaping = true
		})
	})
	server := newServer(client, signer, bucket, passwordHash, time.Now, defaultPartSize)
	server.schedules = scheduler.NewFromConfig(cfg)
	server.cleanup = cleanup
	return server, nil
}

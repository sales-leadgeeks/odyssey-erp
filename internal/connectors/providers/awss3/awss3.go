package awss3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Adapter keeps files in a bucket of S3, or of storage that speaks the same language.
type Adapter struct {
	logger  *slog.Logger
	vault   *shared.Vault
	options connectors.ProviderOptions
}

func NewAdapter(logger *slog.Logger, vault *shared.Vault, options ...connectors.ProviderOptions) *Adapter {
	var opts connectors.ProviderOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if opts.Vault == nil {
		opts.Vault = vault
	}
	return &Adapter{logger: logger, vault: vault, options: opts}
}

type Credentials struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token"`
	Region          string `json:"region"`
	Bucket          string `json:"bucket"`
	Endpoint        string `json:"endpoint"`
	UsePathStyle    bool   `json:"use_path_style"`
}

func (a *Adapter) credentials(conn *connectors.Connection) (Credentials, error) {
	options := a.options
	if options.Vault == nil {
		options.Vault = a.vault
	}
	secret, err := options.ResolveSecret(conn)
	if err != nil {
		return Credentials{}, err
	}
	var creds Credentials
	if err := json.Unmarshal([]byte(secret), &creds); err != nil {
		return Credentials{}, fmt.Errorf("awss3: invalid credential format: %w", err)
	}
	if strings.TrimSpace(creds.AccessKeyID) == "" || strings.TrimSpace(creds.SecretAccessKey) == "" {
		return Credentials{}, errors.New("awss3: access_key_id and secret_access_key are required")
	}
	if strings.TrimSpace(creds.Region) == "" {
		return Credentials{}, errors.New("awss3: region is required")
	}
	if strings.TrimSpace(creds.Bucket) == "" {
		return Credentials{}, errors.New("awss3: bucket is required")
	}
	if creds.Endpoint != "" && !strings.HasPrefix(creds.Endpoint, "https://") && !options.DevelopmentMode {
		return Credentials{}, errors.New("awss3: endpoint has to be an https address")
	}
	return creds, nil
}

func (a *Adapter) ValidateConnection(ctx context.Context, conn *connectors.Connection) error {
	if _, err := a.credentials(conn); err != nil {
		return fmt.Errorf("awss3: validate credentials: %w", err)
	}
	return nil
}

func (a *Adapter) CheckHealth(ctx context.Context, conn *connectors.Connection) (connectors.ConnectionStatus, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return connectors.StatusActionRequired, err
	}
	if a.options.DevelopmentMode && creds.Endpoint == "" { // nobody has a bucket of Amazon to develop with
		return connectors.StatusHealthy, nil
	}
	client, err := a.client(ctx, creds, a.options.HTTPClientOrDefault())
	if err != nil {
		return connectors.StatusActionRequired, err
	}
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(creds.Bucket)}); err != nil {
		return connectors.StatusActionRequired, fmt.Errorf("awss3: health check failed: %w", err)
	}
	return connectors.StatusHealthy, nil
}

func (a *Adapter) RefreshToken(ctx context.Context, conn *connectors.Connection) error {
	return connectors.ErrUnsupportedOperation
}

func (a *Adapter) VerifyCallbackSignature(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) error {
	return errors.New("awss3: callbacks are not supported")
}

// ExecuteCommand refuses everything: files do not go through the outbox, which keeps what it sends.
func (a *Adapter) ExecuteCommand(context.Context, *connectors.Connection, *connectors.OutboxCommand) error {
	return connectors.ErrUnsupportedOperation
}

// PutFile puts a file into the bucket, in the place of one of the same name. The bucket checks that it has arrived whole.
func (a *Adapter) PutFile(ctx context.Context, conn *connectors.Connection, name, contentType string, content []byte) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("awss3: a file needs a name")
	}
	creds, err := a.credentials(conn)
	if err != nil {
		return err
	}
	// A question is answered in seconds, but a file on a slow line takes minutes. Whoever sends it says how many.
	patient := *a.options.HTTPClientOrDefault()
	patient.Timeout = 0
	client, err := a.client(ctx, creds, &patient)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(content)
	if _, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:            aws.String(creds.Bucket),
		Key:               aws.String(name),
		Body:              bytes.NewReader(content),
		ContentLength:     aws.Int64(int64(len(content))),
		ContentType:       aws.String(contentType),
		ChecksumAlgorithm: "SHA256",
		ChecksumSHA256:    aws.String(base64.StdEncoding.EncodeToString(digest[:])),
	}); err != nil {
		return fmt.Errorf("awss3: put object failed: %w", err)
	}
	return nil
}

func (a *Adapter) client(ctx context.Context, creds Credentials, over *http.Client) (*s3.Client, error) {
	loadOptions := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(creds.Region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)),
		awsconfig.WithHTTPClient(over),
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOptions...)
	if err != nil {
		return nil, fmt.Errorf("awss3: load AWS config: %w", err)
	}
	return s3.NewFromConfig(awsCfg, func(options *s3.Options) {
		options.UsePathStyle = creds.UsePathStyle
		if strings.TrimSpace(creds.Endpoint) != "" {
			options.BaseEndpoint = aws.String(strings.TrimRight(creds.Endpoint, "/"))
		}
	}), nil
}

func (a *Adapter) TranslateWebhook(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) ([]*connectors.CanonicalEvent, error) {
	return nil, errors.New("awss3: callbacks are not supported")
}

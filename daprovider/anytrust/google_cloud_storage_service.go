// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package anytrust

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	googlestorage "cloud.google.com/go/storage"
	"github.com/spf13/pflag"
	"google.golang.org/api/option"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/daprovider/anytrust/tree"
	anytrustutil "github.com/offchainlabs/nitro/daprovider/anytrust/util"
	"github.com/offchainlabs/nitro/util/pretty"
)

type GoogleCloudStorageOperator interface {
	Bucket(name string) *googlestorage.BucketHandle
	Upload(ctx context.Context, bucket, objectPrefix string, value []byte, discardAfterTimeout bool, timeout uint64) error
	Download(ctx context.Context, bucket, objectPrefix string, key common.Hash) ([]byte, error)
	Close(ctx context.Context) error
}

type GoogleCloudStorageClient struct {
	client *googlestorage.Client
}

func (g *GoogleCloudStorageClient) Bucket(name string) *googlestorage.BucketHandle {
	return g.client.Bucket(name)
}

func (g *GoogleCloudStorageClient) Upload(ctx context.Context, bucket, objectPrefix string, value []byte, discardAfterTimeout bool, timeout uint64) error {
	obj := g.client.Bucket(bucket).Object(objectPrefix + EncodeStorageServiceKey(tree.Hash(value)))
	w := obj.NewWriter(ctx)

	if discardAfterTimeout && timeout <= math.MaxInt64 {
		w.Retention = &googlestorage.ObjectRetention{
			Mode:        "Unlocked",
			RetainUntil: time.Unix(int64(timeout), 0),
		}
	}

	if _, err := w.Write(value); err != nil {
		return err
	}
	return w.Close()
}

func (g *GoogleCloudStorageClient) Download(ctx context.Context, bucket, objectPrefix string, key common.Hash) ([]byte, error) {
	obj := g.client.Bucket(bucket).Object(objectPrefix + EncodeStorageServiceKey(key))
	reader, err := obj.NewReader(ctx)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(reader)
}

func (g *GoogleCloudStorageClient) Close(ctx context.Context) error {
	return g.client.Close()
}

type GoogleCloudStorageServiceConfig struct {
	Enable              bool   `koanf:"enable"`
	AccessToken         string `koanf:"access-token"`
	AccessTokenFile     string `koanf:"access-token-file"`
	Bucket              string `koanf:"bucket"`
	ObjectPrefix        string `koanf:"object-prefix"`
	DiscardAfterTimeout bool   `koanf:"discard-after-timeout"`
}

var DefaultGoogleCloudStorageServiceConfig = GoogleCloudStorageServiceConfig{}

func GoogleCloudConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable", DefaultGoogleCloudStorageServiceConfig.Enable, "EXPERIMENTAL/unsupported - enable storage/retrieval of sequencer batch data from a Google Cloud Storage bucket")
	f.String(prefix+".access-token", DefaultGoogleCloudStorageServiceConfig.AccessToken, "Google Cloud Storage service account credentials (JSON string); other credential types must use Application Default Credentials")
	f.String(prefix+".access-token-file", DefaultGoogleCloudStorageServiceConfig.AccessTokenFile, "Google Cloud Storage service account credentials (JSON file path); other credential types must use Application Default Credentials")
	f.String(prefix+".bucket", DefaultGoogleCloudStorageServiceConfig.Bucket, "Google Cloud Storage bucket")
	f.String(prefix+".object-prefix", DefaultGoogleCloudStorageServiceConfig.ObjectPrefix, "prefix to add to Google Cloud Storage objects")
	f.Bool(prefix+".discard-after-timeout", DefaultGoogleCloudStorageServiceConfig.DiscardAfterTimeout, "discard data after its expiry timeout")
}

type GoogleCloudStorageService struct {
	operator            GoogleCloudStorageOperator
	bucket              string
	objectPrefix        string
	discardAfterTimeout bool
}

func NewGoogleCloudStorageService(config GoogleCloudStorageServiceConfig) (StorageService, error) {
	var client *googlestorage.Client
	var err error
	// Note that if the credentials are not specified, the client library will find credentials using ADC(Application Default Credentials)
	// https://cloud.google.com/docs/authentication/provide-credentials-adc.
	if config.AccessToken != "" {
		client, err = googlestorage.NewClient(context.Background(), option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(config.AccessToken)))
	} else if config.AccessTokenFile != "" {
		client, err = googlestorage.NewClient(context.Background(), option.WithAuthCredentialsFile(option.ServiceAccount, config.AccessTokenFile))
	} else {
		client, err = googlestorage.NewClient(context.Background())
	}
	if err != nil {
		return nil, fmt.Errorf("error creating Google Cloud Storage client: %w", err)
	}
	service := &GoogleCloudStorageService{
		operator:            &GoogleCloudStorageClient{client: client},
		bucket:              config.Bucket,
		objectPrefix:        config.ObjectPrefix,
		discardAfterTimeout: config.DiscardAfterTimeout,
	}
	return service, nil
}

func (gcs *GoogleCloudStorageService) Put(ctx context.Context, value []byte, timeout uint64) error {
	logPut("anytrust.GoogleCloudStorageService.Store", value, timeout, gcs)

	if err := gcs.operator.Upload(ctx, gcs.bucket, gcs.objectPrefix, value, gcs.discardAfterTimeout, timeout); err != nil {
		log.Error("anytrust.GoogleCloudStorageService.Store", "err", err)
		return err
	}
	return nil
}

func (gcs *GoogleCloudStorageService) GetByHash(ctx context.Context, key common.Hash) ([]byte, error) {
	log.Trace("anytrust.GoogleCloudStorageService.GetByHash", "key", pretty.PrettyHash(key), "this", gcs)
	buf, err := gcs.operator.Download(ctx, gcs.bucket, gcs.objectPrefix, key)
	if err != nil {
		// context.Canceled is expected when RedundantStorageService cancels
		// the shared sub-context after a faster inner service already returned
		// successfully. Logging it at ERROR level would be misleading.
		if !errors.Is(err, context.Canceled) {
			log.Error("anytrust.GoogleCloudStorageService.GetByHash", "err", err)
		}
		return nil, err
	}
	return buf, nil
}

func (gcs *GoogleCloudStorageService) ExpirationPolicy(ctx context.Context) (anytrustutil.ExpirationPolicy, error) {
	if gcs.discardAfterTimeout {
		return anytrustutil.DiscardAfterDataTimeout, nil
	}
	return anytrustutil.KeepForever, nil
}

func (gcs *GoogleCloudStorageService) Sync(ctx context.Context) error {
	return nil
}

func (gcs *GoogleCloudStorageService) Close(ctx context.Context) error {
	return gcs.operator.Close(ctx)
}

func (gcs *GoogleCloudStorageService) String() string {
	return fmt.Sprintf("GoogleCloudStorageService(:%s)", gcs.bucket)
}

func (gcs *GoogleCloudStorageService) HealthCheck(ctx context.Context) error {
	// GCP's testIamPermissions API does not evaluate conditional IAM bindings,
	// so it always returns empty results when permissions are granted via a
	// condition (e.g. resource.name.startsWith(...)). Instead, we verify
	// storage access by performing an actual write/read/delete round-trip on a
	// small probe object within our configured prefix.
	probeKey := gcs.objectPrefix + ".health-check-probe"
	bucket := gcs.operator.Bucket(gcs.bucket)

	// write
	w := bucket.Object(probeKey).NewWriter(ctx)
	if _, err := w.Write([]byte("health-check")); err != nil {
		return fmt.Errorf("health check: failed to write probe object: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("health check: failed to close probe object writer: %w", err)
	}

	// read
	r, err := bucket.Object(probeKey).NewReader(ctx)
	if err != nil {
		return fmt.Errorf("health check: failed to read probe object: %w", err)
	}
	if _, err := io.ReadAll(r); err != nil {
		r.Close()
		return fmt.Errorf("health check: failed to read probe object data: %w", err)
	}
	r.Close()

	// delete
	if err := bucket.Object(probeKey).Delete(ctx); err != nil {
		return fmt.Errorf("health check: failed to delete probe object: %w", err)
	}

	return nil
}

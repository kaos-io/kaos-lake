package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/mitchellh/go-homedir"
	"github.com/spf13/viper"
	apiparams "github.com/treeverse/lakefs/pkg/api/params"
	blockparams "github.com/treeverse/lakefs/pkg/block/params"
	"github.com/treeverse/lakefs/pkg/logging"
)

var (
	ErrBadConfiguration      = errors.New("bad configuration")
	ErrBadDomainNames        = fmt.Errorf("%w: domain names are prefixes", ErrBadConfiguration)
	ErrMissingRequiredKeys   = fmt.Errorf("%w: missing required keys", ErrBadConfiguration)
	ErrBadGCPCSEKValue       = fmt.Errorf("value of customer-supplied server side encryption is not a valid %d bytes AES key", gcpAESKeyLength)
	ErrGCPEncryptKeyConflict = errors.New("setting both kms and customer supplied encryption will result failure when reading/writing object")
	ErrNoStorageConfig       = errors.New("no storage config")
)

// UseLocalConfiguration set to true will add defaults that enable a lakeFS run
// without any other configuration like DB or blockstore.
const (
	UseLocalConfiguration   = "local-settings"
	QuickstartConfiguration = "quickstart"

	// SingleBlockstoreID - Represents a single blockstore system
	SingleBlockstoreID = ""
)

const (
	AuthRBACNone       = "none"
	AuthRBACSimplified = "simplified"
	AuthRBACExternal   = "external"
	AuthRBACInternal   = "internal"
)

type Logging struct {
	Format        string   `mapstructure:"format"`
	Level         string   `mapstructure:"level"`
	Output        []string `mapstructure:"output"`
	FileMaxSizeMB int      `mapstructure:"file_max_size_mb"`
	FilesKeep     int      `mapstructure:"files_keep"`
	AuditLogLevel string   `mapstructure:"audit_log_level"`
	// TraceRequestHeaders work only on 'trace' level, default is false as it may log sensitive data to the log
	TraceRequestHeaders bool `mapstructure:"trace_request_headers"`
}

// S3AuthInfo holds S3-style authentication.
type S3AuthInfo struct {
	CredentialsFile string `mapstructure:"credentials_file"`
	Profile         string
	Credentials     *struct {
		AccessKeyID     SecureString `mapstructure:"access_key_id"`
		SecretAccessKey SecureString `mapstructure:"secret_access_key"`
		SessionToken    SecureString `mapstructure:"session_token"`
	}
}

// Database - holds metadata KV configuration
type Database struct {
	// DropTables Development flag to delete tables after successful migration to KV
	DropTables bool `mapstructure:"drop_tables"`
	// Type Name of the KV Store driver DB implementation which is available according to the kv package Drivers function
	Type string `mapstructure:"type" validate:"required"`

	Local *struct {
		// Path - Local directory path to store the DB files
		Path string `mapstructure:"path"`
		// SyncWrites - Sync ensures data written to disk on each write instead of mem cache
		SyncWrites bool `mapstructure:"sync_writes"`
		// PrefetchSize - Number of elements to prefetch while iterating
		PrefetchSize int `mapstructure:"prefetch_size"`
		// EnableLogging - Enable store and badger (trace only) logging
		EnableLogging bool `mapstructure:"enable_logging"`
	} `mapstructure:"local"`

	Postgres *struct {
		ConnectionString      SecureString  `mapstructure:"connection_string"`
		MaxOpenConnections    int32         `mapstructure:"max_open_connections"`
		MaxIdleConnections    int32         `mapstructure:"max_idle_connections"`
		ConnectionMaxLifetime time.Duration `mapstructure:"connection_max_lifetime"`
		ScanPageSize          int           `mapstructure:"scan_page_size"`
		Metrics               bool          `mapstructure:"metrics"`
	}

	DynamoDB *struct {
		// The name of the DynamoDB table to be used as KV
		TableName string `mapstructure:"table_name"`

		// Maximal number of items per page during scan operation
		ScanLimit int64 `mapstructure:"scan_limit"`

		// The endpoint URL of the DynamoDB endpoint
		// Can be used to redirect to DynamoDB on AWS, local docker etc.
		Endpoint string `mapstructure:"endpoint"`

		// AWS connection details - region and credentials
		// This will override any such details that are already exist in the system
		// While in general, AWS region and credentials are configured in the system for AWS usage,
		// these can be used to specify fake values, that cna be used to connect to local DynamoDB,
		// in case there are no credentials configured in the system
		// This is a client requirement as described in section 4 in
		// https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/DynamoDBLocal.DownloadingAndRunning.html
		AwsRegion          string       `mapstructure:"aws_region"`
		AwsProfile         string       `mapstructure:"aws_profile"`
		AwsAccessKeyID     SecureString `mapstructure:"aws_access_key_id"`
		AwsSecretAccessKey SecureString `mapstructure:"aws_secret_access_key"`

		// HealthCheckInterval - Interval to run health check for the DynamoDB instance
		// Won't run when is equal or less than 0.
		HealthCheckInterval time.Duration `mapstructure:"health_check_interval"`

		// MaxAttempts - Specifies the maximum number attempts to make on a request.
		MaxAttempts int `mapstructure:"max_attempts"`

		// Maximum amount of connections to DDB. 0 means no limit.
		MaxConnections int `mapstructure:"max_connections"`

		// CredentialsCacheExpiryWindow - The expiry window for cached credentials.
		// Default is 60 seconds.
		CredentialsCacheExpiryWindow time.Duration `mapstructure:"credentials_cache_expiry_window"`

		// CredentialsCacheExpiryWindowJitterFraction - The jitter fraction for credentials cache expiry.
		// Default is 0.5 (50% jitter).
		CredentialsCacheExpiryWindowJitterFraction float64 `mapstructure:"credentials_cache_expiry_window_jitter_fraction"`
	} `mapstructure:"dynamodb"`

	CosmosDB *struct {
		Key        SecureString `mapstructure:"key"`
		Endpoint   string       `mapstructure:"endpoint"`
		Database   string       `mapstructure:"database"`
		Container  string       `mapstructure:"container"`
		Throughput int32        `mapstructure:"throughput"`
		Autoscale  bool         `mapstructure:"autoscale"`
	} `mapstructure:"cosmosdb"`

	Redis *struct {
		Endpoint           string        `mapstructure:"endpoint"`
		Username           string        `mapstructure:"username"`
		Password           SecureString  `mapstructure:"password"`
		Database           int           `mapstructure:"database"`
		PoolSize           int           `mapstructure:"pool_size"`
		MinIdleConns       int           `mapstructure:"min_idle_conns"`
		DialTimeout        time.Duration `mapstructure:"dial_timeout"`
		ReadTimeout        time.Duration `mapstructure:"read_timeout"`
		WriteTimeout       time.Duration `mapstructure:"write_timeout"`
		Namespace          string        `mapstructure:"namespace"`
		EnableTLS          bool          `mapstructure:"enable_tls"`
		TLSSkipVerify      bool          `mapstructure:"tls_skip_verify"`
		AWSRegion          string        `mapstructure:"aws_region"`
		AWSProfile         string        `mapstructure:"aws_profile"`
		AWSAccessKeyID     SecureString  `mapstructure:"aws_access_key_id"`
		AWSSecretAccessKey SecureString  `mapstructure:"aws_secret_access_key"`
		UseIAMAuth         bool          `mapstructure:"use_iam_auth"`
		ClusterMode        bool          `mapstructure:"cluster_mode"`
		BatchSize          int           `mapstructure:"batch_size"`
	} `mapstructure:"redis"`
}

// ApproximatelyCorrectOwnership configures an approximate ("mostly correct") ownership.
type ApproximatelyCorrectOwnership struct {
	Enabled bool          `mapstructure:"enabled"`
	Refresh time.Duration `mapstructure:"refresh"`
	Acquire time.Duration `mapstructure:"acquire"`
}

// AdapterConfig configures a blockstore adapter.
type AdapterConfig interface {
	BlockstoreType() string
	BlockstoreDescription() string
	BlockstoreLocalParams() (blockparams.Local, error)
	BlockstoreS3Params() (blockparams.S3, error)
	BlockstoreGSParams() (blockparams.GS, error)
	BlockstoreAzureParams() (blockparams.Azure, error)
	GetDefaultNamespacePrefix() *string
	IsBackwardsCompatible() bool
	ID() string
}

type BlockstoreLocal struct {
	Path                    string   `mapstructure:"path"`
	ImportEnabled           bool     `mapstructure:"import_enabled"`
	ImportHidden            bool     `mapstructure:"import_hidden"`
	AllowedExternalPrefixes []string `mapstructure:"allowed_external_prefixes"`
}

type BlockstoreS3WebIdentity struct {
	SessionDuration     time.Duration `mapstructure:"session_duration"`
	SessionExpiryWindow time.Duration `mapstructure:"session_expiry_window"`
}

type BlockstoreS3 struct {
	S3AuthInfo                    `mapstructure:",squash"`
	Region                        string        `mapstructure:"region"`
	Endpoint                      string        `mapstructure:"endpoint"`
	MaxRetries                    int           `mapstructure:"max_retries"`
	ForcePathStyle                bool          `mapstructure:"force_path_style"`
	DiscoverBucketRegion          bool          `mapstructure:"discover_bucket_region"`
	SkipVerifyCertificateTestOnly bool          `mapstructure:"skip_verify_certificate_test_only"`
	ServerSideEncryption          string        `mapstructure:"server_side_encryption"`
	ServerSideEncryptionKmsKeyID  string        `mapstructure:"server_side_encryption_kms_key_id"`
	PreSignedExpiry               time.Duration `mapstructure:"pre_signed_expiry"`
	// Endpoint for pre-signed URLs, if set, will override the default pre-signed URL S3 endpoint (only for pre-sign URL generation)
	PreSignedEndpoint         string                   `mapstructure:"pre_signed_endpoint"`
	DisablePreSigned          bool                     `mapstructure:"disable_pre_signed"`
	DisablePreSignedUI        bool                     `mapstructure:"disable_pre_signed_ui"`
	DisablePreSignedMultipart bool                     `mapstructure:"disable_pre_signed_multipart"`
	ClientLogRetries          bool                     `mapstructure:"client_log_retries"`
	ClientLogRequest          bool                     `mapstructure:"client_log_request"`
	WebIdentity               *BlockstoreS3WebIdentity `mapstructure:"web_identity"`
}

type BlockstoreAzure struct {
	TryTimeout       time.Duration `mapstructure:"try_timeout"`
	StorageAccount   string        `mapstructure:"storage_account"`
	StorageAccessKey string        `mapstructure:"storage_access_key"`
	// Deprecated: Value ignored
	AuthMethodDeprecated string        `mapstructure:"auth_method"`
	PreSignedExpiry      time.Duration `mapstructure:"pre_signed_expiry"`
	DisablePreSigned     bool          `mapstructure:"disable_pre_signed"`
	DisablePreSignedUI   bool          `mapstructure:"disable_pre_signed_ui"`
	// Deprecated: Value ignored
	ChinaCloudDeprecated bool   `mapstructure:"china_cloud"`
	TestEndpointURL      string `mapstructure:"test_endpoint_url"`
	// Domain by default points to Azure default domain blob.core.windows.net, can be set to other Azure domains (China/Gov)
	Domain string `mapstructure:"domain"`
}
type BlockstoreGS struct {
	S3Endpoint                           string        `mapstructure:"s3_endpoint"`
	CredentialsFile                      string        `mapstructure:"credentials_file"`
	CredentialsJSON                      string        `mapstructure:"credentials_json"`
	PreSignedExpiry                      time.Duration `mapstructure:"pre_signed_expiry"`
	DisablePreSigned                     bool          `mapstructure:"disable_pre_signed"`
	DisablePreSignedUI                   bool          `mapstructure:"disable_pre_signed_ui"`
	ServerSideEncryptionCustomerSupplied string        `mapstructure:"server_side_encryption_customer_supplied"`
	ServerSideEncryptionKmsKeyID         string        `mapstructure:"server_side_encryption_kms_key_id"`

	// Dual adapter configuration for network-restricted access **experimental**
	DataCredentialsFile string `mapstructure:"data_credentials_file"`
	DataCredentialsJSON string `mapstructure:"data_credentials_json"`
}

type Blockstore struct {
	Signing struct {
		SecretKey SecureString `mapstructure:"secret_key"`
	} `mapstructure:"signing"`
	Type                   string           `mapstructure:"type"`
	DefaultNamespacePrefix *string          `mapstructure:"default_namespace_prefix"`
	Local                  *BlockstoreLocal `mapstructure:"local"`
	S3                     *BlockstoreS3    `mapstructure:"s3"`
	Azure                  *BlockstoreAzure `mapstructure:"azure"`
	GS                     *BlockstoreGS    `mapstructure:"gs"`
}

func (b *Blockstore) GetStorageIDs() []string {
	return []string{SingleBlockstoreID}
}

func (b *Blockstore) GetStorageByID(id string) AdapterConfig {
	if id != SingleBlockstoreID {
		return nil
	}

	return b
}

func (b *Blockstore) BlockstoreType() string {
	return b.Type
}

func (b *Blockstore) BlockstoreS3Params() (blockparams.S3, error) {
	var webIdentity *blockparams.S3WebIdentity
	if b.S3.WebIdentity != nil {
		webIdentity = &blockparams.S3WebIdentity{
			SessionDuration:     b.S3.WebIdentity.SessionDuration,
			SessionExpiryWindow: b.S3.WebIdentity.SessionExpiryWindow,
		}
	}

	var creds blockparams.S3Credentials
	if b.S3.Credentials != nil {
		creds.AccessKeyID = b.S3.Credentials.AccessKeyID.SecureValue()
		creds.SecretAccessKey = b.S3.Credentials.SecretAccessKey.SecureValue()
		creds.SessionToken = b.S3.Credentials.SessionToken.SecureValue()
	}

	return blockparams.S3{
		Region:                        b.S3.Region,
		Profile:                       b.S3.Profile,
		CredentialsFile:               b.S3.CredentialsFile,
		Credentials:                   creds,
		MaxRetries:                    b.S3.MaxRetries,
		Endpoint:                      b.S3.Endpoint,
		ForcePathStyle:                b.S3.ForcePathStyle,
		DiscoverBucketRegion:          b.S3.DiscoverBucketRegion,
		SkipVerifyCertificateTestOnly: b.S3.SkipVerifyCertificateTestOnly,
		ServerSideEncryption:          b.S3.ServerSideEncryption,
		ServerSideEncryptionKmsKeyID:  b.S3.ServerSideEncryptionKmsKeyID,
		PreSignedExpiry:               b.S3.PreSignedExpiry,
		PreSignedEndpoint:             b.S3.PreSignedEndpoint,
		DisablePreSigned:              b.S3.DisablePreSigned,
		DisablePreSignedUI:            b.S3.DisablePreSignedUI,
		DisablePreSignedMultipart:     b.S3.DisablePreSignedMultipart,
		ClientLogRetries:              b.S3.ClientLogRetries,
		ClientLogRequest:              b.S3.ClientLogRequest,
		WebIdentity:                   webIdentity,
	}, nil
}

func (b *Blockstore) BlockstoreLocalParams() (blockparams.Local, error) {
	localPath := b.Local.Path
	path, err := homedir.Expand(localPath)
	if err != nil {
		return blockparams.Local{}, fmt.Errorf("parse blockstore location URI %s: %w", localPath, err)
	}

	params := blockparams.Local(*b.Local)
	params.Path = path
	return params, nil
}

func (b *Blockstore) BlockstoreGSParams() (blockparams.GS, error) {
	var customerSuppliedKey []byte = nil
	if b.GS.ServerSideEncryptionCustomerSupplied != "" {
		v, err := hex.DecodeString(b.GS.ServerSideEncryptionCustomerSupplied)
		if err != nil {
			return blockparams.GS{}, err
		}
		if len(v) != gcpAESKeyLength {
			return blockparams.GS{}, ErrBadGCPCSEKValue
		}
		customerSuppliedKey = v
		if b.GS.ServerSideEncryptionKmsKeyID != "" {
			return blockparams.GS{}, ErrGCPEncryptKeyConflict
		}
	}

	credPath, err := homedir.Expand(b.GS.CredentialsFile)
	if err != nil {
		return blockparams.GS{}, fmt.Errorf("parse GS credentials path '%s': %w", b.GS.CredentialsFile, err)
	}

	var dataCredPath string
	if b.GS.DataCredentialsFile != "" {
		dataCredPath, err = homedir.Expand(b.GS.DataCredentialsFile)
		if err != nil {
			return blockparams.GS{}, fmt.Errorf("parse GS data credentials path '%s': %w", b.GS.DataCredentialsFile, err)
		}
	}

	return blockparams.GS{
		CredentialsFile:                      credPath,
		CredentialsJSON:                      b.GS.CredentialsJSON,
		PreSignedExpiry:                      b.GS.PreSignedExpiry,
		DisablePreSigned:                     b.GS.DisablePreSigned,
		DisablePreSignedUI:                   b.GS.DisablePreSignedUI,
		ServerSideEncryptionCustomerSupplied: customerSuppliedKey,
		ServerSideEncryptionKmsKeyID:         b.GS.ServerSideEncryptionKmsKeyID,
		DataCredentialsFile:                  dataCredPath,
		DataCredentialsJSON:                  b.GS.DataCredentialsJSON,
	}, nil
}

func (b *Blockstore) BlockstoreAzureParams() (blockparams.Azure, error) {
	if b.Azure.AuthMethodDeprecated != "" {
		logging.ContextUnavailable().Warn("blockstore.azure.auth_method is deprecated. Value is no longer used.")
	}
	if b.Azure.ChinaCloudDeprecated {
		logging.ContextUnavailable().Warn("blockstore.azure.china_cloud is deprecated. Value is no longer used. Please pass Domain = 'blob.core.chinacloudapi.cn'")
		b.Azure.Domain = "blob.core.chinacloudapi.cn"
	}
	return blockparams.Azure{
		StorageAccount:     b.Azure.StorageAccount,
		StorageAccessKey:   b.Azure.StorageAccessKey,
		TryTimeout:         b.Azure.TryTimeout,
		PreSignedExpiry:    b.Azure.PreSignedExpiry,
		TestEndpointURL:    b.Azure.TestEndpointURL,
		Domain:             b.Azure.Domain,
		DisablePreSigned:   b.Azure.DisablePreSigned,
		DisablePreSignedUI: b.Azure.DisablePreSignedUI,
	}, nil
}

func (b *Blockstore) BlockstoreDescription() string {
	return ""
}

func (b *Blockstore) GetDefaultNamespacePrefix() *string {
	return b.DefaultNamespacePrefix
}

func (b *Blockstore) IsBackwardsCompatible() bool {
	return false
}

func (b *Blockstore) ID() string {
	return SingleBlockstoreID
}

func (b *Blockstore) SigningKey() SecureString {
	return b.Signing.SecretKey
}

// GetActualStorageID - This returns the actual storageID of the storage
func GetActualStorageID(storageConfig StorageConfig, storageID string) string {
	if storageID == SingleBlockstoreID {
		if storage := storageConfig.GetStorageByID(SingleBlockstoreID); storage != nil {
			return storage.ID() // Will return the real actual ID
		}
	}
	return storageID
}

type Config interface {
	GetBaseConfig() *BaseConfig
	StorageConfig() StorageConfig
	AuthConfig() AuthConfig
	UIConfig() UIConfig
	Validate() error
	GetVersionContext() string
}

type StorageConfig interface {
	GetStorageByID(storageID string) AdapterConfig
	GetStorageIDs() []string
	SigningKey() SecureString
}

type AuthConfig interface {
	GetBaseAuthConfig() *BaseAuth
	GetAuthUIConfig() *AuthUIConfig
	GetLoginURLMethodConfigParam() string
	// UseUILoginPlaceholders Added this function to the interface because its implementation requires parameters from both BaseAuth and
	// AuthUIConfig, so neither struct alone could implement it.
	UseUILoginPlaceholders() bool
}

type UIConfig interface {
	IsUIEnabled() bool
	GetSnippets() []apiparams.CodeSnippet
	GetCustomViewers() []apiparams.CustomViewer
}

// BaseConfig - Output struct of configuration, used to validate.  If you read a key using a viper accessor
// rather than accessing a field of this struct, that key will *not* be validated.  So don't
// do that.
type BaseConfig struct {
	ListenAddress string `mapstructure:"listen_address"`
	TLS           struct {
		Enabled  bool   `mapstructure:"enabled"`
		CertFile string `mapstructure:"cert_file"`
		KeyFile  string `mapstructure:"key_file"`
	} `mapstructure:"tls"`

	Actions struct {
		// ActionsEnabled set to false will block any hook execution
		Enabled bool `mapstructure:"enabled"`
		Lua     struct {
			NetHTTPEnabled bool `mapstructure:"net_http_enabled"`
		} `mapstructure:"lua"`
		Env struct {
			Enabled bool   `mapstructure:"enabled"`
			Prefix  string `mapstructure:"prefix"`
		} `mapstructure:"env"`
	} `mapstructure:"actions"`
	Logging    Logging    `mapstructure:"logging"`
	Database   Database   `mapstructure:"database"`
	Blockstore Blockstore `mapstructure:"blockstore"`
	Committed  struct {
		LocalCache struct {
			SizeBytes             int64   `mapstructure:"size_bytes"`
			Dir                   string  `mapstructure:"dir"`
			MaxUploadersPerWriter int     `mapstructure:"max_uploaders_per_writer"`
			RangeProportion       float64 `mapstructure:"range_proportion"`
			MetaRangeProportion   float64 `mapstructure:"metarange_proportion"`
		} `mapstructure:"local_cache"`
		BlockStoragePrefix string `mapstructure:"block_storage_prefix"`
		Permanent          struct {
			MinRangeSizeBytes      uint64  `mapstructure:"min_range_size_bytes"`
			MaxRangeSizeBytes      uint64  `mapstructure:"max_range_size_bytes"`
			RangeRaggednessEntries float64 `mapstructure:"range_raggedness_entries"`
		} `mapstructure:"permanent"`
		SSTable struct {
			Memory struct {
				CacheSizeBytes int64 `mapstructure:"cache_size_bytes"`
			} `mapstructure:"memory"`
		} `mapstructure:"sstable"`
	} `mapstructure:"committed"`
	UGC struct {
		PrepareMaxFileSize int64         `mapstructure:"prepare_max_file_size"`
		PrepareInterval    time.Duration `mapstructure:"prepare_interval"`
	} `mapstructure:"ugc"`
	Graveler struct {
		EnsureReadableRootNamespace bool `mapstructure:"ensure_readable_root_namespace"`
		BatchDBIOTransactionMarkers bool `mapstructure:"batch_dbio_transaction_markers"`
		CompactionSensorThreshold   int  `mapstructure:"compaction_sensor_threshold"`
		RepositoryCache             struct {
			Size   int           `mapstructure:"size"`
			Expiry time.Duration `mapstructure:"expiry"`
			Jitter time.Duration `mapstructure:"jitter"`
		} `mapstructure:"repository_cache"`
		CommitCache struct {
			Size   int           `mapstructure:"size"`
			Expiry time.Duration `mapstructure:"expiry"`
			Jitter time.Duration `mapstructure:"jitter"`
		} `mapstructure:"commit_cache"`
		Background struct {
			RateLimit int `mapstructure:"rate_limit"`
		} `mapstructure:"background"`
		MaxBatchDelay time.Duration `mapstructure:"max_batch_delay"`
		// Parameters for tuning performance of concurrent branch
		// update operations.  These do not affect correctness or
		// liveness.  Internally this is "*most correct* branch
		// ownership" because this ownership may safely fail.  This
		// distinction is unimportant during configuration, so use a
		// shorter name.
		BranchOwnership ApproximatelyCorrectOwnership `mapstructure:"branch_ownership"`
	} `mapstructure:"graveler"`
	Gateways struct {
		S3 struct {
			DomainNames       Strings `mapstructure:"domain_name"`
			Region            string  `mapstructure:"region"`
			FallbackURL       string  `mapstructure:"fallback_url"`
			VerifyUnsupported bool    `mapstructure:"verify_unsupported"`
		} `mapstructure:"s3"`
	}
	Stats struct {
		Enabled       bool          `mapstructure:"enabled"`
		Address       string        `mapstructure:"address"`
		FlushInterval time.Duration `mapstructure:"flush_interval"`
		FlushSize     int           `mapstructure:"flush_size"`
		Extended      bool          `mapstructure:"extended"`
	} `mapstructure:"stats"`
	EmailSubscription struct {
		Enabled bool `mapstructure:"enabled"`
	} `mapstructure:"email_subscription"`
	Installation struct {
		FixedID                 string       `mapstructure:"fixed_id"`
		UserName                string       `mapstructure:"user_name"`
		AccessKeyID             SecureString `mapstructure:"access_key_id"`
		SecretAccessKey         SecureString `mapstructure:"secret_access_key"`
		AllowInterRegionStorage bool         `mapstructure:"allow_inter_region_storage"`
	} `mapstructure:"installation"`
	Security struct {
		CheckLatestVersion      bool          `mapstructure:"check_latest_version"`
		CheckLatestVersionCache time.Duration `mapstructure:"check_latest_version_cache"`
		AuditCheckInterval      time.Duration `mapstructure:"audit_check_interval"`
		AuditCheckURL           string        `mapstructure:"audit_check_url"`
	} `mapstructure:"security"`
	UsageReport struct {
		// Deprecated: Value ignored
		EnabledDeprecated bool          `mapstructure:"enabled"`
		FlushInterval     time.Duration `mapstructure:"flush_interval"`
	} `mapstructure:"usage_report"`
	// Modified by KAOS: kaos-lake settings (PRD novelcore/kaos#1217).
	KAOS struct {
		// AppUsers declares one user and access key per ML app, one JSON file each in Path
		// (pkg/auth/declared, F-06). Empty Path: off. Needs auth.ui_config.rbac "internal".
		AppUsers struct {
			Path     string        `mapstructure:"path"`
			Interval time.Duration `mapstructure:"interval"`
		} `mapstructure:"app_users"`
		// TokenIdentity accepts the identity provider's own tokens as bearer tokens
		// (pkg/auth/tokenid, F-03). Empty Issuer: off. Needs auth.ui_config.rbac "internal".
		TokenIdentity KAOSTokenIdentity `mapstructure:"token_identity"`
		// BrowserLogin signs people into the UI with the same identity provider (F-04). Empty
		// ClientID: off. Needs TokenIdentity.
		BrowserLogin KAOSBrowserLogin `mapstructure:"browser_login"`
		// WorkloadIdentity accepts the service-account tokens of ML workflow pods as their app
		// user, directly or exchanged for short-lived access keys (F-05). Empty Audience: off.
		// Needs AppUsers.
		WorkloadIdentity KAOSWorkloadIdentity `mapstructure:"workload_identity"`
		// Repositories keeps the platform's repositories in place (pkg/kaos/repos, PRD
		// novelcore/kaos#1283 F-01): DefaultDataset and each declared app's outputs repository,
		// created under StorageNamespacePrefix. Empty StorageNamespacePrefix: off.
		// Catalog serves the datasets read-only to pods of these namespaces, by their
		// service-account token (pkg/kaos/datacatalog, PRD novelcore/kaos#1283 D-05). Needs
		// WorkloadIdentity. Empty: off.
		Catalog struct {
			Namespaces []string `mapstructure:"namespaces"`
			// Workloads are single service accounts, each "<namespace>/<serviceaccount>", that
			// may read the catalog with a token whose audience is exactly
			// <workload_identity.audience>:<Project> (the pool's read API). The token is
			// accepted for the catalog only.
			Workloads []string `mapstructure:"workloads"`
			// Project is this lake's project name, which binds the audience of Workloads
			// tokens. Empty: kaos.token_identity.project. Required with Workloads.
			Project string `mapstructure:"project"`
		} `mapstructure:"catalog"`
		Repositories struct {
			StorageNamespacePrefix string `mapstructure:"storage_namespace_prefix"`
			StorageID              string `mapstructure:"storage_id"`
			DefaultDataset         string `mapstructure:"default_dataset"`
			// Location labels every repository under the prefix (kaos.location), for example
			// "europe-west1 · Belgium" (PRD novelcore/kaos#1283 D-10). Empty: no label.
			Location string `mapstructure:"location"`
			// LegacyRepository is the project repository that ML apps created before outputs
			// repositories still write to; every declared app user may read and write it
			// (pkg/auth/declared, PRD novelcore/kaos#1283 F-08). Empty: none.
			LegacyRepository string        `mapstructure:"legacy_repository"`
			Interval         time.Duration `mapstructure:"interval"`
			// RunBranchTTL is the age after which a run-* branch of a dataset a pipeline produces
			// is deleted: the branch a killed or cancelled run left. 0: never; otherwise at least
			// 24h. Default 168h (pkg/kaos/repos, PRD novelcore/kaos#1911 CON-03).
			RunBranchTTL time.Duration `mapstructure:"run_branch_ttl"`
			// KeepDays is the age in days after which the k-* tag of a version nothing promoted
			// is deleted from a dataset a pipeline produces. Default 30; 0: never.
			KeepDays int `mapstructure:"keep_days"`
			// RetentionInterval is the time between the passes that apply RunBranchTTL and
			// KeepDays. At least 5m; default 1h.
			RetentionInterval time.Duration `mapstructure:"retention_interval"`
		} `mapstructure:"repositories"`
		// UI holds settings of the web UI.
		UI struct {
			// ConsoleURL is the KAOS console; the UI header links back to it. Empty: no link.
			ConsoleURL string `mapstructure:"console_url"`
			// MLflowURL is the project's MLflow; an outputs repository's Model panel links to its
			// registered models and runs. Empty: no links.
			MLflowURL string `mapstructure:"mlflow_url"`
			// CORSOrigins are the exact origins (https://host) of the KAOS console that may read
			// this API from the browser: GET only, bearer token, never cookies (pkg/kaos/cors).
			// Empty: off.
			CORSOrigins []string `mapstructure:"cors_origins"`
		} `mapstructure:"ui"`
		// Meluxina accepts the staging snapshot of MeluXina's stager from pods of Namespaces,
		// by their service-account token (pkg/kaos/meluxina, PRD novelcore/kaos#1283 F-10).
		// Needs WorkloadIdentity. Empty: off.
		Meluxina struct {
			Namespaces []string `mapstructure:"namespaces"`
		} `mapstructure:"meluxina"`
		// Storage measures what the bucket holds under each repository's storage namespace, for
		// GET /kaos/v1/storage (pkg/kaos/storagesize, PRD novelcore/kaos#2777 F-26). On by default.
		Storage struct {
			// Interval is the time between two measurements. Default 1h; 0: off; otherwise at
			// least 1m.
			Interval time.Duration `mapstructure:"interval"`
			// MaxObjects is the most objects listed for one repository in one measurement; a
			// repository with more is reported incomplete. Default 2000000.
			MaxObjects int64 `mapstructure:"max_objects"`
		} `mapstructure:"storage"`
		// Sharing reads the datasets sibling projects share with this one (pkg/kaos/sharing,
		// PRD novelcore/kaos#1283 F-12). Empty PeersPath: off. Needs TokenIdentity.
		Sharing KAOSSharing `mapstructure:"sharing"`
		// DatasetEvents tells the project's ML apps that a dataset changed (pkg/kaos/datasetevents,
		// PRD novelcore/kaos#1283 D-05). Empty Namespace: off.
		DatasetEvents struct {
			// Namespace is the project's CI namespace, where the Workflow that re-renders the
			// apps' pipelines is created.
			Namespace string `mapstructure:"namespace"`
		} `mapstructure:"dataset_events"`
		// KaosLib holds the kaos-lib release record the operator publishes (kaos.kaos_lib.support,
		// PRD novelcore/kaos#2017 F-55). Support is opaque JSON that /kaos/v1/ui serves as
		// kaos_lib_support; absent: nothing is served. The support keys must be lowercase and contain
		// no dots, because viper lowercases and splits keys; the operator's Release struct keeps them so.
		KaosLib struct {
			Support map[string]any `mapstructure:"support"`
		} `mapstructure:"kaos_lib"`
		// Unknown collects kaos.* keys this build does not know. Config is decoded exactly (an
		// unknown key is an error), but a newer chart or operator may set a kaos.* key an older
		// image lacks; that must never stop the server from starting.
		Unknown map[string]any `mapstructure:",remain"`
	} `mapstructure:"kaos"`
}

// KAOSWorkloadIdentity configures workload tokens in pkg/auth/tokenid. Modified by KAOS (PRD
// novelcore/kaos#1217 F-05).
type KAOSWorkloadIdentity struct {
	// Audience the tokens must name: the audience of the pods' projected token.
	Audience string `mapstructure:"audience"`
	// Issuer of the tokens. Empty: the issuer of this server's own service-account token, that is
	// the cluster it runs in.
	Issuer string `mapstructure:"issuer"`
	// KeyTTL is how long an exchanged access key works.
	KeyTTL time.Duration `mapstructure:"key_ttl"`
}

// KAOSTokenIdentity configures pkg/auth/tokenid. Modified by KAOS (PRD novelcore/kaos#1217 F-03).
type KAOSTokenIdentity struct {
	Issuer    string   `mapstructure:"issuer"`
	Audiences []string `mapstructure:"audiences"`
	// GroupsClaim names the token claim listing the caller's groups (default "groups").
	GroupsClaim string `mapstructure:"groups_claim"`
	// Groups maps a value of the groups claim to a lakeFS group. A caller with no mapped value
	// is denied.
	Groups []struct {
		Claim string `mapstructure:"claim"`
		Group string `mapstructure:"group"`
	} `mapstructure:"groups"`
	// Project is this lakeFS's own project. A groups-claim value <prefix><project>:<role> for
	// another project, with a prefix from ConsumerClaimPrefixes, makes the caller a consumer of the
	// datasets shared with that project (PRD novelcore/kaos#1283 F-12).
	Project               string   `mapstructure:"project"`
	ConsumerClaimPrefixes []string `mapstructure:"consumer_claim_prefixes"`
}

// KAOSSharing configures pkg/kaos/sharing. Modified by KAOS (PRD novelcore/kaos#1283 F-12).
type KAOSSharing struct {
	// PeersPath is the JSON file naming this project and its sibling projects' lakeFS
	// endpoints, normally a mounted ConfigMap. Empty: sharing is off.
	PeersPath string `mapstructure:"peers_path"`
	// MachineKeyPath is this project's Zitadel machine key (JSON), which mints the token sent to
	// peers. Re-read on every mint.
	MachineKeyPath string `mapstructure:"machine_key_path"`
	// Interval is how often PeersPath is re-read (zero: 1m).
	Interval time.Duration `mapstructure:"interval"`
	// CacheTTL is how long a peer's answer is reused (zero: 60s).
	CacheTTL time.Duration `mapstructure:"cache_ttl"`
	// PeerUsersMax is how many apps of one reading project may hold a key here (zero: 64; PRD
	// novelcore/kaos#1911 D-44, kaos#2089).
	PeerUsersMax int `mapstructure:"peer_users_max"`
	// Unknown collects kaos.sharing.* keys this build does not know, so a newer chart cannot stop
	// the server from starting.
	Unknown map[string]any `mapstructure:",remain"`
}

// KAOSBrowserLogin configures the browser login of pkg/auth/tokenid. Modified by KAOS (PRD
// novelcore/kaos#1217 F-04).
type KAOSBrowserLogin struct {
	ClientID     string       `mapstructure:"client_id"`
	ClientSecret SecureString `mapstructure:"client_secret"`
	// RedirectURL is this server's /oidc/callback as the browser reaches it.
	RedirectURL string   `mapstructure:"redirect_url"`
	Scopes      []string `mapstructure:"scopes"`
}

func (c *BaseConfig) GetVersionContext() string {
	return "lakeFS"
}

func ValidateBlockstore(c *Blockstore) error {
	if c.Signing.SecretKey == "" {
		return fmt.Errorf("'blockstore.signing.secret_key: %w", ErrMissingRequiredKeys)
	}
	if c.Type == "" {
		return fmt.Errorf("'blockstore.type: %w", ErrMissingRequiredKeys)
	}
	return nil
}

// NewConfig - General (common) configuration
func NewConfig(cfgType string, c Config) (*BaseConfig, error) {
	// Inform viper of all expected fields.  Otherwise, it fails to deserialize from the
	// environment.
	SetDefaults(cfgType, c)
	err := Unmarshal(c)
	if err != nil {
		return nil, err
	}

	cfg := c.GetBaseConfig()
	// setup logging package
	logging.SetOutputFormat(cfg.Logging.Format)
	err = logging.SetOutputs(cfg.Logging.Output, cfg.Logging.FileMaxSizeMB, cfg.Logging.FilesKeep)
	if err != nil {
		return nil, err
	}
	logging.SetLevel(cfg.Logging.Level)
	return cfg, nil
}

func SetDefaults(cfgType string, c Config) {
	keys := GetStructKeys(reflect.TypeOf(c), "mapstructure", "squash")
	for _, key := range keys {
		viper.SetDefault(key, nil)
	}
	setBaseDefaults(cfgType)
}

func Unmarshal(c Config) error {
	return viper.UnmarshalExact(&c, DecoderConfig())
}

func DecoderConfig() viper.DecoderConfigOption {
	hook := viper.DecodeHook(
		mapstructure.ComposeDecodeHookFunc(
			DecodeStrings,
			mapstructure.StringToTimeDurationHookFunc(),
			DecodeStringToMap(),
			StringToStructHookFunc(),
			StringToSliceWithBracketHookFunc(),
		))
	return hook
}

func stringReverse(s string) string {
	chars := []rune(s)
	for i := 0; i < len(chars)/2; i++ {
		j := len(chars) - 1 - i
		chars[i], chars[j] = chars[j], chars[i]
	}
	return string(chars)
}

func (c *BaseConfig) ValidateDomainNames() error {
	domainStrings := c.Gateways.S3.DomainNames
	domainNames := make([]string, len(domainStrings))
	copy(domainNames, domainStrings)
	for i, d := range domainNames {
		domainNames[i] = stringReverse(d)
	}
	sort.Strings(domainNames)
	for i, d := range domainNames {
		domainNames[i] = stringReverse(d)
	}
	for i := 0; i < len(domainNames)-1; i++ {
		if strings.HasSuffix(domainNames[i+1], "."+domainNames[i]) {
			return fmt.Errorf("%w: %s, %s", ErrBadDomainNames, domainNames[i], domainNames[i+1])
		}
	}
	return nil
}

func (c *BaseConfig) GetBaseConfig() *BaseConfig {
	return c
}

func (c *BaseConfig) StorageConfig() StorageConfig {
	return &c.Blockstore
}

func (c *BaseConfig) Validate() error {
	missingKeys := ValidateMissingRequiredKeys(c, "mapstructure", "squash")
	if len(missingKeys) > 0 {
		return fmt.Errorf("%w: %v", ErrMissingRequiredKeys, missingKeys)
	}
	// Modified by KAOS: what pipelines leave in produced datasets (pkg/kaos/repos).
	if r := &c.KAOS.Repositories; r.RunBranchTTL != 0 && r.RunBranchTTL < 24*time.Hour {
		return fmt.Errorf("%w: kaos.repositories.run_branch_ttl is %s, 0 (never) or at least 24h is required", ErrBadConfiguration, r.RunBranchTTL)
	} else if r.KeepDays < 0 {
		return fmt.Errorf("%w: kaos.repositories.keep_days is %d, 0 (never) or more is required", ErrBadConfiguration, r.KeepDays)
	} else if r.RetentionInterval < 5*time.Minute {
		return fmt.Errorf("%w: kaos.repositories.retention_interval is %s, at least 5m is required", ErrBadConfiguration, r.RetentionInterval)
	}
	// Modified by KAOS: the measurement of stored sizes (pkg/kaos/storagesize).
	if s := c.KAOS.Storage; s.Interval != 0 && s.Interval < time.Minute {
		return fmt.Errorf("%w: kaos.storage.interval is %s, 0 (off) or at least 1m is required", ErrBadConfiguration, s.Interval)
	} else if s.MaxObjects <= 0 {
		return fmt.Errorf("%w: kaos.storage.max_objects is %d, more than 0 is required", ErrBadConfiguration, s.MaxObjects)
	}
	if err := validateCatalog(c.KAOS.Catalog.Workloads, c.KAOS.Catalog.Project, c.KAOS.TokenIdentity.Project); err != nil {
		return err
	}
	return ValidateBlockstore(&c.Blockstore)
}

const (
	gcpAESKeyLength = 32
)

type BaseAuth struct {
	Cache struct {
		Enabled bool          `mapstructure:"enabled"`
		Size    int           `mapstructure:"size"`
		TTL     time.Duration `mapstructure:"ttl"`
		Jitter  time.Duration `mapstructure:"jitter"`
	} `mapstructure:"cache"`
	Encrypt struct {
		SecretKey SecureString `mapstructure:"secret_key" validate:"required"`
		// Modified by KAOS: secrets stored under this key are re-encrypted with secret_key on start
		// (pkg/auth/rekey, PRD novelcore/kaos#1217 T-07).
		PreviousSecretKey SecureString `mapstructure:"previous_secret_key"`
	} `mapstructure:"encrypt"`
	API struct {
		// Endpoint for authorization operations
		Endpoint           string        `mapstructure:"endpoint"`
		Token              SecureString  `mapstructure:"token"`
		SupportsInvites    bool          `mapstructure:"supports_invites"`
		HealthCheckTimeout time.Duration `mapstructure:"health_check_timeout"`
		SkipHealthCheck    bool          `mapstructure:"skip_health_check"`
	} `mapstructure:"api"`
	AuthenticationAPI struct {
		// Endpoint for authentication operations
		Endpoint string `mapstructure:"endpoint"`
		// ExternalPrincipalAuth configuration related external principals
		ExternalPrincipalsEnabled bool `mapstructure:"external_principals_enabled"`
	} `mapstructure:"authentication_api"`
	RemoteAuthenticator struct {
		// Enabled if set true will enable remote authentication
		Enabled bool `mapstructure:"enabled"`
		// Endpoint URL of the remote authentication service (e.g. https://my-auth.example.com/auth)
		Endpoint string `mapstructure:"endpoint"`
		// DefaultUserGroup is the default group for the users authenticated by the remote service
		DefaultUserGroup string `mapstructure:"default_user_group"`
		// RequestTimeout timeout for remote authentication requests
		RequestTimeout time.Duration `mapstructure:"request_timeout"`
	} `mapstructure:"remote_authenticator"`
	OIDC                   OIDC                   `mapstructure:"oidc"`
	CookieAuthVerification CookieAuthVerification `mapstructure:"cookie_auth_verification"`
	// LogoutRedirectURL is the URL on which to mount the
	// server-side logout.
	LogoutRedirectURL string        `mapstructure:"logout_redirect_url"`
	LoginDuration     time.Duration `mapstructure:"login_duration"`
	LoginMaxDuration  time.Duration `mapstructure:"login_max_duration"`
}

type AuthUIConfig struct {
	RBAC                 string   `mapstructure:"rbac"`
	LoginURL             string   `mapstructure:"login_url"`
	LoginFailedMessage   string   `mapstructure:"login_failed_message"`
	FallbackLoginURL     *string  `mapstructure:"fallback_login_url"`
	FallbackLoginLabel   *string  `mapstructure:"fallback_login_label"`
	LoginCookieNames     []string `mapstructure:"login_cookie_names"`
	LogoutURL            string   `mapstructure:"logout_url"`
	UseLoginPlaceholders bool     `mapstructure:"use_login_placeholders"`
}

type Auth struct {
	BaseAuth     `mapstructure:",squash"`
	AuthUIConfig `mapstructure:"ui_config"`
}

type OIDC struct {
	// configure how users are handled on the lakeFS side:
	ValidateIDTokenClaims  map[string]string `mapstructure:"validate_id_token_claims"`
	DefaultInitialGroups   []string          `mapstructure:"default_initial_groups"`
	InitialGroupsClaimName string            `mapstructure:"initial_groups_claim_name"`
	FriendlyNameClaimName  string            `mapstructure:"friendly_name_claim_name"`
	PersistFriendlyName    bool              `mapstructure:"persist_friendly_name"`
}

// CookieAuthVerification is related to auth based on a cookie set by an external service
// TODO(isan) consolidate with OIDC
type CookieAuthVerification struct {
	// ValidateIDTokenClaims if set will validate the values (e.g., department: "R&D") exist in the token claims
	ValidateIDTokenClaims map[string]string `mapstructure:"validate_id_token_claims"`
	// DefaultInitialGroups is a list of groups to add to the user on the lakeFS side
	DefaultInitialGroups []string `mapstructure:"default_initial_groups"`
	// InitialGroupsClaimName comma separated list of groups to add to the user on the lakeFS side
	InitialGroupsClaimName string `mapstructure:"initial_groups_claim_name"`
	// FriendlyNameClaimName is the claim name to use as the user's friendly name in places like the UI
	FriendlyNameClaimName string `mapstructure:"friendly_name_claim_name"`
	// ExternalUserIDClaimName is the claim name to use as the user identifier with an IDP
	ExternalUserIDClaimName string `mapstructure:"external_user_id_claim_name"`
	// AuthSource tag each user with label of the IDP
	AuthSource string `mapstructure:"auth_source"`
	// PersistFriendlyName should we persist the friendly name in the KV store
	PersistFriendlyName bool `mapstructure:"persist_friendly_name"`
}

func (a *Auth) GetBaseAuthConfig() *BaseAuth {
	return &a.BaseAuth
}

func (a *Auth) GetAuthUIConfig() *AuthUIConfig {
	return &a.AuthUIConfig
}

func (a *Auth) GetLoginURLMethodConfigParam() string {
	return "none"
}

// UseUILoginPlaceholders returns true if the UI should use placeholders for login
// the UI should use placeholders just in case of LDAP, the other auth methods should have their own login page
func (a *Auth) UseUILoginPlaceholders() bool {
	return a.RemoteAuthenticator.Enabled || a.UseLoginPlaceholders
}

func (b *BaseAuth) IsAuthenticationTypeAPI() bool {
	return b.AuthenticationAPI.Endpoint != ""
}

func (b *BaseAuth) IsAuthTypeAPI() bool {
	return b.API.Endpoint != ""
}

func (b *BaseAuth) IsExternalPrincipalsEnabled() bool {
	// IsAuthTypeAPI must be true since the local auth service doesn't support external principals
	// ExternalPrincipalsEnabled indicates that the remote auth service enables external principals support since its optional extension
	return b.AuthenticationAPI.ExternalPrincipalsEnabled
}

func (u *AuthUIConfig) IsAuthBasic() bool {
	return u.RBAC == AuthRBACNone
}

func (u *AuthUIConfig) IsAuthUISimplified() bool {
	return u.RBAC == AuthRBACSimplified
}

func (u *AuthUIConfig) IsAdvancedAuth() bool {
	return u.RBAC == AuthRBACExternal || u.RBAC == AuthRBACInternal
}

type UI struct {
	// Enabled - control serving of embedded UI
	Enabled  bool        `mapstructure:"enabled"`
	Snippets []UISnippet `mapstructure:"snippets"`
}

type UISnippet struct {
	ID   string `mapstructure:"id"`
	Code string `mapstructure:"code"`
}

func (u *UI) IsUIEnabled() bool {
	return u.Enabled
}

func (u *UI) GetSnippets() []apiparams.CodeSnippet {
	return BuildCodeSnippets(u.Snippets)
}

func BuildCodeSnippets(s []UISnippet) []apiparams.CodeSnippet {
	snippets := make([]apiparams.CodeSnippet, 0, len(s))
	for _, item := range s {
		snippets = append(snippets, apiparams.CodeSnippet{
			ID:   item.ID,
			Code: item.Code,
		})
	}
	return snippets
}

func (u *UI) GetCustomViewers() []apiparams.CustomViewer {
	return nil
}

var dns1123Label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// CatalogProject returns the project that binds the audience of catalog workload tokens.
func CatalogProject(catalogProject, tokenIdentityProject string) string {
	if catalogProject != "" {
		return catalogProject
	}
	return tokenIdentityProject
}

// ParseCatalogWorkload splits "<namespace>/<serviceaccount>", both DNS-1123 labels.
func ParseCatalogWorkload(entry string) (ns, sa string, err error) {
	parts := strings.Split(entry, "/")
	if len(parts) != 2 || len(parts[0]) > 63 || len(parts[1]) > 63 || !dns1123Label.MatchString(parts[0]) || !dns1123Label.MatchString(parts[1]) {
		return "", "", fmt.Errorf("%w: kaos.catalog.workloads entry %q must be <namespace>/<serviceaccount>, both DNS-1123 labels", ErrBadConfiguration, entry)
	}
	return parts[0], parts[1], nil
}

func validateCatalog(workloads []string, project, tokenIdentityProject string) error {
	for _, w := range workloads {
		if _, _, err := ParseCatalogWorkload(w); err != nil {
			return err
		}
	}
	if len(workloads) > 0 && CatalogProject(project, tokenIdentityProject) == "" {
		return fmt.Errorf("%w: kaos.catalog.project (or kaos.token_identity.project) is required with kaos.catalog.workloads", ErrBadConfiguration)
	}
	if p := CatalogProject(project, tokenIdentityProject); len(workloads) > 0 && (len(p) > 63 || !dns1123Label.MatchString(p)) {
		return fmt.Errorf("%w: kaos.catalog.project %q must be a DNS-1123 label", ErrBadConfiguration, p)
	}
	return nil
}

package azure

import (
	"errors"
	"fmt"
	"time"

	"github.com/mitchellh/mapstructure"
)

const (
	defaultRealm      = "core.windows.net"
	defaultMaxRetries = 5
	defaultRetryDelay = "100ms"
)

type CredentialsType string

const (
	CredentialsTypeClientSecret = "client_secret"
	CredentialsTypeSharedKey    = "shared_key"
	CredentialsTypeDefault      = "default_credentials"
)

type Credentials struct {
	Type     CredentialsType `mapstructure:"type"`
	ClientID string          `mapstructure:"clientid"`
	TenantID string          `mapstructure:"tenantid"`
	Secret   string          `mapstructure:"secret"`
}

type DriverParameters struct {
	Credentials      Credentials `mapstructure:"credentials"`
	Container        string      `mapstructure:"container"`
	AccountName      string      `mapstructure:"accountname"`
	AccountKey       string      `mapstructure:"accountkey"`
	ConnectionString string      `mapstructure:"connectionstring"`
	Realm            string      `mapstructure:"realm"`
	RootDirectory    string      `mapstructure:"rootdirectory"`
	ServiceURL       string      `mapstructure:"serviceurl"`
	MaxRetries       int         `mapstructure:"max_retries"`
	RetryDelay       string      `mapstructure:"retry_delay"`
	SkipVerify       bool        `mapstructure:"skipverify"`
}

// validateRetrySettings checks the retry settings and returns the parsed
// retry delay. It is the single place that validates them, so callers who
// construct DriverParameters directly and pass it to New get the same checks
// as the map-based NewParameters path.
func (params *DriverParameters) validateRetrySettings() (time.Duration, error) {
	// -1 disables retries; anything below that has no meaning and would
	// silently abort copies and writes on the first attempt.
	if params.MaxRetries < -1 {
		return 0, fmt.Errorf("invalid max_retries value %d: must be -1 or greater", params.MaxRetries)
	}
	retryDelay, err := time.ParseDuration(params.RetryDelay)
	if err != nil {
		return 0, fmt.Errorf("invalid retry_delay value %q: %w", params.RetryDelay, err)
	}
	if retryDelay < 0 {
		return 0, fmt.Errorf("invalid retry_delay value %q: must not be negative", params.RetryDelay)
	}
	return retryDelay, nil
}

func NewParameters(parameters map[string]any) (*DriverParameters, error) {
	params, err := parseParameters(parameters)
	if err != nil {
		return nil, err
	}
	if _, err := params.validateRetrySettings(); err != nil {
		return nil, err
	}
	return params, nil
}

// parseParameters decodes the parameter map and fills in defaults, without
// validating the retry settings. The factory uses it directly and lets New
// validate, so RetryDelay is parsed once on that path instead of twice.
func parseParameters(parameters map[string]any) (*DriverParameters, error) {
	params := DriverParameters{
		Realm: defaultRealm,
	}
	if err := mapstructure.Decode(parameters, &params); err != nil {
		return nil, err
	}
	if params.AccountName == "" {
		return nil, errors.New("no accountname parameter provided")
	}
	if params.Container == "" {
		return nil, errors.New("no container parameter provider")
	}
	if params.ServiceURL == "" {
		params.ServiceURL = fmt.Sprintf("https://%s.blob.%s", params.AccountName, params.Realm)
	}
	if params.MaxRetries == 0 {
		params.MaxRetries = defaultMaxRetries
	}
	if params.RetryDelay == "" {
		params.RetryDelay = defaultRetryDelay
	}
	return &params, nil
}

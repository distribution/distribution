package configuration

import (
	"bytes"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
	"go.yaml.in/yaml/v2"
)

// configStruct is a canonical example configuration, which should map to configYamlV0_1
var configStruct = Configuration{
	Version: "0.1",
	Log: Log{
		Level:  "info",
		Fields: map[string]any{"environment": "test"},
	},
	Storage: Storage{
		"somedriver": Parameters{
			"string1": "string-value1",
			"string2": "string-value2",
			"bool1":   true,
			"bool2":   false,
			"nil1":    nil,
			"int1":    42,
			"url1":    "https://foo.example.com",
			"path1":   "/some-path",
		},
		"tag": Parameters{
			"concurrencylimit": 10,
		},
	},
	Auth: Auth{
		"silly": Parameters{
			"realm":   "silly",
			"service": "silly",
		},
	},
	Notifications: Notifications{
		Endpoints: []Endpoint{
			{
				Name: "endpoint-1",
				URL:  "http://example.com",
				Headers: http.Header{
					"Authorization": []string{"Bearer <example>"},
				},
				IgnoredMediaTypes: []string{"application/octet-stream"},
				Ignore: Ignore{
					MediaTypes: []string{"application/octet-stream"},
					Actions:    []string{"pull"},
				},
				PropagateBaggage: true,
			},
		},
	},
	Catalog: Catalog{
		MaxEntries: 1000,
	},
	HTTP: HTTP{
		TLS: TLS{
			ClientCAs:  []string{"/path/to/ca.pem"},
			ClientAuth: ClientAuthVerifyClientCertIfGiven,
		},
		Headers: http.Header{
			"X-Content-Type-Options": []string{"nosniff"},
		},
		HTTP2: HTTP2{
			Disabled: false,
		},
		H2C: H2C{
			Enabled: true,
		},
	},
	Tags: Tags{
		MaxTags: 1000,
	},
	Redis: Redis{
		Options: RedisOptions{
			Addrs:           []string{"localhost:6379"},
			Username:        "alice",
			Password:        "123456",
			DB:              1,
			MaxIdleConns:    16,
			PoolSize:        64,
			ConnMaxIdleTime: time.Second * 300,
			DialTimeout:     time.Millisecond * 10,
			ReadTimeout:     time.Millisecond * 10,
			WriteTimeout:    time.Millisecond * 10,
		},
		TLS: RedisTLSOptions{
			Certificate: "/foo/cert.crt",
			Key:         "/foo/key.pem",
			RootCAs:     []string{"/path/to/ca.pem"},
		},
	},
	Validation: Validation{
		Manifests: ValidationManifests{
			Indexes: ValidationIndexes{
				Platforms: "none",
			},
		},
	},
}

// configYamlV0_1 is a Version 0.1 yaml document representing configStruct
const configYamlV0_1 = `
version: 0.1
log:
  level: info
  fields:
    environment: test
storage:
  somedriver:
    string1: string-value1
    string2: string-value2
    bool1: true
    bool2: false
    nil1: ~
    int1: 42
    url1: "https://foo.example.com"
    path1: "/some-path"
  tag:
    concurrencylimit: 10
auth:
  silly:
    realm: silly
    service: silly
notifications:
  endpoints:
    - name: endpoint-1
      url:  http://example.com
      headers:
        Authorization: [Bearer <example>]
      ignoredmediatypes:
        - application/octet-stream
      ignore:
        mediatypes:
           - application/octet-stream
        actions:
           - pull
      propagatebaggage: true
tags:
  maxtags: 1000
http:
  tls:
    clientcas:
      - /path/to/ca.pem
    clientauth: verify-client-cert-if-given
  headers:
    X-Content-Type-Options: [nosniff]
redis:
  tls:
    certificate: /foo/cert.crt
    key: /foo/key.pem
    rootcas:
      - /path/to/ca.pem
  addrs: [localhost:6379]
  username: alice
  password: "123456"
  db: 1
  maxidleconns: 16
  poolsize: 64
  connmaxidletime: 300s
  dialtimeout: 10ms
  readtimeout: 10ms
  writetimeout: 10ms
validation:
  manifests:
    indexes:
      platforms: none
`

// inmemoryConfigYamlV0_1 is a Version 0.1 yaml document specifying an inmemory
// storage driver with no parameters
const inmemoryConfigYamlV0_1 = `
version: 0.1
log:
  level: info
storage: inmemory
auth:
  silly:
    realm: silly
    service: silly
notifications:
  endpoints:
    - name: endpoint-1
      url:  http://example.com
      headers:
        Authorization: [Bearer <example>]
      ignoredmediatypes:
        - application/octet-stream
      ignore:
        mediatypes:
           - application/octet-stream
        actions:
           - pull
      propagatebaggage: true
tags:
  maxtags: 1000
http:
  headers:
    X-Content-Type-Options: [nosniff]
validation:
  manifests:
    indexes:
      platforms: none
`

type ConfigSuite struct {
	suite.Suite
	expectedConfig *Configuration
}

func TestConfigSuite(t *testing.T) {
	suite.Run(t, new(ConfigSuite))
}

func (suite *ConfigSuite) SetupTest() {
	suite.expectedConfig = copyConfig(configStruct)
}

func (suite *ConfigSuite) TestValidateDoesNotApplyDefaults() {
	cfg := Configuration{Storage: Storage{"inmemory": {}}}
	suite.Require().NoError(cfg.Validate())
	suite.Require().Equal(Configuration{Storage: Storage{"inmemory": {}}}, cfg)
}

// TestMarshalRoundtrip validates that configStruct can be marshaled and
// unmarshaled without changing any parameters
func (suite *ConfigSuite) TestMarshalRoundtrip() {
	configBytes, err := yaml.Marshal(suite.expectedConfig)
	suite.Require().NoError(err)
	config, err := Parse(bytes.NewReader(configBytes))
	suite.T().Log(string(configBytes))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseSimple validates that configYamlV0_1 can be parsed into a struct
// matching configStruct
func (suite *ConfigSuite) TestParseSimple() {
	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseInmemory validates that configuration yaml with storage provided as
// a string can be parsed into a Configuration struct with no storage parameters
func (suite *ConfigSuite) TestParseInmemory() {
	suite.expectedConfig.Storage = Storage{"inmemory": Parameters{}}
	suite.expectedConfig.Log.Fields = nil
	suite.expectedConfig.HTTP.TLS.ClientCAs = nil
	suite.expectedConfig.HTTP.TLS.ClientAuth = ""
	suite.expectedConfig.Redis = Redis{}

	config, err := Parse(bytes.NewReader([]byte(inmemoryConfigYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseIncomplete validates that an incomplete yaml configuration cannot
// be parsed without providing environment variables to fill in the missing
// components.
func (suite *ConfigSuite) TestParseIncomplete() {
	incompleteConfigYaml := "version: 0.1"
	_, err := Parse(bytes.NewReader([]byte(incompleteConfigYaml)))
	suite.Require().EqualError(err, "no storage configuration provided")

	suite.expectedConfig.Log.Fields = nil
	suite.expectedConfig.Storage = Storage{"filesystem": Parameters{"rootdirectory": "/tmp/testroot"}}
	suite.expectedConfig.Auth = Auth{"silly": Parameters{"realm": "silly"}}
	suite.expectedConfig.Notifications = Notifications{}
	suite.expectedConfig.HTTP.Headers = nil
	suite.expectedConfig.HTTP.TLS.ClientCAs = nil
	suite.expectedConfig.HTTP.TLS.ClientAuth = ""
	suite.expectedConfig.Redis = Redis{}
	suite.expectedConfig.Validation.Manifests.Indexes.Platforms = ""

	// Note: this also tests that REGISTRY_STORAGE and
	// REGISTRY_STORAGE_FILESYSTEM_ROOTDIRECTORY can be used together
	suite.T().Setenv("REGISTRY_STORAGE", "filesystem")
	suite.T().Setenv("REGISTRY_STORAGE_FILESYSTEM_ROOTDIRECTORY", "/tmp/testroot")
	suite.T().Setenv("REGISTRY_AUTH", "silly")
	suite.T().Setenv("REGISTRY_AUTH_SILLY_REALM", "silly")

	config, err := Parse(bytes.NewReader([]byte(incompleteConfigYaml)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

func (suite *ConfigSuite) TestConflictingAuthProviders() {
	const want = "multiple auth providers configured: [htpasswd silly]"
	var auth Auth
	err := yaml.Unmarshal([]byte("htpasswd: {}\nsilly: {}"), &auth)
	suite.Require().EqualError(err, want)

	auth = Auth{"htpasswd": {}, "silly": {}}
	_, err = yaml.Marshal(auth)
	suite.Require().EqualError(err, want)
	suite.Require().PanicsWithError(want, func() { auth.Type() })

	const base = "version: 0.1\nstorage: inmemory\n"
	suite.T().Setenv("REGISTRY_AUTH_SILLY_REALM", "test")
	_, err = Parse(strings.NewReader(base + "auth:\n  htpasswd:\n    path: /etc/htpasswd"))
	suite.Require().EqualError(err, want)

	suite.T().Setenv("REGISTRY_AUTH_HTPASSWD_PATH", "/etc/htpasswd")
	_, err = Parse(strings.NewReader(base))
	suite.Require().EqualError(err, want)
}

func (suite *ConfigSuite) TestParseAuthOverride() {
	const config = "version: 0.1\nstorage: inmemory\nauth: none"
	suite.T().Setenv("REGISTRY_AUTH_HTPASSWD_PATH", "/etc/htpasswd")

	_, err := Parse(strings.NewReader(config))
	suite.Require().ErrorContains(err, "multiple auth")

	// Replacing the auth section explicitly selects a single provider.
	suite.T().Setenv("REGISTRY_AUTH", "htpasswd")
	cfg, err := Parse(strings.NewReader(config))
	suite.Require().NoError(err)
	suite.Require().Equal(Auth{"htpasswd": {"path": "/etc/htpasswd"}}, cfg.Auth)
}

// TestParseWithSameEnvStorage validates that providing environment variables
// that match the given storage type will only include environment-defined
// parameters and remove yaml-defined parameters
func (suite *ConfigSuite) TestParseWithSameEnvStorage() {
	suite.expectedConfig.Storage = Storage{"somedriver": Parameters{"region": "us-east-1"}}

	suite.T().Setenv("REGISTRY_STORAGE", "somedriver")
	suite.T().Setenv("REGISTRY_STORAGE_SOMEDRIVER_REGION", "us-east-1")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseWithDifferentEnvStorageParams validates that providing environment variables that change
// and add to the given storage parameters will change and add parameters to the parsed
// Configuration struct
func (suite *ConfigSuite) TestParseWithDifferentEnvStorageParams() {
	suite.expectedConfig.Storage.setParameter("string1", "us-west-1")
	suite.expectedConfig.Storage.setParameter("bool1", true)
	suite.expectedConfig.Storage.setParameter("newparam", "some Value")

	suite.T().Setenv("REGISTRY_STORAGE_SOMEDRIVER_STRING1", "us-west-1")
	suite.T().Setenv("REGISTRY_STORAGE_SOMEDRIVER_BOOL1", "true")
	suite.T().Setenv("REGISTRY_STORAGE_SOMEDRIVER_NEWPARAM", "some Value")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseWithDifferentEnvStorageType validates that providing an environment variable that
// changes the storage type will be reflected in the parsed Configuration struct
func (suite *ConfigSuite) TestParseWithDifferentEnvStorageType() {
	suite.expectedConfig.Storage = Storage{"inmemory": Parameters{}}

	suite.T().Setenv("REGISTRY_STORAGE", "inmemory")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseWithDifferentEnvStorageTypeAndParams validates that providing an environment variable
// that changes the storage type will be reflected in the parsed Configuration struct and that
// environment storage parameters will also be included
func (suite *ConfigSuite) TestParseWithDifferentEnvStorageTypeAndParams() {
	suite.expectedConfig.Storage = Storage{"filesystem": Parameters{}}
	suite.expectedConfig.Storage.setParameter("rootdirectory", "/tmp/testroot")

	suite.T().Setenv("REGISTRY_STORAGE_FILESYSTEM_ROOTDIRECTORY", "/tmp/testroot")
	_, err := Parse(strings.NewReader(configYamlV0_1))
	suite.Require().EqualError(err, "must provide exactly one storage type. Provided: [filesystem somedriver]")

	// Replacing the storage section explicitly selects a single driver.
	suite.T().Setenv("REGISTRY_STORAGE", "filesystem")
	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseWithSameEnvLoglevel validates that providing an environment variable defining the log
// level to the same as the one provided in the yaml will not change the parsed Configuration struct
func (suite *ConfigSuite) TestParseWithSameEnvLoglevel() {
	suite.T().Setenv("REGISTRY_LOGLEVEL", "info")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseWithDifferentEnvLoglevel validates that providing an environment variable defining the
// log level will override the value provided in the yaml document
func (suite *ConfigSuite) TestParseWithDifferentEnvLoglevel() {
	suite.expectedConfig.Log.Level = "error"

	suite.T().Setenv("REGISTRY_LOG_LEVEL", "error")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseInvalidLoglevel validates that the parser will fail to parse a
// configuration if the loglevel is malformed
func (suite *ConfigSuite) TestParseInvalidLoglevel() {
	invalidConfigYaml := "version: 0.1\nloglevel: derp\nstorage: inmemory"
	_, err := Parse(bytes.NewReader([]byte(invalidConfigYaml)))
	suite.Require().Error(err)

	suite.T().Setenv("REGISTRY_LOGLEVEL", "derp")

	_, err = Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().Error(err)
}

// TestParseInvalidVersion validates that the parser will fail to parse a newer configuration
// version than the CurrentVersion
func (suite *ConfigSuite) TestParseInvalidVersion() {
	suite.expectedConfig.Version = MajorMinorVersion(CurrentVersion.Major(), CurrentVersion.Minor()+1)
	configBytes, err := yaml.Marshal(suite.expectedConfig)
	suite.Require().NoError(err)
	_, err = Parse(bytes.NewReader(configBytes))
	suite.Require().Error(err)
}

// TestParseExtraneousVars validates that environment variables referring to
// nonexistent variables don't cause side effects.
func (suite *ConfigSuite) TestParseExtraneousVars() {
	// Environment variables which shouldn't set config items
	suite.T().Setenv("REGISTRY_DUCKS", "quack")
	suite.T().Setenv("REGISTRY_REPORTING_ASDF", "ghjk")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseEnvVarImplicitMaps validates that environment variables can set
// values in maps that don't already exist.
func (suite *ConfigSuite) TestParseEnvVarImplicitMaps() {
	readonly := make(map[string]any)
	readonly["enabled"] = true

	maintenance := make(map[string]any)
	maintenance["readonly"] = readonly

	suite.expectedConfig.Storage["maintenance"] = maintenance

	suite.T().Setenv("REGISTRY_STORAGE_MAINTENANCE_READONLY_ENABLED", "true")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseEnvWrongTypeMap validates that incorrectly attempting to unmarshal a
// string over existing map fails.
func (suite *ConfigSuite) TestParseEnvWrongTypeMap() {
	suite.T().Setenv("REGISTRY_STORAGE_SOMEDRIVER", "somestring")

	_, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().Error(err)
}

// TestParseEnvWrongTypeStruct validates that incorrectly attempting to
// unmarshal a string into a struct fails.
func (suite *ConfigSuite) TestParseEnvWrongTypeStruct() {
	suite.T().Setenv("REGISTRY_STORAGE_LOG", "somestring")

	_, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().Error(err)
}

// TestParseEnvWrongTypeSlice validates that incorrectly attempting to
// unmarshal a string into a slice fails.
func (suite *ConfigSuite) TestParseEnvWrongTypeSlice() {
	suite.T().Setenv("REGISTRY_LOG_HOOKS", "somestring")

	_, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().Error(err)
}

// TestParseEnvMany tests several environment variable overrides.
// The result is not checked - the goal of this test is to detect panics
// from misuse of reflection.
func (suite *ConfigSuite) TestParseEnvMany() {
	suite.T().Setenv("REGISTRY_VERSION", "0.1")
	suite.T().Setenv("REGISTRY_LOG_LEVEL", "debug")
	suite.T().Setenv("REGISTRY_LOG_FORMATTER", "json")
	suite.T().Setenv("REGISTRY_LOG_HOOKS", "json")
	suite.T().Setenv("REGISTRY_LOG_FIELDS", "abc: xyz")
	suite.T().Setenv("REGISTRY_LOG_HOOKS", "- type: asdf")
	suite.T().Setenv("REGISTRY_LOGLEVEL", "debug")
	suite.T().Setenv("REGISTRY_STORAGE", "somedriver")
	suite.T().Setenv("REGISTRY_AUTH_SILLY", "param1: value1")
	suite.T().Setenv("REGISTRY_AUTH_SILLY_VALUE2", "value2")

	_, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
}

// TestParseEnvInlinedStruct tests whether environment variables are properly matched to fields in inlined structs.
func (suite *ConfigSuite) TestParseEnvInlinedStruct() {
	suite.expectedConfig.Redis.Options.Username = "bob"
	suite.expectedConfig.Redis.Options.Password = "password123"

	// Test without inlined struct name in the env variable name
	suite.T().Setenv("REGISTRY_REDIS_USERNAME", "bob")
	// Test with the inlined struct name in the env variable name, for backward compatibility
	suite.T().Setenv("REGISTRY_REDIS_OPTIONS_PASSWORD", "password123")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseEnvSliceElement validates that environment variables can replace
// and append slice elements by index.
func (suite *ConfigSuite) TestParseEnvSliceElement() {
	suite.expectedConfig.HTTP.TLS.ClientCAs = []string{"/path/to/other-ca.pem", "/path/to/new-ca.pem"}
	suite.expectedConfig.Redis.Options.Addrs = []string{"redis-0:6379"}
	suite.expectedConfig.Notifications.Endpoints = append(suite.expectedConfig.Notifications.Endpoints, Endpoint{
		Name: "endpoint-2",
		URL:  "http://example.org",
	})

	suite.T().Setenv("REGISTRY_HTTP_TLS_CLIENTCAS_0", "/path/to/other-ca.pem")
	suite.T().Setenv("REGISTRY_HTTP_TLS_CLIENTCAS_1", "/path/to/new-ca.pem")
	suite.T().Setenv("REGISTRY_REDIS_ADDRS_0", "redis-0:6379")
	suite.T().Setenv("REGISTRY_NOTIFICATIONS_ENDPOINTS_1", "{name: endpoint-2, url: http://example.org}")

	config, err := Parse(bytes.NewReader([]byte(configYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

// TestParseEnvSliceElementEmptySlice validates that environment variables can
// populate a slice that is not set in the yaml configuration.
func (suite *ConfigSuite) TestParseEnvSliceElementEmptySlice() {
	suite.expectedConfig.Storage = Storage{"inmemory": Parameters{}}
	suite.expectedConfig.Log.Fields = nil
	suite.expectedConfig.HTTP.TLS.ClientCAs = []string{"/path/to/ca.pem"}
	suite.expectedConfig.HTTP.TLS.ClientAuth = ""
	suite.expectedConfig.Redis = Redis{}

	suite.T().Setenv("REGISTRY_HTTP_TLS_CLIENTCAS_0", "/path/to/ca.pem")

	config, err := Parse(bytes.NewReader([]byte(inmemoryConfigYamlV0_1)))
	suite.Require().NoError(err)
	suite.Require().Equal(suite.expectedConfig, config)
}

func checkStructs(tt *testing.T, t reflect.Type, structsChecked map[string]struct{}) {
	tt.Helper()

	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Map || t.Kind() == reflect.Slice {
		t = t.Elem()
	}

	if t.Kind() != reflect.Struct {
		return
	}
	if _, present := structsChecked[t.String()]; present {
		// Already checked this type
		return
	}

	structsChecked[t.String()] = struct{}{}

	byUpperCase := make(map[string]int)
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)

		name, _, _ := strings.Cut(sf.Tag.Get("yaml"), ",")
		if name != "-" && strings.ContainsAny(name, "_-") {
			tt.Fatalf("yaml field name contains an underscore or hyphen: %s", name)
		}
		upper := strings.ToUpper(sf.Name)
		if _, present := byUpperCase[upper]; present {
			tt.Fatalf("field name collision in configuration object: %s", sf.Name)
		}
		byUpperCase[upper] = i

		checkStructs(tt, sf.Type, structsChecked)
	}
}

// TestValidateConfigStruct makes sure that the config struct has no members
// with yaml tags that would be ambiguous to the environment variable parser.
func (suite *ConfigSuite) TestValidateConfigStruct() {
	structsChecked := make(map[string]struct{})
	checkStructs(suite.T(), reflect.TypeFor[Configuration](), structsChecked)
}

func copyConfig(config Configuration) *Configuration {
	configCopy := new(Configuration)

	configCopy.Version = MajorMinorVersion(config.Version.Major(), config.Version.Minor())
	configCopy.Loglevel = config.Loglevel
	configCopy.Log = config.Log
	configCopy.Catalog = config.Catalog
	configCopy.Log.Fields = make(map[string]any, len(config.Log.Fields))
	maps.Copy(configCopy.Log.Fields, config.Log.Fields)

	configCopy.Storage = Storage{config.Storage.Type(): Parameters{}}
	for k, v := range config.Storage.Parameters() {
		configCopy.Storage.setParameter(k, v)
	}
	for k, v := range config.Storage.TagParameters() {
		configCopy.Storage.setTagParameter(k, v)
	}

	configCopy.Auth = Auth{config.Auth.Type(): Parameters{}}
	for k, v := range config.Auth.Parameters() {
		configCopy.Auth.setParameter(k, v)
	}

	configCopy.Notifications = Notifications{Endpoints: []Endpoint{}}
	configCopy.Notifications.Endpoints = append(configCopy.Notifications.Endpoints, config.Notifications.Endpoints...)

	configCopy.HTTP.Headers = make(http.Header)
	maps.Copy(configCopy.HTTP.Headers, config.HTTP.Headers)
	configCopy.HTTP.TLS.ClientCAs = make([]string, 0, len(config.HTTP.TLS.ClientCAs))
	configCopy.HTTP.TLS.ClientCAs = append(configCopy.HTTP.TLS.ClientCAs, config.HTTP.TLS.ClientCAs...)
	configCopy.HTTP.TLS.ClientAuth = config.HTTP.TLS.ClientAuth

	configCopy.Redis = config.Redis
	configCopy.Redis.TLS.Certificate = config.Redis.TLS.Certificate
	configCopy.Redis.TLS.Key = config.Redis.TLS.Key
	configCopy.Redis.TLS.RootCAs = make([]string, 0, len(config.Redis.TLS.RootCAs))
	configCopy.Redis.TLS.RootCAs = append(configCopy.Redis.TLS.RootCAs, config.Redis.TLS.RootCAs...)

	configCopy.Validation = Validation{
		Enabled:   config.Validation.Enabled,
		Disabled:  config.Validation.Disabled,
		Manifests: config.Validation.Manifests,
	}

	configCopy.Tags = config.Tags

	return configCopy
}

func (suite *ConfigSuite) TestParseMaxTags() {
	const config = "version: 0.1\nstorage: inmemory\ntags: {maxtags: -1}\n"
	_, err := Parse(strings.NewReader(config))
	suite.Require().EqualError(err, "maxtags limit must be a non-negative integer value")

	suite.T().Setenv("REGISTRY_TAGS_MAXTAGS", "0")
	cfg, err := Parse(strings.NewReader(config))
	suite.Require().NoError(err)
	suite.Require().Equal(defaultMaxTags, cfg.Tags.MaxTags)
}

func (suite *ConfigSuite) TestParseCatalogMaxEntries() {
	const config = "version: 0.1\nstorage: inmemory\ncatalog: {maxentries: -1}\n"
	_, err := Parse(strings.NewReader(config))
	suite.Require().EqualError(err, "maxentries limit must be a non-negative integer value")

	suite.T().Setenv("REGISTRY_CATALOG_MAXENTRIES", "0")
	cfg, err := Parse(strings.NewReader(config))
	suite.Require().NoError(err)
	suite.Require().Equal(defaultMaxEntries, cfg.Catalog.MaxEntries)
}

func TestParseNegativeHealthCheckInterval(t *testing.T) {
	for name, health := range map[string]string{
		"file":          "health:\n  file:\n    - interval: -5s\n      file: /tmp/x\n",
		"http":          "health:\n  http:\n    - interval: -5s\n      uri: http://example.com\n",
		"tcp":           "health:\n  tcp:\n    - interval: -5s\n      addr: localhost:80\n",
		"storagedriver": "health:\n  storagedriver:\n    enabled: true\n    interval: -5s\n",
	} {
		t.Run(name, func(t *testing.T) {
			y := "version: 0.1\nstorage:\n  inmemory: {}\n" + health
			if _, err := Parse(strings.NewReader(y)); err == nil {
				t.Fatal("expected error for negative health check interval")
			}
		})
	}
}

func TestParseNegativeDrainTimeout(t *testing.T) {
	const config = "version: 0.1\nstorage: {inmemory: {}}\nhttp: {draintimeout: -5s}\n"
	if _, err := Parse(strings.NewReader(config)); err == nil {
		t.Fatal("expected error for negative draintimeout")
	}

	t.Setenv("REGISTRY_HTTP_DRAINTIMEOUT", "0s")
	if _, err := Parse(strings.NewReader(config)); err != nil {
		t.Fatalf("zero draintimeout should be accepted: %v", err)
	}
}

func TestParseProxyTLS(t *testing.T) {
	const config = `version: 0.1
storage: {inmemory: {}}
proxy:
  remoteurl: https://registry.example
  tls:
    rootcas: [ca.pem]
    insecureskipverify: true
`
	cfg, err := Parse(strings.NewReader(config))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Proxy.TLS.InsecureSkipVerify || !reflect.DeepEqual(cfg.Proxy.TLS.RootCAs, []string{"ca.pem"}) {
		t.Fatalf("unexpected proxy TLS settings: %+v", cfg.Proxy.TLS)
	}
	t.Setenv("REGISTRY_PROXY_TLS_INSECURESKIPVERIFY", "false")
	cfg, err = Parse(strings.NewReader(config))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Proxy.TLS.InsecureSkipVerify {
		t.Fatal("environment override did not disable insecureskipverify")
	}
}

func TestParseNegativeHealthCheckThresholdAndTimeout(t *testing.T) {
	for name, health := range map[string]string{
		"file threshold":          "health:\n  file:\n    - threshold: -1\n      file: /tmp/x\n",
		"http threshold":          "health:\n  http:\n    - threshold: -1\n      uri: http://example.com\n",
		"tcp threshold":           "health:\n  tcp:\n    - threshold: -1\n      addr: localhost:80\n",
		"storagedriver threshold": "health:\n  storagedriver:\n    enabled: true\n    threshold: -1\n",
		"http timeout":            "health:\n  http:\n    - timeout: -5s\n      uri: http://example.com\n",
		"tcp timeout":             "health:\n  tcp:\n    - timeout: -5s\n      addr: localhost:80\n",
	} {
		t.Run(name, func(t *testing.T) {
			y := "version: 0.1\nstorage:\n  inmemory: {}\n" + health
			if _, err := Parse(strings.NewReader(y)); err == nil {
				t.Fatal("expected error for negative health check threshold/timeout")
			}
		})
	}
}

func TestParseNegativeBlobDescriptorSize(t *testing.T) {
	for name, cache := range map[string]string{
		"blobdescriptor": "blobdescriptor: inmemory",
		"layerinfo":      "layerinfo: inmemory",
	} {
		t.Run(name, func(t *testing.T) {
			y := "version: 0.1\nstorage:\n  inmemory: {}\n  cache:\n    " + cache + "\n    blobdescriptorsize: -1\n"
			if _, err := Parse(strings.NewReader(y)); err == nil || !strings.Contains(err.Error(), "blobdescriptorsize must be a non-negative integer value") {
				t.Fatalf("expected blobdescriptorsize validation error, got %v", err)
			}
		})
	}

	// The size only applies to the in-memory cache; other providers ignore
	// it, and zero keeps its existing meaning (unlimited).
	for name, cache := range map[string]string{
		"redis ignores size": "blobdescriptor: redis\n    blobdescriptorsize: -1",
		"zero is unlimited":  "blobdescriptor: inmemory\n    blobdescriptorsize: 0",
	} {
		t.Run(name, func(t *testing.T) {
			y := "version: 0.1\nstorage:\n  inmemory: {}\n  cache:\n    " + cache + "\n"
			if _, err := Parse(strings.NewReader(y)); err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
		})
	}
}

func TestParseProxyTrustedRedirects(t *testing.T) {
	const config = "version: 0.1\nstorage: {inmemory: {}}\nproxy:\n  trustedredirects: [https://data.example]\n"
	cfg, err := Parse(strings.NewReader(config))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Proxy.TrustedRedirects, []string{"https://data.example"}) {
		t.Fatalf("unexpected trusted redirects: %v", cfg.Proxy.TrustedRedirects)
	}
	t.Setenv("REGISTRY_PROXY_TRUSTEDREDIRECTS", `["https://other.example"]`)
	cfg, err = Parse(strings.NewReader(config))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Proxy.TrustedRedirects, []string{"https://other.example"}) {
		t.Fatalf("unexpected trusted redirects after environment override: %v", cfg.Proxy.TrustedRedirects)
	}
}

func TestParseProxyTrustedRealms(t *testing.T) {
	const config = "version: 0.1\nstorage: {inmemory: {}}\nproxy:\n  trustedrealms: [https://issuer.example]\n"
	t.Setenv("REGISTRY_PROXY_TRUSTEDREALMS", `["https://other.example"]`)
	cfg, err := Parse(strings.NewReader(config))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Proxy.TrustedRealms, []string{"https://other.example"}) {
		t.Fatalf("unexpected trusted realms after environment override: %v", cfg.Proxy.TrustedRealms)
	}
}

func TestProxyMaxSize(t *testing.T) {
	const config = `version: 0.1
storage: {inmemory: {}, delete: {enabled: true}}
proxy: {remoteurl: https://origin.example`
	const lru = "evictionpolicy: {lru: {maxsize: 4096}}"
	for _, tc := range []struct {
		settings string
		want     int64
		invalid  bool
	}{
		{"", 0, false},
		{", evictionpolicy: {lru: {maxsize: 0}}, ttl: 0", 0, false},
		{", " + lru, 4096, false},
		{", evictionpolicy: {lru: {maxsize: -1}}", 0, true},
		{", " + lru + ", ttl: 0", 0, true},
	} {
		cfg, err := Parse(strings.NewReader(config + tc.settings + "}\n"))
		if gotErr := err != nil; gotErr != tc.invalid {
			t.Errorf("settings %q: want error %t, got %v", tc.settings, tc.invalid, err)
			continue
		}
		if err == nil && cfg.Proxy.EvictionPolicy.LRU.MaxSize != tc.want {
			t.Errorf("settings %q: got maxsize %d, want %d", tc.settings, cfg.Proxy.EvictionPolicy.LRU.MaxSize, tc.want)
		}
	}
	for _, input := range []string{
		"storage: {inmemory: {}}\nproxy: {remoteurl: https://origin.example, " + lru + "}",
		"storage: {inmemory: {}, delete: {enabled: true}}\nproxy: {" + lru + "}",
	} {
		if _, err := Parse(strings.NewReader("version: 0.1\n" + input)); err == nil {
			t.Errorf("accepted incomplete mirror configuration %q", input)
		}
	}
	t.Setenv("REGISTRY_PROXY_EVICTIONPOLICY_LRU_MAXSIZE", "8589934592")
	for _, settings := range []string{"", ", " + lru} {
		cfg, err := Parse(strings.NewReader(config + settings + "}"))
		if err != nil {
			t.Fatal(err)
		}
		if size := cfg.Proxy.EvictionPolicy.LRU.MaxSize; size != 8589934592 || cfg.Proxy.TTL != nil {
			t.Fatalf("unexpected maxsize %d or ttl %v", size, cfg.Proxy.TTL)
		}
	}
	t.Setenv("REGISTRY_PROXY_TTL", "1h")
	if _, err := Parse(strings.NewReader(config + "}")); err == nil {
		t.Fatal("accepted both maxsize and ttl")
	}
}

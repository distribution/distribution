package configuration

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

type localConfiguration struct {
	Version       Version `yaml:"version"`
	Log           *Log    `yaml:"log"`
	Notifications []Notif `yaml:"notifications,omitempty"`
	Inlined       Inlined `yaml:",inline"`
}

type Notif struct {
	Name string `yaml:"name"`
}

type Inlined struct {
	FirstValue  string `yaml:"firstValue"`
	SecondValue string `yaml:"secondValue"`
}

var expectedConfig = localConfiguration{
	Version: "0.1",
	Log: &Log{
		Formatter: "json",
	},
	Notifications: []Notif{
		{Name: "foo"},
		{Name: "bar"},
		{Name: "car"},
	},
}

const testConfig = `version: "0.1"
log:
  formatter: "text"
notifications:
  - name: "foo"
  - name: "bar"
  - name: "car"`

func TestParserOverwriteIninitializedPoiner(t *testing.T) {
	config := localConfiguration{}

	t.Setenv("REGISTRY_LOG_FORMATTER", "json")

	p := NewParser("registry", []VersionedParseInfo{
		{
			Version: "0.1",
			ParseAs: reflect.TypeFor[localConfiguration](),
			ConversionFunc: func(c any) (any, error) {
				return c, nil
			},
		},
	})

	err := p.Parse([]byte(testConfig), &config)
	require.NoError(t, err)
	require.Equal(t, expectedConfig, config)
}

const testConfig2 = `version: "0.1"
log:
  formatter: "text"
notifications:
  - name: "val1"
  - name: "val2"
  - name: "car"`

func TestParseOverwriteUnininitializedPoiner(t *testing.T) {
	config := localConfiguration{}

	t.Setenv("REGISTRY_LOG_FORMATTER", "json")

	// override only first two notificationsvalues
	// in the tetConfig: leave the last value unchanged.
	t.Setenv("REGISTRY_NOTIFICATIONS_0_NAME", "foo")
	t.Setenv("REGISTRY_NOTIFICATIONS_1_NAME", "bar")

	p := NewParser("registry", []VersionedParseInfo{
		{
			Version: "0.1",
			ParseAs: reflect.TypeFor[localConfiguration](),
			ConversionFunc: func(c any) (any, error) {
				return c, nil
			},
		},
	})

	err := p.Parse([]byte(testConfig2), &config)
	require.NoError(t, err)
	require.Equal(t, expectedConfig, config)
}

const testConfig3 = `version: "0.1"
log:
  formatter: "text"`

func TestParseInlinedStruct(t *testing.T) {
	config := localConfiguration{}

	expected := localConfiguration{
		Version: "0.1",
		Log: &Log{
			Formatter: "text",
		},
		Inlined: Inlined{
			FirstValue:  "foo",
			SecondValue: "bar",
		},
	}

	// Test without inlined struct name in the env variable name
	t.Setenv("REGISTRY_FIRSTVALUE", "foo")
	// Test with the inlined struct name in the env variable name, for backward compatibility
	t.Setenv("REGISTRY_INLINED_SECONDVALUE", "bar")

	p := NewParser("registry", []VersionedParseInfo{
		{
			Version: "0.1",
			ParseAs: reflect.TypeFor[localConfiguration](),
			ConversionFunc: func(c any) (any, error) {
				return c, nil
			},
		},
	})

	err := p.Parse([]byte(testConfig3), &config)
	require.NoError(t, err)
	require.Equal(t, expected, config)
}

// TestParseEnvMoreThanTenElements validates that list indexes are applied in
// numeric order, so that a list can grow beyond ten elements.
func TestParseEnvMoreThanTenElements(t *testing.T) {
	expected := make([]Notif, 12)
	for i := range expected {
		expected[i].Name = fmt.Sprintf("endpoint-%d", i)
		t.Setenv(fmt.Sprintf("REGISTRY_NOTIFICATIONS_%d_NAME", i), expected[i].Name)
	}

	p := NewParser("registry", []VersionedParseInfo{
		{
			Version: "0.1",
			ParseAs: reflect.TypeFor[localConfiguration](),
			ConversionFunc: func(c any) (any, error) {
				return c, nil
			},
		},
	})

	config := localConfiguration{}
	err := p.Parse([]byte(testConfig), &config)
	require.NoError(t, err)
	require.Equal(t, expected, config.Notifications)
}

// TestCompareEnvVarsSameIndex validates that names which resolve to the same
// list index have a fixed order, whatever the order of the environment is.
func TestCompareEnvVarsSameIndex(t *testing.T) {
	t.Setenv("REGISTRY_NOTIFICATIONS_00_NAME", "bar")
	t.Setenv("REGISTRY_NOTIFICATIONS_0_NAME", "foo")
	t.Setenv("UNRELATED_NAME", "baz")

	env := NewParser("registry", nil).env
	for _, v := range env {
		require.NotEqual(t, "UNRELATED_NAME", v.name)
	}

	i := slices.IndexFunc(env, func(v envVar) bool { return v.name == "REGISTRY_NOTIFICATIONS_00_NAME" })
	j := slices.IndexFunc(env, func(v envVar) bool { return v.name == "REGISTRY_NOTIFICATIONS_0_NAME" })
	require.Less(t, i, j)
	require.Negative(t, compareEnvVars(env[i], env[j]))
	require.Positive(t, compareEnvVars(env[j], env[i]))
}

func TestParseEnvNegativeSliceIndex(t *testing.T) {
		t.Setenv("REGISTRY_NOTIFICATIONS_-1_NAME", "example")

		p := NewParser("registry", []VersionedParseInfo{
			{
				Version: "0.1",
				ParseAs: reflect.TypeFor[localConfiguration](),
				ConversionFunc: func(c any) (any, error) {
					return c, nil
				},
			},
		})

		config := localConfiguration{}
		err := p.Parse([]byte(testConfig), &config)
		require.ErrorContains(t, err, "undefined index: -1")
}

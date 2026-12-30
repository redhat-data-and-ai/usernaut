/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package config

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMembershipChangeAlertThresholdValidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold float64
		wantError bool
	}{
		{name: "zero is valid", threshold: 0},
		{name: "fifty is valid", threshold: 50},
		{name: "one hundred is valid", threshold: 100},
		{name: "negative is invalid", threshold: -1, wantError: true},
		{name: "above one hundred is invalid", threshold: 101, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := MembershipChangeAlertConfig{ThresholdPercent: tc.threshold}.ValidThresholdPercent()
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAlertDeliveryRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		config    AlertDeliveryConfig
		wantError bool
	}{
		{name: "defaults"},
		{name: "explicit valid policy", config: AlertDeliveryConfig{
			RetryInterval: "2m", MaxBackoff: "30m", MaxAttempts: 5, MaxAge: "12h", JitterPercent: 10,
		}},
		{name: "zero retry interval", config: AlertDeliveryConfig{RetryInterval: "0s"}, wantError: true},
		{name: "negative retry interval", config: AlertDeliveryConfig{RetryInterval: "-1s"}, wantError: true},
		{
			name:      "maximum backoff below retry interval",
			config:    AlertDeliveryConfig{RetryInterval: "2m", MaxBackoff: "1m"},
			wantError: true,
		},
		{name: "negative attempts", config: AlertDeliveryConfig{MaxAttempts: -1}, wantError: true},
		{name: "zero maximum age", config: AlertDeliveryConfig{MaxAge: "0s"}, wantError: true},
		{name: "zero parked retention", config: AlertDeliveryConfig{ParkedRetention: "0s"}, wantError: true},
		{name: "invalid jitter", config: AlertDeliveryConfig{JitterPercent: 101}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := tc.config.RetryPolicy()
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Positive(t, policy.InitialBackoff)
			require.Positive(t, policy.MaxBackoff)
			require.Positive(t, policy.MaxAge)
			require.Positive(t, policy.MaxAttempts)
			require.Positive(t, policy.ParkedRetention)
		})
	}

	policy, err := (AlertDeliveryConfig{
		RetryInterval:   "2m",
		MaxBackoff:      "30m",
		MaxAttempts:     5,
		MaxAge:          "12h",
		JitterPercent:   10,
		ParkedRetention: "72h",
	}).RetryPolicy()
	require.NoError(t, err)
	assert.Equal(t, 2*time.Minute, policy.InitialBackoff)
	assert.Equal(t, 30*time.Minute, policy.MaxBackoff)
	assert.Equal(t, 5, policy.MaxAttempts)
	assert.Equal(t, 12*time.Hour, policy.MaxAge)
	assert.Equal(t, 10.0, policy.JitterPercent)
	assert.Equal(t, 72*time.Hour, policy.ParkedRetention)
}

type TestConfig struct {
	AppEnv   string
	Cache    TestCache
	Backends Backends
}

type Backends struct {
	Snowflake map[string]Snowflake
	Fivetran  map[string]Fivetran
}

type Snowflake struct {
	URL     string
	Account string
}

type Fivetran struct {
	ApiKey    string
	ApiSecret string
}

type TestCache struct {
	// Driver is the type of cache client
	Driver string
	Redis  TestRedisConfig
}

type TestRedisConfig struct {
	Host              string
	Port              string
	Database          int32
	Password          string
	DefaultExpiration int32
	CleanupInterval   int32
}

func TestLoadConfigFromYAML(t *testing.T) {
	var c TestConfig

	key := "CACHE_REDIS_PASSWORD"

	_ = os.Setenv(key, "redispassword")

	err := NewConfig(NewOptions("yaml", "./testdata", "default")).Load("dev", &c)
	assert.Nil(t, err)

	assertConfigs(t, &c)

	_ = os.Unsetenv(key)
}

func TestLoadConfigFromTOML(t *testing.T) {
	var c TestConfig

	key := "CACHE_REDIS_PASSWORD"

	_ = os.Setenv(key, "redispassword")

	err := NewConfig(NewOptions("toml", "./testdata", "defaulttoml")).Load("devtoml", &c)
	assert.Nil(t, err)

	assertConfigs(t, &c)

	_ = os.Unsetenv(key)
}

func TestFileSubstitution(t *testing.T) {
	// Create a temp file with a secret value
	secretValue := "supersecretfilevalue"
	tmpfile, err := os.CreateTemp("", "secretfile-*.txt")
	assert.Nil(t, err)
	defer func() {
		_ = os.Remove(tmpfile.Name())
	}()
	_, err = tmpfile.Write([]byte(secretValue))
	assert.Nil(t, err)
	_ = tmpfile.Close()

	type FileConfig struct {
		Secret string
	}

	fileConfig := FileConfig{}
	// Simulate what would be loaded from YAML
	fileConfig.Secret = "file|" + tmpfile.Name()

	// Substitute
	SubstituteConfigValues(reflect.ValueOf(&fileConfig))

	assert.Equal(t, secretValue, fileConfig.Secret)
}

func assertConfigs(t *testing.T, c *TestConfig) {
	// assert that app environment got overridden with dev.toml
	assert.Equal(t, "dev", c.AppEnv)

	// asserts that cache driver is redis
	assert.Equal(t, "redis", c.Cache.Driver)
	// asserts that redis properties are being fetched from toml file
	assert.Equal(t, int32(5), c.Cache.Redis.Database)
	assert.Equal(t, "localhost", c.Cache.Redis.Host)

	// assert that redis password set via environment variable is fetched accurately
	assert.Equal(t, "redispassword", c.Cache.Redis.Password)
}

func TestLoadConfigFromPathHTTPURL(t *testing.T) {
	type TestConfig struct {
		Value string `yaml:"value"`
	}

	// Create a test HTTP server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("value: test-config-value\n"))
	}))
	defer server.Close()

	var config TestConfig
	err := LoadConfigFromPath(context.Background(), server.URL+"/config.yaml", &config)
	require.NoError(t, err)
	assert.Equal(t, "test-config-value", config.Value)
}

func TestLoadConfigFromPathInvalidURL(t *testing.T) {
	type TestConfig struct {
		Value string
	}

	var config TestConfig

	// Test invalid URL format (malformed HTTP URL)
	err := LoadConfigFromPath(context.Background(), "http://[invalid-url", &config)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid URL format")

	// Test unsupported scheme (file:// is not allowed, only http/https)
	err = LoadConfigFromPath(context.Background(), "file:///etc/config.yaml", &config)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported URL scheme")
}

func TestLoadConfigFromPathHTTPError(t *testing.T) {
	type TestConfig struct {
		Value string
	}

	// Create a test HTTP server that returns 404
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("Not Found"))
	}))
	defer server.Close()

	var config TestConfig
	err := LoadConfigFromPath(context.Background(), server.URL+"/config.yaml", &config)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 404")
	assert.Contains(t, err.Error(), "Not Found")
}

func TestServiceAccountConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rules     SpecValidationRulesConfig
		filter    string
		wantError bool
	}{
		{name: "no rules or filter"},
		{name: "flag omitted",
			rules: SpecValidationRulesConfig{"test": {}}},
		{name: "flag false",
			rules: SpecValidationRulesConfig{"test": {Group: GroupSpecValidationRules{AllowServiceAccounts: false}}}},
		{name: "opted in without filter",
			rules:     SpecValidationRulesConfig{"test": {Group: GroupSpecValidationRules{AllowServiceAccounts: true}}},
			wantError: true},
		{name: "opted in with filter",
			rules:  SpecValidationRulesConfig{"test": {Group: GroupSpecValidationRules{AllowServiceAccounts: true}}},
			filter: "(&(employeeType=service)(accountStatus=active))"},
		{name: "opted in with blank filter",
			rules:     SpecValidationRulesConfig{"test": {Group: GroupSpecValidationRules{AllowServiceAccounts: true}}},
			filter:    " ",
			wantError: true},
		{name: "one namespace opted in",
			rules: SpecValidationRulesConfig{
				"disabled": {},
				"enabled":  {Group: GroupSpecValidationRules{AllowServiceAccounts: true}},
			},
			wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &AppConfig{ControllerConfig: ControllerConfig{SpecValidationRules: tc.rules}}
			cfg.LDAP.ServiceAccountObjectFilter = tc.filter
			err := cfg.validateServiceAccounts()
			if tc.wantError {
				require.ErrorContains(t, err, "ldap.serviceAccountObjectFilter")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGroupServiceAccountFlagFromYAML(t *testing.T) {
	for _, value := range []string{"true", "false", "null", ""} {
		t.Run(value, func(t *testing.T) {
			var cfg AppConfig
			err := yaml.Unmarshal([]byte(fmt.Sprintf(`
controllerConfig:
  specValidationRules:
    test:
      group:
        allowServiceAccounts: %s
        groupName:
          prefix: test-
`, value)), &cfg)
			require.NoError(t, err)
			rules := cfg.ControllerConfig.SpecValidationRules["test"].Group
			assert.Equal(t, value == "true", rules.AllowServiceAccounts)
			assert.Equal(t, "test-", rules.GroupName.Prefix)
		})
	}
}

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
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/redhat-data-and-ai/usernaut/pkg/cache"
	"github.com/redhat-data-and-ai/usernaut/pkg/clients/ldap"
	"github.com/redhat-data-and-ai/usernaut/pkg/request/httpclient"
)

// Config represents the top-level configuration structure
type AppConfig struct {
	App                                 App                       `yaml:"app"`
	LDAP                                ldap.LDAP                 `yaml:"ldap"`
	Cache                               cache.Config              `yaml:"cache"`
	Backends                            []Backend                 `yaml:"backends"`
	Pattern                             map[string][]PatternEntry `yaml:"pattern"`
	UsernautUserOffboardingInterval     string                    `yaml:"usernautUserOffboardingInterval"`
	OffboardUserExclusionListConfigPath string                    `yaml:"offboardUserExclusionListConfigPath"`
	HttpClient                          struct {
		ConnectionPoolConfig    httpclient.ConnectionPoolConfig    `yaml:"connectionPoolConfig"`
		HystrixResiliencyConfig httpclient.HystrixResiliencyConfig `yaml:"hystrixResiliencyConfig"`
	} `yaml:"httpClient"`
	APIServer        APIServerConfig               `yaml:"apiServer"`
	ControllerConfig ControllerConfig              `yaml:"controllerConfig"`
	Alerts           AlertsConfig                  `yaml:"alerts"`
	BackendMap       map[string]map[string]Backend `yaml:"-"`
}

// AlertsConfig holds configuration shared by Usernaut guardrail alerts.
type AlertsConfig struct {
	// Enabled controls alert evaluation. Membership baselines continue to be
	// recorded while disabled so enabling alerts does not compare against stale data.
	Enabled          bool                        `yaml:"enabled"`
	MembershipChange MembershipChangeAlertConfig `yaml:"membershipChange"`
	Delivery         AlertDeliveryConfig         `yaml:"delivery"`
}

// MembershipChangeAlertConfig configures abnormal membership-change detection.
type MembershipChangeAlertConfig struct {
	ThresholdPercent float64 `yaml:"thresholdPercent"`
}

// ValidThresholdPercent rejects nonsensical alert thresholds while allowing
// zero for installations that intentionally want every membership change.
func (c MembershipChangeAlertConfig) ValidThresholdPercent() error {
	if c.ThresholdPercent < 0 || c.ThresholdPercent > 100 {
		return fmt.Errorf("alerts.membershipChange.thresholdPercent must be between 0 and 100")
	}
	return nil
}

// AlertDeliveryConfig configures generic outbound alert delivery.
type AlertDeliveryConfig struct {
	Enabled         bool               `yaml:"enabled"`
	RetryInterval   string             `yaml:"retryInterval"`
	MaxBackoff      string             `yaml:"maxBackoff"`
	MaxAttempts     int                `yaml:"maxAttempts"`
	MaxAge          string             `yaml:"maxAge"`
	JitterPercent   float64            `yaml:"jitterPercent"`
	ParkedRetention string             `yaml:"parkedRetention"`
	Webhook         AlertWebhookConfig `yaml:"webhook"`
}

// AlertRetryPolicy configures bounded, at-least-once webhook delivery.
type AlertRetryPolicy struct {
	InitialBackoff  time.Duration
	MaxBackoff      time.Duration
	MaxAttempts     int
	MaxAge          time.Duration
	JitterPercent   float64
	ParkedRetention time.Duration
}

// DefaultAlertRetryPolicy is safe for production webhook delivery.
func DefaultAlertRetryPolicy() AlertRetryPolicy {
	return AlertRetryPolicy{
		InitialBackoff:  time.Minute,
		MaxBackoff:      time.Hour,
		MaxAttempts:     12,
		MaxAge:          24 * time.Hour,
		JitterPercent:   20,
		ParkedRetention: 30 * 24 * time.Hour,
	}
}

// RetryPolicy validates configured retry values. Empty values use defaults.
func (c AlertDeliveryConfig) RetryPolicy() (AlertRetryPolicy, error) {
	policy := DefaultAlertRetryPolicy()
	var err error
	if c.RetryInterval != "" {
		if policy.InitialBackoff, err = time.ParseDuration(c.RetryInterval); err != nil || policy.InitialBackoff <= 0 {
			return AlertRetryPolicy{}, fmt.Errorf("alerts.delivery.retryInterval must be a positive duration")
		}
	}
	if c.MaxBackoff != "" {
		if policy.MaxBackoff, err = time.ParseDuration(c.MaxBackoff); err != nil || policy.MaxBackoff <= 0 {
			return AlertRetryPolicy{}, fmt.Errorf("alerts.delivery.maxBackoff must be a positive duration")
		}
	}
	if policy.MaxBackoff < policy.InitialBackoff {
		return AlertRetryPolicy{}, fmt.Errorf("alerts.delivery.maxBackoff must be at least retryInterval")
	}
	if c.MaxAttempts != 0 {
		policy.MaxAttempts = c.MaxAttempts
	}
	if policy.MaxAttempts <= 0 {
		return AlertRetryPolicy{}, fmt.Errorf("alerts.delivery.maxAttempts must be positive")
	}
	if c.MaxAge != "" {
		if policy.MaxAge, err = time.ParseDuration(c.MaxAge); err != nil || policy.MaxAge <= 0 {
			return AlertRetryPolicy{}, fmt.Errorf("alerts.delivery.maxAge must be a positive duration")
		}
	}
	if c.ParkedRetention != "" {
		if policy.ParkedRetention, err = time.ParseDuration(c.ParkedRetention); err != nil || policy.ParkedRetention <= 0 {
			return AlertRetryPolicy{}, fmt.Errorf("alerts.delivery.parkedRetention must be a positive duration")
		}
	}
	if c.JitterPercent != 0 {
		policy.JitterPercent = c.JitterPercent
	}
	if policy.JitterPercent < 0 || policy.JitterPercent > 100 {
		return AlertRetryPolicy{}, fmt.Errorf("alerts.delivery.jitterPercent must be between 0 and 100")
	}
	return policy, nil
}

// AlertWebhookConfig is an HTTP webhook endpoint. Headers may reference values
// supplied through the standard env| or file| configuration substitution.
type AlertWebhookConfig struct {
	URL     string            `yaml:"url"`
	Timeout string            `yaml:"timeout"`
	Headers map[string]string `yaml:"headers"`
}

type APIServerConfig struct {
	Address string     `yaml:"address"`
	Auth    AuthConfig `yaml:"auth"`
	CORS    CORSConfig `yaml:"cors"`
}

// ControllerConfig represents controller-specific configuration
type ControllerConfig struct {
	MaxConcurrentReconciles int                       `yaml:"maxConcurrentReconciles"`
	SpecValidationRules     SpecValidationRulesConfig `yaml:"specValidationRules"`
}

// SpecValidationRulesConfig holds reconcile-time spec validation rules keyed by namespace.
type SpecValidationRulesConfig map[string]ValidationRules

// ValidationRules holds resource validation rules for a single namespace.
type ValidationRules struct {
	Group GroupSpecValidationRules `yaml:"group"`
}

// GroupSpecValidationRules holds Group CR spec field validation rules.
type GroupSpecValidationRules struct {
	// AllowServiceAccounts is optional and defaults to false.
	AllowServiceAccounts bool                      `yaml:"allowServiceAccounts"`
	GroupName            GroupNameValidationConfig `yaml:"groupName"`
	Backends             BackendsValidationConfig  `yaml:"backends"`
}

// GroupNameValidationConfig defines group_name validation rules for Group CRs.
type GroupNameValidationConfig struct {
	Prefix string `yaml:"prefix"`
}

// BackendsValidationConfig holds backend validation rules for Group CRs.
type BackendsValidationConfig struct {
	AllowedBackendTypes []string `yaml:"allowedBackendTypes"`
}

type CORSConfig struct {
	AllowedOrigins []string `yaml:"allowed_origins"`
}

type BasicUser struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type AuthConfig struct {
	Enabled    bool        `yaml:"enabled"`
	BasicUsers []BasicUser `yaml:"basic_users" mapstructure:"basic_users"`
}

// PatternEntry represents the input and output pattern of group names
type PatternEntry struct {
	Input  string `yaml:"input"`
	Output string `yaml:"output"`
}

// App represents the application configuration
type App struct {
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Environment string `yaml:"environment"`
	Debug       bool   `yaml:"debug"`
}

// Backend represents a backend service configuration
type Backend struct {
	Name       string                 `yaml:"name"`
	Type       string                 `yaml:"type"`
	Enabled    bool                   `yaml:"enabled"`
	DependsOn  Dependant              `yaml:"depends_on,omitempty" mapstructure:"depends_on,omitempty"`
	Connection map[string]interface{} `yaml:"connection"`
}

type Dependant struct {
	Name string `yaml:"name"`
	Type string `yaml:"type"`
}

func (b *Backend) GetStringConnection(name string, defaultValue string) string {
	if val, ok := b.Connection[name].(string); ok {
		return val
	}
	return defaultValue
}

var config *AppConfig

func LoadConfig(env string) (*AppConfig, error) {
	// Init config
	config = &AppConfig{}
	err := NewDefaultConfig().Load(env, config)
	if err != nil {
		return nil, err
	}

	if err := config.validateServiceAccounts(); err != nil {
		return nil, err
	}

	// convert backends to a map for easier access
	config.BackendMap = make(map[string]map[string]Backend)
	for _, backend := range config.Backends {
		if config.BackendMap[backend.Type] == nil {
			config.BackendMap[backend.Type] = make(map[string]Backend)
		}
		config.BackendMap[backend.Type][backend.Name] = backend
	}

	return config, nil
}

// validateServiceAccounts requires a service-account filter only when a namespace opts in.
func (c *AppConfig) validateServiceAccounts() error {
	if err := c.LDAP.Validate(); err != nil {
		return err
	}
	for namespace, rules := range c.ControllerConfig.SpecValidationRules {
		if rules.Group.AllowServiceAccounts && strings.TrimSpace(c.LDAP.ServiceAccountObjectFilter) == "" {
			return fmt.Errorf(
				"ldap.serviceAccountObjectFilter is required when namespace %q enables group.allowServiceAccounts",
				namespace)
		}
	}
	return nil
}

func getOrDefaultEnv() string {
	env := os.Getenv("APP_ENV")
	if len(env) == 0 {
		return "default"
	}
	return env
}

func GetConfig() (*AppConfig, error) {
	var err error
	if config == nil {
		config, err = LoadConfig(getOrDefaultEnv())
	}

	return config, err
}

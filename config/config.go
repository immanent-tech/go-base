// Copyright 2025 Joshua Rich <joshua.rich@gmail.com>.
// SPDX-License-Identifier: 	AGPL-3.0-or-later

// Package config provides a global config store that other packages can utilise
// for fetching/storing configuration. The config store supports both file and
// environment configuration.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/immanent-tech/go-base/validation"
	"github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/v2"
)

const (
	// EnvDevelopment represents a development environment.
	EnvDevelopment Environment = "development"
	// EnvProduction represents a production environment.
	EnvProduction Environment = "production"
)

// Environment is the app running environment.
type Environment string

func (e Environment) String() string {
	return string(e)
}

var (
	// ConfigEnvPrefix defines the environment variable prefix for reading server configuration from the environment.
	// This can be overridden to provide a customised default environment prefix for an app.
	ConfigEnvPrefix = "APP_"
	// ErrLoadConfig is the sentinel error returned when there was an issue loading the config.
	ErrLoadConfig = errors.New("error loading config")
	// ErrInvalidConfig is the sentinel error returned when the config was loaded but contains invalid values.
	ErrInvalidConfig = errors.New("invalid config")

	kvPairRegex = regexp.MustCompile(`([\w.-]+=[^;]+;)+[\w.-]+=[^;]+`)
)

type AppConfig struct {
	// AppName is the application name.
	AppName string `koanf:"name" validate:"required"`
	// AppID is the application name formatted for use as an ID.
	AppID string `koanf:"id" validate:"required"`
	// Version is the application/stack version.
	Version string `koanf:"version"`
	// CurrentEnvironment is the environment in which the app is running (i.e., production, development). Defaults to
	// "development".
	Environment Environment `koanf:"environment" validate:"required,oneof=production development"`
	// BaseURL is the base url from which the app is being served.
	BaseURL string `koanf:"baseurl" validate:"required,url"`

	// baseURL is the parsed form of BaseURL. It is populated by LoadAppConfig so that GetBaseURL does not
	// need to re-parse the URL on every call. It is unexported so koanf and the validator ignore it.
	baseURL *url.URL
}

var LoadAppConfig = sync.OnceValues(func() (*AppConfig, error) {
	cfg := &AppConfig{
		Environment: EnvDevelopment,
		Version:     "_UNKNOWN_",
	}
	var vcsRevision string
	// var vcsTime string
	var vcsModified bool
	var vcsSystem string
	if info, ok := debug.ReadBuildInfo(); ok {
		for buildInfo := range slices.Values(info.Settings) {
			switch buildInfo.Key {
			case "vcs":
				vcsSystem = buildInfo.Value
			case "vcs.revision":
				vcsRevision = buildInfo.Value
			// case "vcs.time":
			// 	vcsTime = s.Value
			case "vcs.modified":
				vcsModified = buildInfo.Value == "true"
			}
		}
		cfg.Version = strings.Join([]string{vcsSystem, vcsRevision}, "-")
		if vcsModified {
			cfg.Version += "-dirty"
		}
	}

	if err := Load(ConfigEnvPrefix, cfg); err != nil {
		return nil, fmt.Errorf("load base config: %w", err)
	}

	if err := validation.Validate.Struct(cfg); err != nil {
		return nil, fmt.Errorf("validate base config: %w", err)
	}

	// Parse and cache the base URL once, so GetBaseURL does not need to re-parse it on every call.
	cfg.baseURL, _ = url.Parse(cfg.BaseURL) // This should never produce an error as the URL has already been validated.

	return cfg, nil
})

func (c AppConfig) GetAppName() string {
	return c.AppName
}

func (c AppConfig) GetAppID() string {
	return c.AppID
}

func (c AppConfig) GetAppVersion() string {
	return c.Version
}

func (c AppConfig) GetAppEnvironment() Environment {
	return c.Environment
}

func (c AppConfig) IsProduction() bool {
	return c.Environment == EnvProduction
}

// GetBaseURL returns the parsed [url.URL] for the configured BaseURL. [LoadAppConfig] parses and caches the
// URL on the config instance, so this does not re-parse it on every call. The returned URL is shared between
// callers: clone it before modifying it.
func (c AppConfig) GetBaseURL() *url.URL {
	if c.baseURL != nil {
		return c.baseURL
	}
	// Fallback for AppConfig instances that were not created by LoadAppConfig.
	baseURL, _ := url.Parse(c.BaseURL) // This should never produce an error as the URL has already been validated.
	return baseURL
}

// Load will load a config via environment variables with the given prefix into an object of the given type.
func Load[T any](envPrefix string, cfg T) error {
	// Initialize the config object.
	configSrc := koanf.New(".")
	// Load environment variables.
	if err := configSrc.Load(env.Provider(".", env.Opt{
		Prefix: envPrefix,
		TransformFunc: func(key, value string) (string, any) {
			// Lowercase and remove the prefix.
			key = strings.ToLower(strings.TrimPrefix(key, envPrefix))
			// Split space-separate values into a slice.
			if strings.Contains(value, ",") {
				return key, strings.Split(value, ",")
			}
			// Split key1=value1;key2=value2 pairs into a map.
			if containsKeyValuePairs(value) {
				if values, ok := parseKeyValuePairs(value); ok {
					return key, values
				}
			}
			return key, value
		},
	}), nil); err != nil {
		return fmt.Errorf("unable to load config: %w", err)
	}
	// Unmarshal config, overwriting defaults.
	if err := configSrc.Unmarshal("", cfg); err != nil {
		return fmt.Errorf("%w: %w", ErrLoadConfig, err)
	}

	return nil
}

// containsKeyValuePairs checks whether the input string matches the
// key1=value1;key2=value2;... format.
func containsKeyValuePairs(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	return kvPairRegex.MatchString(s)
}

// parseKeyValuePairs parses a string in the format
// key1=value1;key2=value2;key3=value3 into a map[string]string.
// It returns the map and a bool indicating whether parsing succeeded.
func parseKeyValuePairs(s string) (map[string]string, bool) {
	s = strings.TrimSpace(s)
	if !containsKeyValuePairs(s) {
		return nil, false
	}

	// Trim a single trailing semicolon, if present.
	s = strings.TrimSuffix(s, ";")

	result := make(map[string]string)
	pairs := strings.SplitSeq(s, ";")

	for pair := range pairs {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) != 2 {
			return nil, false
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if key == "" {
			return nil, false
		}
		result[key] = value
	}

	return result, true
}

type Duration struct {
	time.Duration
}

func NewDuration(duration time.Duration) Duration {
	return Duration{Duration: duration}
}

func (t Duration) Validate() error {
	if _, err := time.ParseDuration(t.String()); err != nil {
		return fmt.Errorf("parse duration: %w", err)
	}
	return nil
}

// MarshalText implements the encoding.TextMarshaler interface.
// Serializes Duration to a plain byte slice.
func (t Duration) MarshalText() ([]byte, error) {
	return []byte(t.String()), nil
}

// UnmarshalText implements the encoding.TextUnmarshaler interface.
// Deserializes a plain byte slice into a Duration.
func (t *Duration) UnmarshalText(data []byte) error {
	duration, err := time.ParseDuration(string(data))
	if err != nil {
		return fmt.Errorf("unmarshal duration: %w", err)
	}
	t.Duration = duration
	return nil
}

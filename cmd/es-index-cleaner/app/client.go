// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"net/url"
	"time"

	"go.opentelemetry.io/collector/config/configoptional"
	"go.uber.org/zap"

	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
)

// NewESClient builds an Elasticsearch/OpenSearch admin client from the CLI
// config, threading auth (basic/bearer/API key) and TLS through the shared
// transport stack. Auth methods are assumed mutually exclusive; InitFromViper
// rejects ambiguous combinations.
func NewESClient(ctx context.Context, endpoint string, cfg *Config, logger *zap.Logger) (*esclient.Client, error) {
	if err := rejectURLCredentials(endpoint); err != nil {
		return nil, err
	}
	esCfg := &escfg.Configuration{
		Servers:      []string{endpoint},
		QueryTimeout: time.Duration(cfg.MasterNodeTimeoutSeconds) * time.Second,
		TLS:          cfg.TLSConfig,
	}
	// Enable basic auth only when both are set, matching the prior behavior
	// of omitting the Authorization header unless username and password are present.
	if cfg.Username != "" && cfg.PasswordFilePath != "" {
		esCfg.Authentication.BasicAuthentication = configoptional.Some(escfg.BasicAuthentication{
			Username:         cfg.Username,
			PasswordFilePath: cfg.PasswordFilePath,
		})
	}
	if cfg.TokenFilePath != "" {
		esCfg.Authentication.BearerTokenAuth = configoptional.Some(escfg.TokenAuthentication{
			FilePath: cfg.TokenFilePath,
		})
	}
	if cfg.APIKeyFilePath != "" {
		esCfg.Authentication.APIKeyAuth = configoptional.Some(escfg.TokenAuthentication{
			FilePath: cfg.APIKeyFilePath,
		})
	}
	return esclient.NewClient(ctx, esCfg, logger, nil)
}

// rejectURLCredentials refuses a server URL with embedded userinfo: the URL is a
// command-line argument, so a password in it is visible to other local users,
// and the transport would send it as basic auth. The URL is not echoed in the
// error because it would leak the credential into logs.
func rejectURLCredentials(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return errors.New("invalid server URL")
	}
	if u.User != nil {
		return errors.New("credentials in the server URL are not supported; use --es.username with --es.password-file")
	}
	return nil
}

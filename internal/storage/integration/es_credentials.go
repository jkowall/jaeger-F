// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"os"

	"go.opentelemetry.io/collector/config/configoptional"

	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
)

// The Elasticsearch stacks under docker-compose/elasticsearch require a password for the built-in
// elastic user, and the e2e scripts export the credentials in these variables. They are also the
// variables es-rollover and es-index-cleaner read --es.username and --es.password from.
const (
	ESUsernameEnvVar = "ES_USERNAME"
	ESPasswordEnvVar = "ES_PASSWORD"
)

// ESAuthentication returns basic authentication with the credentials in ESUsernameEnvVar and
// ESPasswordEnvVar, or no authentication when the password is not set, as for OpenSearch.
func ESAuthentication() escfg.Authentication {
	password := os.Getenv(ESPasswordEnvVar)
	if password == "" {
		return escfg.Authentication{}
	}
	return escfg.Authentication{
		BasicAuthentication: configoptional.Some(escfg.BasicAuthentication{
			Username: os.Getenv(ESUsernameEnvVar),
			Password: password,
		}),
	}
}

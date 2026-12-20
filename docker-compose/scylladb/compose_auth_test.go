// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package scylladb

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// Scylla 5.4.7 (the image pinned by docker-compose.yml) defaults authenticator
// and authorizer when those keys are absent. The image entrypoint forwards
// --authenticator and --authorizer only when the container command sets them.
// An omitted value is the image default.
const (
	defaultAuthenticator = "org.apache.cassandra.auth.AllowAllAuthenticator"
	defaultAuthorizer    = "org.apache.cassandra.auth.AllowAllAuthorizer"
)

// anonymousHasDataAccess reports whether a CQL client that presents no
// credentials can SELECT, INSERT, UPDATE, DELETE, TRUNCATE, or DROP a user
// keyspace on a node started from this image.
//
// AllowAllAuthenticator does not require authentication, so the session user
// is anonymous. TransitionalAuthenticator accepts empty or rejected
// credentials as that same anonymous user. PasswordAuthenticator and
// CertificateAuthenticator do not.
//
// AllowAllAuthorizer grants every permission to the anonymous user.
// TransitionalAuthorizer grants CREATE, ALTER, DROP, SELECT, and MODIFY to
// every caller, including anonymous. CassandraAuthorizer grants the anonymous
// user no permissions.
func anonymousHasDataAccess(authenticator, authorizer string) bool {
	switch authenticatorClass(authenticator) {
	case authEnforcing:
		return false
	case authAllowAll, authTransitional:
		if authorizerClass(authorizer) == authzCassandra {
			return false
		}
		return true
	default:
		return true
	}
}

type authClass int

const (
	authUnknown authClass = iota
	authAllowAll
	authTransitional
	authEnforcing
)

type authzClass int

const (
	authzUnknown authzClass = iota
	authzAllowAll
	authzTransitional
	authzCassandra
)

func authenticatorClass(name string) authClass {
	if name == "" {
		name = defaultAuthenticator
	}
	switch name {
	case "AllowAllAuthenticator", "org.apache.cassandra.auth.AllowAllAuthenticator":
		return authAllowAll
	case "com.scylladb.auth.TransitionalAuthenticator":
		return authTransitional
	case "PasswordAuthenticator", "org.apache.cassandra.auth.PasswordAuthenticator",
		"CertificateAuthenticator", "com.scylladb.auth.CertificateAuthenticator":
		return authEnforcing
	default:
		return authUnknown
	}
}

func authorizerClass(name string) authzClass {
	if name == "" {
		name = defaultAuthorizer
	}
	switch name {
	case "AllowAllAuthorizer", "org.apache.cassandra.auth.AllowAllAuthorizer":
		return authzAllowAll
	case "com.scylladb.auth.TransitionalAuthorizer":
		return authzTransitional
	case "CassandraAuthorizer", "org.apache.cassandra.auth.CassandraAuthorizer":
		return authzCassandra
	default:
		return authzUnknown
	}
}

func TestAnonymousDataAccessMatrix(t *testing.T) {
	tests := []struct {
		authenticator string
		authorizer    string
		allowed       bool
	}{
		{authenticator: "", authorizer: "", allowed: true},
		{authenticator: "AllowAllAuthenticator", authorizer: "AllowAllAuthorizer", allowed: true},
		{authenticator: "org.apache.cassandra.auth.AllowAllAuthenticator", authorizer: "com.scylladb.auth.TransitionalAuthorizer", allowed: true},
		{authenticator: "com.scylladb.auth.TransitionalAuthenticator", authorizer: "", allowed: true},
		{authenticator: "com.scylladb.auth.TransitionalAuthenticator", authorizer: "com.scylladb.auth.TransitionalAuthorizer", allowed: true},
		{authenticator: "", authorizer: "CassandraAuthorizer", allowed: false},
		{authenticator: "com.scylladb.auth.TransitionalAuthenticator", authorizer: "org.apache.cassandra.auth.CassandraAuthorizer", allowed: false},
		{authenticator: "PasswordAuthenticator", authorizer: "", allowed: false},
		{authenticator: "org.apache.cassandra.auth.PasswordAuthenticator", authorizer: "AllowAllAuthorizer", allowed: false},
		{authenticator: "com.scylladb.auth.CertificateAuthenticator", authorizer: "CassandraAuthorizer", allowed: false},
		{authenticator: "not-a-real-authenticator", authorizer: "CassandraAuthorizer", allowed: true},
	}
	for _, tt := range tests {
		t.Run(tt.authenticator+"/"+tt.authorizer, func(t *testing.T) {
			got := anonymousHasDataAccess(tt.authenticator, tt.authorizer)
			if tt.allowed {
				require.True(t, got)
				return
			}
			require.False(t, got)
		})
	}
}

func TestScyllaServicesDenyAnonymousDataAccess(t *testing.T) {
	compose := loadCompose(t)
	sawScylla := false
	for name, svc := range compose.Services {
		if !strings.Contains(svc.Image, "scylladb/scylla") {
			continue
		}
		sawScylla = true
		t.Run(name, func(t *testing.T) {
			args, err := commandArgs(svc.Command)
			require.NoError(t, err)
			authenticator, _ := option(args, "authenticator")
			authorizer, _ := option(args, "authorizer")
			require.Falsef(t, anonymousHasDataAccess(authenticator, authorizer),
				"service %s publishes or joins the Scylla cluster without an authenticator and authorizer that refuse a CQL client with no credentials (authenticator %q, authorizer %q). "+
					"The pinned image defaults both to AllowAll, the entrypoint forwards --authenticator and --authorizer only from the container command, and that client can then SELECT, modify, and DROP user keyspaces such as the Jaeger keyspace.",
				name, displayDefault(authenticator, defaultAuthenticator), displayDefault(authorizer, defaultAuthorizer))
		})
	}
	require.True(t, sawScylla, "docker-compose.yml no longer defines a scylladb/scylla service")
}

func displayDefault(value, fallback string) string {
	if value == "" {
		return fallback + " (image default, flag omitted)"
	}
	return value
}

type composeFile struct {
	Services map[string]composeService `yaml:"services"`
}

type composeService struct {
	Image   string    `yaml:"image"`
	Command yaml.Node `yaml:"command"`
}

func loadCompose(t *testing.T) composeFile {
	t.Helper()
	body, err := os.ReadFile("docker-compose.yml")
	require.NoError(t, err)
	var file composeFile
	require.NoError(t, yaml.Unmarshal(body, &file))
	return file
}

// commandArgs splits a compose command the way compose-go v2.17.0 does:
// a scalar is shell-split, a sequence is already an argv list, and a missing
// command contributes no arguments.
func commandArgs(node yaml.Node) ([]string, error) {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return nil, nil
		}
		return splitShellWords(node.Value)
	case yaml.SequenceNode:
		var args []string
		if err := node.Decode(&args); err != nil {
			return nil, err
		}
		return args, nil
	default:
		return nil, nil
	}
}

func splitShellWords(s string) ([]string, error) {
	var args []string
	var b strings.Builder
	var quote rune
	escaped := false
	for _, r := range s {
		switch {
		case escaped:
			b.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			b.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
		case r == ' ' || r == '\t' || r == '\n':
			if b.Len() > 0 {
				args = append(args, b.String())
				b.Reset()
			}
		default:
			b.WriteRune(r)
		}
	}
	if quote != 0 || escaped {
		return nil, errUnterminated
	}
	if b.Len() > 0 {
		args = append(args, b.String())
	}
	return args, nil
}

var errUnterminated = errors.New("unterminated shell word")

// option returns the last --name or --name=value argument, matching argparse.
func option(args []string, name string) (string, bool) {
	long := "--" + name
	var value string
	found := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == long {
			if i+1 >= len(args) {
				return "", false
			}
			i++
			value = args[i]
			found = true
			continue
		}
		if strings.HasPrefix(arg, long+"=") {
			value = strings.TrimPrefix(arg, long+"=")
			found = true
		}
	}
	return value, found
}

func TestPasswordAuthenticatorCommandDeniesAnonymousAccess(t *testing.T) {
	const fixed = `
services:
  scylladb:
    image: scylladb/scylla:5.4.7
    command:
      - --authenticator=org.apache.cassandra.auth.PasswordAuthenticator
      - --authorizer=org.apache.cassandra.auth.CassandraAuthorizer
  scylladb2:
    image: scylladb/scylla:5.4.7
    command: "--seeds=scylladb --authenticator=PasswordAuthenticator --authorizer=CassandraAuthorizer"
`
	var file composeFile
	require.NoError(t, yaml.Unmarshal([]byte(fixed), &file))
	for name, svc := range file.Services {
		args, err := commandArgs(svc.Command)
		require.NoError(t, err)
		authenticator, ok := option(args, "authenticator")
		require.Truef(t, ok, "%s", name)
		authorizer, ok := option(args, "authorizer")
		require.Truef(t, ok, "%s", name)
		require.False(t, anonymousHasDataAccess(authenticator, authorizer), name)
	}
}

func TestCommandParsingMatchesComposeServices(t *testing.T) {
	args, err := splitShellWords("--seeds=scylladb")
	require.NoError(t, err)
	_, ok := option(args, "authenticator")
	require.False(t, ok)
	seed, ok := option(args, "seeds")
	require.True(t, ok)
	require.Equal(t, "scylladb", seed)

	args, err = splitShellWords("--authenticator PasswordAuthenticator --authorizer=CassandraAuthorizer")
	require.NoError(t, err)
	got, ok := option(args, "authenticator")
	require.True(t, ok)
	require.Equal(t, "PasswordAuthenticator", got)
	got, ok = option(args, "authorizer")
	require.True(t, ok)
	require.Equal(t, "CassandraAuthorizer", got)
}

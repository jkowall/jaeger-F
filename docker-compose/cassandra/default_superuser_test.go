// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package cassandra

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"go.yaml.in/yaml/v3"
)

// composeFiles are the Cassandra development stacks that share one startup
// command: enable PasswordAuthenticator and publish the client ports.
func composeFiles(t *testing.T) []string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test file")
	}
	dir := filepath.Dir(thisFile)
	return []string{
		filepath.Join(dir, "v4", "docker-compose.yaml"),
		filepath.Join(dir, "v5", "docker-compose.yaml"),
	}
}

type composeService struct {
	Image   string   `yaml:"image"`
	Ports   []string `yaml:"ports"`
	Command string   `yaml:"command"`
	Health  struct {
		Test []string `yaml:"test"`
	} `yaml:"healthcheck"`
}

type composeFile struct {
	Services map[string]composeService `yaml:"services"`
}

func loadCompose(t *testing.T, path string) composeFile {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var file composeFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return file
}

// publishedBeyondLoopback reports whether containerPort is published on a
// host address another machine can connect to. Compose short syntax with no
// host IP binds every interface.
func publishedBeyondLoopback(specs []string, containerPort string) bool {
	for _, spec := range specs {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		if slash := strings.IndexByte(spec, '/'); slash >= 0 {
			spec = spec[:slash]
		}
		parts := strings.Split(spec, ":")
		var hostIP, ctr string
		switch len(parts) {
		case 1:
			ctr = parts[0]
		case 2:
			ctr = parts[1]
		default:
			hostIP = parts[0]
			ctr = parts[len(parts)-1]
		}
		if ctr != containerPort {
			continue
		}
		switch hostIP {
		case "", "0.0.0.0", "::", "[::]":
			return true
		}
	}
	return false
}

func enablesPasswordAuthenticator(command string) bool {
	return strings.Contains(command, "PasswordAuthenticator")
}

// commandReplacesDefaultPassword reports whether the startup command changes
// the image default role password before clients are accepted.
func commandReplacesDefaultPassword(command string) bool {
	upper := strings.ToUpper(command)
	if !strings.Contains(upper, "PASSWORD") {
		return false
	}
	return strings.Contains(upper, "ALTER ROLE") || strings.Contains(upper, "ALTER USER")
}

func healthcheckCredentials(test []string) (user, pass string, ok bool) {
	for i := 0; i < len(test); i++ {
		switch test[i] {
		case "-u":
			if i+1 < len(test) {
				user = test[i+1]
			}
		case "-p":
			if i+1 < len(test) {
				pass = test[i+1]
			}
		}
	}
	if user == "" || pass == "" {
		return "", "", false
	}
	return user, pass, true
}

// TestDevComposeDoesNotExposeImageDefaultSuperuser fails while a development
// compose file publishes a client port and leaves the image default superuser
// in place. Removing the host port publish, or replacing that password in the
// startup command before clients connect, makes it pass.
func TestDevComposeDoesNotExposeImageDefaultSuperuser(t *testing.T) {
	probeAddr := os.Getenv("CASSANDRA_PROBE_ADDR")
	probeMajor := os.Getenv("CASSANDRA_PROBE_MAJOR")

	for _, path := range composeFiles(t) {
		path := path
		t.Run(filepath.Base(filepath.Dir(path)), func(t *testing.T) {
			file := loadCompose(t, path)
			for name, svc := range file.Services {
				published := publishedBeyondLoopback(svc.Ports, "9042") || publishedBeyondLoopback(svc.Ports, "9160")
				if !published || !enablesPasswordAuthenticator(svc.Command) {
					continue
				}
				replaced := commandReplacesDefaultPassword(svc.Command)
				user, pass, credsOK := healthcheckCredentials(svc.Health.Test)
				// The image default password is the same string as the default role name,
				// so a healthcheck that logs in with that pair has not replaced it.
				usesDefaultPair := credsOK && user == pass
				if replaced && !usesDefaultPair {
					continue
				}

				major := filepath.Base(filepath.Dir(path))
				if probeAddr != "" && credsOK && (probeMajor == "" || probeMajor == major) {
					if err := queryWithPassword(probeAddr, user, "placeholder"); err == nil {
						t.Fatalf("service %s accepted a placeholder password; authentication is not enforced", name)
					}
					if err := createAndDropKeyspace(probeAddr, user, pass); err == nil {
						t.Fatalf("service %s: healthcheck credentials created and dropped a keyspace on %s", name, probeAddr)
					}
					// Role name used as the password is the image default, even if the
					// healthcheck text was edited without changing the role.
					if err := createAndDropKeyspace(probeAddr, user, user); err == nil {
						t.Fatalf("service %s: image default superuser created and dropped a keyspace on %s", name, probeAddr)
					}
				}

				t.Fatalf("service %s publishes Cassandra client ports while PasswordAuthenticator still uses the image default superuser", name)
			}
		})
	}
}

func queryWithPassword(addr, user, pass string) error {
	session, err := sessionFor(addr, user, pass)
	if err != nil {
		return err
	}
	defer session.Close()
	var now time.Time
	return session.Query("SELECT toTimestamp(now()) FROM system.local").Scan(&now)
}

func createAndDropKeyspace(addr, user, pass string) error {
	session, err := sessionFor(addr, user, pass)
	if err != nil {
		return err
	}
	defer session.Close()
	const ks = "probe_default_superuser"
	if err := session.Query(fmt.Sprintf(
		"CREATE KEYSPACE %s WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}",
		ks,
	)).Exec(); err != nil {
		return err
	}
	return session.Query("DROP KEYSPACE " + ks).Exec()
}

func sessionFor(addr, user, pass string) (*gocql.Session, error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return nil, err
	}
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Authenticator = gocql.PasswordAuthenticator{
		Username: user,
		Password: pass,
		AllowedAuthenticators: []string{
			"org.apache.cassandra.auth.PasswordAuthenticator",
		},
	}
	cluster.DisableInitialHostLookup = true
	cluster.Consistency = gocql.One
	cluster.Timeout = 20 * time.Second
	cluster.ConnectTimeout = 20 * time.Second
	cluster.NumConns = 1
	return cluster.CreateSession()
}

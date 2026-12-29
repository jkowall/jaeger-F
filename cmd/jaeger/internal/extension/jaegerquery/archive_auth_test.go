// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/storagetest"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configauth"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/internal/storageconfig"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/internal/auth/bearertoken"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

const (
	primaryStorageName = "primary"
	archiveStorageName = "archive"

	// admittedUserHeader is the test authenticator's header. The value is an
	// obvious placeholder, not a credential.
	admittedUserHeader = "X-Test-User"
	admittedUserValue  = "admitted"
)

// archiveDeployment is the product path the archive write uses: jaeger_storage
// memory backends, then the jaeger_query extension with traces_archive set.
type archiveDeployment struct {
	httpAddr string
	grpcAddr string
	primary  tracestore.Reader
	archive  tracestore.Reader
	writer   tracestore.Writer
}

// TestUnauthenticatedArchiveWriteIsRejected is the spec for the missing
// authorization on archive writes. It fails while an anonymous caller can copy
// a primary trace into archive storage, and passes once that call is rejected
// and the archive store is left unchanged.
func TestUnauthenticatedArchiveWriteIsRejected(t *testing.T) {
	spanStart := time.Unix(1_700_000_000, 0).UTC()
	windowFrom := spanStart.Add(-time.Minute)
	windowTo := spanStart.Add(time.Minute)
	target := model.TraceID{High: 0x1000, Low: 0x2000}
	other := model.TraceID{High: 0x3000, Low: 0x4000}

	t.Run("http", func(t *testing.T) {
		dep := startArchiveDeployment(t, false, nil)
		seedTraces(t, dep, spanStart, target, other)
		statusCode := postArchive(t, dep.httpAddr, target, 0, 0, nil)
		require.Falsef(t, traceStored(t, dep.archive, target),
			"POST /api/archive/%s wrote the primary trace into archive storage (HTTP %d)", target, statusCode)
		require.Falsef(t, traceStored(t, dep.archive, other),
			"POST /api/archive/%s wrote a different primary trace into archive storage", target)
		require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, statusCode)
	})

	t.Run("http with bearer token and time window", func(t *testing.T) {
		dep := startArchiveDeployment(t, true, nil)
		seedTraces(t, dep, spanStart, target, other)
		header := http.Header{}
		header.Set("Authorization", "Bearer not-a-credential")
		statusCode := postArchive(t, dep.httpAddr, target, windowFrom.UnixMicro(), windowTo.UnixMicro(), header)
		require.Falsef(t, traceStored(t, dep.archive, target),
			"POST /api/archive/%s with a bearer token and start/end wrote the primary trace into archive storage (HTTP %d)", target, statusCode)
		require.Falsef(t, traceStored(t, dep.archive, other),
			"POST /api/archive/%s wrote a different primary trace into archive storage", target)
		require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, statusCode)
	})

	t.Run("grpc", func(t *testing.T) {
		dep := startArchiveDeployment(t, false, nil)
		seedTraces(t, dep, spanStart, target, other)
		err := grpcArchive(t, dep.grpcAddr, target, time.Time{}, time.Time{}, nil)
		require.Falsef(t, traceStored(t, dep.archive, target),
			"ArchiveTrace wrote the primary trace into archive storage: %v", err)
		require.False(t, traceStored(t, dep.archive, other),
			"ArchiveTrace wrote a different primary trace into archive storage")
		requireArchiveRejected(t, err)
	})

	t.Run("grpc with bearer token and time window", func(t *testing.T) {
		dep := startArchiveDeployment(t, false, nil)
		seedTraces(t, dep, spanStart, target, other)
		md := metadata.Pairs(bearertoken.Key, "not-a-credential")
		err := grpcArchive(t, dep.grpcAddr, target, windowFrom, windowTo, md)
		require.Falsef(t, traceStored(t, dep.archive, target),
			"ArchiveTrace with a bearer token and start/end wrote the primary trace into archive storage: %v", err)
		require.False(t, traceStored(t, dep.archive, other),
			"ArchiveTrace wrote a different primary trace into archive storage")
		requireArchiveRejected(t, err)
	})
}

// TestConfiguredAuthenticatorArchivesOnlyAdmittedRequest checks the boundary
// the unauthenticated tests require: a caller the configured authenticator
// rejects does not write, and a caller it admits writes only the trace id in
// that request.
func TestConfiguredAuthenticatorArchivesOnlyAdmittedRequest(t *testing.T) {
	spanStart := time.Unix(1_700_000_000, 0).UTC()
	target := model.TraceID{High: 0x1111, Low: 0x2222}
	other := model.TraceID{High: 0x3333, Low: 0x4444}
	authID := component.MustNewID("archive_test_auth")
	dep := startArchiveDeployment(t, false, &authID)
	seedTraces(t, dep, spanStart, target, other)

	rejectedHTTP := postArchive(t, dep.httpAddr, other, 0, 0, nil)
	require.Falsef(t, traceStored(t, dep.archive, other),
		"unadmitted POST /api/archive/%s wrote into archive storage (HTTP %d)", other, rejectedHTTP)
	require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rejectedHTTP)

	rejectedGRPC := grpcArchive(t, dep.grpcAddr, other, time.Time{}, time.Time{}, metadata.Pairs("x-unrelated", "no"))
	require.Falsef(t, traceStored(t, dep.archive, other),
		"unadmitted ArchiveTrace wrote into archive storage: %v", rejectedGRPC)
	requireArchiveRejected(t, rejectedGRPC)

	admittedHeader := http.Header{}
	admittedHeader.Set(admittedUserHeader, admittedUserValue)
	admittedHTTP := postArchive(t, dep.httpAddr, target, 0, 0, admittedHeader)
	require.Equal(t, http.StatusOK, admittedHTTP)
	require.Truef(t, traceStored(t, dep.archive, target),
		"admitted POST /api/archive/%s did not archive that trace", target)
	require.Falsef(t, traceStored(t, dep.archive, other),
		"admitted POST /api/archive/%s also archived %s", target, other)

	err := grpcArchive(t, dep.grpcAddr, target, time.Time{}, time.Time{}, metadata.Pairs("x-test-user", admittedUserValue))
	require.NoError(t, err)
	require.True(t, traceStored(t, dep.archive, target))
	require.Falsef(t, traceStored(t, dep.archive, other),
		"admitted ArchiveTrace archived %s, which the request did not name", other)
}

func startArchiveDeployment(t *testing.T, propagateBearer bool, authID *component.ID) *archiveDeployment {
	t.Helper()
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")

	tel := component.TelemetrySettings{
		Logger:         zap.NewNop(),
		MeterProvider:  noopmetric.NewMeterProvider(),
		TracerProvider: nooptrace.NewTracerProvider(),
	}
	storageCfg := &jaegerstorage.Config{
		Config: storageconfig.Config{
			TraceBackends: map[string]storageconfig.TraceBackend{
				primaryStorageName: {Memory: &memory.Configuration{MaxTraces: 16}},
				archiveStorageName: {Memory: &memory.Configuration{MaxTraces: 16}},
			},
		},
	}
	storageExt, err := jaegerstorage.NewFactory().Create(context.Background(), extension.Settings{
		ID:                jaegerstorage.ID,
		TelemetrySettings: tel,
	}, storageCfg)
	require.NoError(t, err)
	storageAPI, ok := storageExt.(jaegerstorage.Extension)
	require.True(t, ok)

	cfg := createDefaultConfig().(*Config)
	cfg.Storage.TracesPrimary = primaryStorageName
	cfg.Storage.TracesArchive = archiveStorageName
	cfg.BearerTokenPropagation = propagateBearer
	cfg.AI = configoptional.None[jaegerai.Config]()
	cfg.HTTP.NetAddr.Endpoint = "127.0.0.1:0"
	cfg.HTTP.NetAddr.Transport = confignet.TransportTypeTCP
	cfg.GRPC.NetAddr.Endpoint = "127.0.0.1:0"
	cfg.GRPC.NetAddr.Transport = confignet.TransportTypeTCP
	if authID != nil {
		cfg.HTTP.Auth = configoptional.Some(confighttp.AuthConfig{
			Config: configauth.Config{AuthenticatorID: *authID},
		})
		cfg.GRPC.Auth = configoptional.Some(configauth.Config{AuthenticatorID: *authID})
	}

	querySrv := newServer(cfg, tel)
	host := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, storageExt)
	if authID != nil {
		host = host.WithExtension(*authID, &headerAuthenticator{header: admittedUserHeader})
	}
	require.NoError(t, storageExt.Start(context.Background(), host))
	t.Cleanup(func() {
		require.NoError(t, storageExt.Shutdown(context.Background()))
	})
	require.NoError(t, querySrv.Start(context.Background(), host))
	t.Cleanup(func() {
		require.NoError(t, querySrv.Shutdown(context.Background()))
	})

	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + querySrv.server.HTTPAddr() + "/")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return true
	}, 10*time.Second, 10*time.Millisecond)

	primaryFactory, err := storageAPI.TraceStorageFactory(primaryStorageName)
	require.NoError(t, err)
	archiveFactory, err := storageAPI.TraceStorageFactory(archiveStorageName)
	require.NoError(t, err)
	primaryReader, err := primaryFactory.CreateTraceReader()
	require.NoError(t, err)
	primaryWriter, err := primaryFactory.CreateTraceWriter()
	require.NoError(t, err)
	archiveReader, err := archiveFactory.CreateTraceReader()
	require.NoError(t, err)

	return &archiveDeployment{
		httpAddr: querySrv.server.HTTPAddr(),
		grpcAddr: querySrv.server.GRPCAddr(),
		primary:  primaryReader,
		archive:  archiveReader,
		writer:   primaryWriter,
	}
}

func seedTraces(t *testing.T, dep *archiveDeployment, spanStart time.Time, ids ...model.TraceID) {
	t.Helper()
	for i, id := range ids {
		require.NoError(t, dep.writer.WriteTraces(context.Background(), singleSpanTrace(id, spanStart, byte(i+1))))
		require.Truef(t, traceStored(t, dep.primary, id), "primary storage did not accept trace %s", id)
		require.Falsef(t, traceStored(t, dep.archive, id), "archive storage already held trace %s", id)
	}
}

func singleSpanTrace(id model.TraceID, start time.Time, spanByte byte) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(conventions.ServiceNameKey, "customer-api")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(v1adapter.FromV1TraceID(id))
	span.SetSpanID(pcommon.SpanID{spanByte, 2, 3, 4, 5, 6, 7, 8})
	span.SetName("checkout")
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Second)))
	return td
}

func traceStored(t *testing.T, reader tracestore.Reader, id model.TraceID) bool {
	t.Helper()
	found := false
	for batch, err := range reader.GetTraces(context.Background(), tracestore.GetTraceParams{
		TraceID: v1adapter.FromV1TraceID(id),
	}) {
		require.NoError(t, err)
		if len(batch) > 0 {
			found = true
		}
	}
	return found
}

func postArchive(t *testing.T, httpAddr string, id model.TraceID, startMicros, endMicros int64, header http.Header) int {
	t.Helper()
	url := fmt.Sprintf("http://%s/api/archive/%s", httpAddr, id.String())
	if startMicros != 0 || endMicros != 0 {
		url += fmt.Sprintf("?start=%d&end=%d", startMicros, endMicros)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	require.NoError(t, err)
	for key, values := range header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	return resp.StatusCode
}

func grpcArchive(t *testing.T, grpcAddr string, id model.TraceID, start, end time.Time, md metadata.MD) error {
	t.Helper()
	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if md != nil {
		ctx = metadata.NewOutgoingContext(ctx, md)
	}
	_, err = api_v2.NewQueryServiceClient(conn).ArchiveTrace(ctx, &api_v2.ArchiveTraceRequest{
		TraceID:   id,
		StartTime: start,
		EndTime:   end,
	})
	return err
}

func requireArchiveRejected(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.Contains(t, []codes.Code{codes.Unauthenticated, codes.PermissionDenied}, status.Code(err),
		"archive call failed with %v", err)
}

// headerAuthenticator admits only a request that carries admittedUserHeader.
// HTTP canonicalizes the header name; gRPC metadata keys are lowercase.
type headerAuthenticator struct {
	component.StartFunc
	component.ShutdownFunc
	header string
}

func (a *headerAuthenticator) Authenticate(ctx context.Context, sources map[string][]string) (context.Context, error) {
	for _, key := range []string{a.header, http.CanonicalHeaderKey(a.header), "x-test-user"} {
		for _, value := range sources[key] {
			if value == admittedUserValue {
				return ctx, nil
			}
		}
	}
	return ctx, status.Error(codes.Unauthenticated, "caller is not admitted")
}

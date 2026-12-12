// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

type testWriterServer struct {
	ptraceotlp.UnimplementedGRPCServer

	err error
}

func (s *testWriterServer) Export(
	context.Context,
	ptraceotlp.ExportRequest,
) (ptraceotlp.ExportResponse, error) {
	return ptraceotlp.NewExportResponse(), s.err
}

func startWriterServer(t *testing.T, testServer ptraceotlp.GRPCServer) *grpc.ClientConn {
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)

	server := grpc.NewServer()
	ptraceotlp.RegisterGRPCServer(server, testServer)

	go func() {
		server.Serve(listener)
	}()

	conn, err := grpc.NewClient(
		listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)

	t.Cleanup(
		func() {
			conn.Close()
			server.Stop()
			listener.Close()
		},
	)

	return conn
}

func TestTraceWriter_WriteTraces(t *testing.T) {
	resourceExhaustedWithRetryInfo, err := status.New(codes.ResourceExhausted, "try later").WithDetails(&errdetails.RetryInfo{})
	require.NoError(t, err)

	tests := []struct {
		name              string
		serverErr         error
		expectedCode      codes.Code
		expectedPermanent bool
	}{
		{
			name: "no error",
		},
		{
			name:              "undecodable request is permanent",
			serverErr:         status.Error(codes.Internal, grpcUnmarshalErrorPrefix+": test"),
			expectedCode:      codes.Internal,
			expectedPermanent: true,
		},
		{
			name:         "other internal error is retryable",
			serverErr:    status.Error(codes.Internal, "test"),
			expectedCode: codes.Internal,
		},
		{
			name:              "invalid argument is permanent",
			serverErr:         status.Error(codes.InvalidArgument, "test"),
			expectedCode:      codes.InvalidArgument,
			expectedPermanent: true,
		},
		{
			name:         "unknown server error is retryable",
			serverErr:    assert.AnError,
			expectedCode: codes.Unknown,
		},
		{
			name:         "unavailable is retryable",
			serverErr:    status.Error(codes.Unavailable, "test"),
			expectedCode: codes.Unavailable,
		},
		{
			name:         "unauthenticated is retryable",
			serverErr:    status.Error(codes.Unauthenticated, "test"),
			expectedCode: codes.Unauthenticated,
		},
		{
			name:         "unimplemented is retryable",
			serverErr:    status.Error(codes.Unimplemented, "test"),
			expectedCode: codes.Unimplemented,
		},
		{
			name:              "resource exhausted without retry info is permanent",
			serverErr:         status.Error(codes.ResourceExhausted, "test"),
			expectedCode:      codes.ResourceExhausted,
			expectedPermanent: true,
		},
		{
			name:         "resource exhausted with retry info is retryable",
			serverErr:    resourceExhaustedWithRetryInfo.Err(),
			expectedCode: codes.ResourceExhausted,
		},
	}

	for _, gateEnabled := range []bool{true, false} {
		for _, test := range tests {
			t.Run(fmt.Sprintf("%s/gate=%t", test.name, gateEnabled), func(t *testing.T) {
				testutils.SetFeatureGate(t, permanentWriteErrorsGate, gateEnabled)
				conn := startWriterServer(t, &testWriterServer{err: test.serverErr})

				err := NewTraceWriter(conn).WriteTraces(context.Background(), ptrace.NewTraces())
				if test.serverErr == nil {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, "failed to export traces")
				assert.Equal(t, test.expectedCode, status.Code(err))
				assert.Equal(t, test.expectedPermanent && gateEnabled, consumererror.IsPermanent(err))
			})
		}
	}
}

func TestClassifyTraceWriterError_ErrorWithoutStatusIsRetryable(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)
	err := classifyTraceWriterError(assert.AnError)
	require.ErrorContains(t, err, "failed to export traces")
	assert.False(t, consumererror.IsPermanent(err))
}

// A server built on Handler returns the backend error unchanged, so a backend error without a
// gRPC status arrives as Unknown and one with a status keeps its code.
func TestTraceWriter_BackendErrorThroughHandler(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)
	tests := []struct {
		name              string
		backendErr        error
		expectedCode      codes.Code
		expectedPermanent bool
	}{
		{
			name:         "plain error is retryable",
			backendErr:   errors.New("backend failure"),
			expectedCode: codes.Unknown,
		},
		{
			name:         "internal status is retryable",
			backendErr:   status.Error(codes.Internal, "backend failure"),
			expectedCode: codes.Internal,
		},
		{
			name:         "wrapped unavailable status is retryable",
			backendErr:   fmt.Errorf("write failed: %w", status.Error(codes.Unavailable, "backend failure")),
			expectedCode: codes.Unavailable,
		},
		{
			name:              "resource exhausted status without retry info is permanent",
			backendErr:        status.Error(codes.ResourceExhausted, "backend failure"),
			expectedCode:      codes.ResourceExhausted,
			expectedPermanent: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			backend := tracestoremocks.NewWriter(t)
			backend.On("WriteTraces", mock.Anything, mock.Anything).Return(test.backendErr).Once()
			conn := startWriterServer(t, NewHandler(new(tracestoremocks.Reader), backend, nil))

			err := NewTraceWriter(conn).WriteTraces(context.Background(), ptrace.NewTraces())
			require.ErrorContains(t, err, "backend failure")
			assert.Equal(t, test.expectedCode, status.Code(err))
			assert.Equal(t, test.expectedPermanent, consumererror.IsPermanent(err))
		})
	}
}

// rawCodec sends a []byte request as is, so the test can deliver a body the server cannot decode.
type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("unexpected type %T", v)
	}
	return b, nil
}

func (rawCodec) Unmarshal([]byte, any) error { return nil }

func (rawCodec) Name() string { return "raw" }

// The status grpc-go returns for an undecodable request must be the one treated as permanent.
func TestClassifyTraceWriterError_UndecodableRequestIsPermanent(t *testing.T) {
	testutils.SetFeatureGate(t, permanentWriteErrorsGate, true)
	conn := startWriterServer(t, &testWriterServer{})

	err := conn.Invoke(
		context.Background(),
		"/opentelemetry.proto.collector.trace.v1.TraceService/Export",
		[]byte{0xff},
		new([]byte),
		grpc.ForceCodec(rawCodec{}),
	)
	require.Equal(t, codes.Internal, status.Code(err))
	assert.True(t, consumererror.IsPermanent(classifyTraceWriterError(err)))
}

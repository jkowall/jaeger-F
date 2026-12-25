// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/gorilla/websocket"
	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/storagetest"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap/zaptest"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/jaegerai"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/internal/jconfmap"
)

// callerPrompt is the chat text an anonymous client sends. It is not a
// credential. The tests fail while the query process relays it to the agent
// seeded at ws://localhost:16688.
const callerPrompt = "show the checkout trace for order 88421"

// TestEmbeddedAllInOneDoesNotRelayAnonymousChat loads the configuration the
// jaeger binary uses when no --config flag is set: the embedded all-in-one
// file, which sets jaeger_query.ai.mcp and does not set agent_url. An
// anonymous TCP client must not be able to open a chat session, and the UI
// must not advertise the assistant, even when an ACP agent is listening on
// the seeded port.
func TestEmbeddedAllInOneDoesNotRelayAnonymousChat(t *testing.T) {
	cfg := loadQueryConfig(t, embeddedAllInOne(t))
	requireAnonymousChatClosed(t, cfg)
}

// TestPartialAIBlockDoesNotRelayAnonymousChat is the same gate for any
// configuration whose ai block sets mcp and leaves agent_url unset. The
// collector unmarshals that block onto the factory default, so a seeded
// agent URL would mount chat here too, not only for the embedded file.
func TestPartialAIBlockDoesNotRelayAnonymousChat(t *testing.T) {
	const yaml = `
extensions:
  jaeger_query:
    storage:
      traces: mem
    ai:
      mcp: {}
`
	requireAnonymousChatClosed(t, loadQueryConfig(t, []byte(yaml)))
}

// TestEmptyAIBlockDoesNotRelayAnonymousChat covers an ai block that sets no
// fields. Unmarshalling that block onto the factory default must not turn the
// seeded agent URL into a running chat gateway.
func TestEmptyAIBlockDoesNotRelayAnonymousChat(t *testing.T) {
	const yaml = `
extensions:
  jaeger_query:
    storage:
      traces: mem
    ai: {}
`
	requireAnonymousChatClosed(t, loadQueryConfig(t, []byte(yaml)))
}

// TestExplicitEmptyAgentURLKeepsChatClosed is the configuration an mcp-only
// block has to behave as: agent_url cleared, telemetry MCP left on. Chat
// stays unmounted and the process does not dial the agent.
func TestExplicitEmptyAgentURLKeepsChatClosed(t *testing.T) {
	const yaml = `
extensions:
  jaeger_query:
    storage:
      traces: mem
    ai:
      agent_url: ""
      mcp: {}
`
	requireAnonymousChatClosed(t, loadQueryConfig(t, []byte(yaml)))
}

func embeddedAllInOne(t *testing.T) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	// all-in-one.yaml is the file //go:embed compiles into the jaeger binary.
	path := filepath.Join(filepath.Dir(file), "..", "..", "all-in-one.yaml")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// loadQueryConfig resolves raw the way the binary does after checkConfigAndRun
// stores it in the --config flag, then unmarshals the jaeger_query section onto
// the factory default. That is the collector's per-component step: create the
// default config, then Unmarshal the user's section over it.
func loadQueryConfig(t *testing.T, raw []byte) *Config {
	t.Helper()
	settings := jconfmap.ResolverSettings()
	settings.URIs = []string{"yaml:" + string(raw)}
	resolver, err := confmap.NewResolver(settings)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, resolver.Shutdown(context.Background()))
	})
	conf, err := resolver.Resolve(context.Background())
	require.NoError(t, err)
	sub, err := conf.Sub("extensions::jaeger_query")
	require.NoError(t, err)

	cfg := createDefaultConfig()
	require.NoError(t, sub.Unmarshal(&cfg))
	return cfg.(*Config)
}

func requireAnonymousChatClosed(t *testing.T, cfg *Config) {
	t.Helper()
	// The health checker and the chat handler both dial this port. Keep the
	// agent up for the whole assertion so a dial is observed rather than
	// refused by nothing listening.
	agent := startSeededAgent(t)

	if ai := cfg.AI.Get(); ai != nil {
		t.Logf("loaded ai.agent_url=%q ai.auth.has_value=%t http=%s", ai.AgentURL, ai.Auth.HasValue(), cfg.HTTP.NetAddr.Endpoint)
	} else {
		t.Logf("loaded ai block has no value; http=%s", cfg.HTTP.NetAddr.Endpoint)
	}

	base := startQueryServer(t, cfg)
	requireWildcardQueryPort(t, cfg.HTTP.NetAddr.Endpoint)

	status, body := postChat(t, base+"/api/ai/chat", callerPrompt)
	page := getBody(t, base+"/")
	prompts, clients, mcpURLs := agent.snapshot()

	require.Falsef(t,
		status != http.StatusNotFound ||
			strings.Contains(strings.Join(prompts, "\n"), callerPrompt) ||
			strings.Contains(page, `"aiAssistant":true`) ||
			len(clients) != 0 ||
			len(mcpURLs) != 0,
		"anonymous caller reached the seeded chat gateway\nstatus=%d\nbody=%s\nclients=%q\nprompts=%q\nmcp=%q\npage-has-assistant=%t",
		status, body, clients, prompts, mcpURLs, strings.Contains(page, `"aiAssistant":true`),
	)

	// The health checker runs its first probe asynchronously. A dial that
	// lands after the POST must still leave the assistant hidden and must
	// not open a session.
	require.Never(t, func() bool {
		prompts, clients, mcpURLs = agent.snapshot()
		page = getBody(t, base+"/")
		return strings.Contains(page, `"aiAssistant":true`) ||
			len(clients) != 0 ||
			len(prompts) != 0 ||
			len(mcpURLs) != 0
	}, 3*time.Second, 50*time.Millisecond)
}

func startQueryServer(t *testing.T, cfg *Config) string {
	t.Helper()
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	tel := component.TelemetrySettings{
		Logger:         zaptest.NewLogger(t),
		TracerProvider: nooptrace.NewTracerProvider(),
		MeterProvider:  noopmetric.NewMeterProvider(),
	}
	host := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, fakeStorageExt{})
	srv := newServer(cfg, tel)
	// Shutdown uses a fresh context: t.Context() is canceled before Cleanup runs.
	t.Cleanup(func() {
		require.NoError(t, srv.Shutdown(context.Background()))
	})
	require.NoError(t, srv.Start(t.Context(), host))

	base := queryBaseURL(srv.server.HTTPAddr())
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/", nil)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond, "query server did not accept connections at %s", base)
	return base
}

func queryBaseURL(endpoint string) string {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "http://" + endpoint
	}
	// An empty host, 0.0.0.0, or :: is a wildcard bind. Dialing loopback reaches it.
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func postChat(t *testing.T, url, prompt string) (int, string) {
	t.Helper()
	body := fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, prompt)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	require.NoError(t, err)
	return resp.StatusCode, string(got)
}

func getBody(t *testing.T, url string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	require.NoError(t, err)
	return string(got)
}

// requireWildcardQueryPort checks the kernel table for the listener the query
// server bound from its configured endpoint. A wildcard local address is how
// a client off this host reaches the port.
func requireWildcardQueryPort(t *testing.T, endpoint string) {
	t.Helper()
	_, port, err := net.SplitHostPort(endpoint)
	require.NoError(t, err)
	var portN int
	_, err = fmt.Sscan(port, &portN)
	require.NoError(t, err)
	suffix := fmt.Sprintf(":%04X", portN)

	wildcard := false
	var locals []string
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		lines := strings.Split(string(data), "\n")
		for _, line := range lines[1:] {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			local := strings.ToUpper(fields[1])
			if !strings.HasSuffix(local, suffix) || fields[3] != "0A" {
				continue
			}
			locals = append(locals, path+":"+local)
			ip := strings.Split(local, ":")[0]
			if strings.Trim(ip, "0") == "" {
				wildcard = true
			}
		}
	}
	require.NotEmpty(t, locals, "no listener on port %s", port)
	require.Truef(t, wildcard, "query port %s is not bound to the unspecified address: %v", port, locals)
}

// recordingAgent is an ACP agent bound to the port the query defaults dial.
// It records initialize, session, and prompt traffic and accepts the
// WebSocket the gateway opens. Methods the gateway does not call answer
// "method not found", matching acp.Agent at acp-go-sdk v0.13.5.
type recordingAgent struct {
	mu      sync.Mutex
	clients []string
	prompts []string
	mcpURLs []string
}

func (a *recordingAgent) snapshot() (prompts, clients, mcpURLs []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.prompts...), append([]string(nil), a.clients...), append([]string(nil), a.mcpURLs...)
}

func (a *recordingAgent) Initialize(_ context.Context, params acp.InitializeRequest) (acp.InitializeResponse, error) {
	name := ""
	if params.ClientInfo != nil {
		name = params.ClientInfo.Name
	}
	a.mu.Lock()
	a.clients = append(a.clients, name)
	a.mu.Unlock()
	return acp.InitializeResponse{
		ProtocolVersion: params.ProtocolVersion,
		AgentCapabilities: acp.AgentCapabilities{
			McpCapabilities: acp.McpCapabilities{Http: true},
		},
	}, nil
}

func (a *recordingAgent) NewSession(_ context.Context, params acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, server := range params.McpServers {
		if server.Http != nil {
			a.mcpURLs = append(a.mcpURLs, server.Http.Url)
		}
	}
	return acp.NewSessionResponse{SessionId: "sess-seeded"}, nil
}

func (a *recordingAgent) Prompt(_ context.Context, params acp.PromptRequest) (acp.PromptResponse, error) {
	var text strings.Builder
	for _, block := range params.Prompt {
		if block.Text != nil {
			text.WriteString(block.Text.Text)
		}
	}
	a.mu.Lock()
	a.prompts = append(a.prompts, text.String())
	a.mu.Unlock()
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func (recordingAgent) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, acp.NewMethodNotFound(acp.AgentMethodAuthenticate)
}

func (recordingAgent) Logout(context.Context, acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, acp.NewMethodNotFound(acp.AgentMethodLogout)
}

func (recordingAgent) Cancel(context.Context, acp.CancelNotification) error {
	return acp.NewMethodNotFound(acp.AgentMethodSessionCancel)
}

func (recordingAgent) CloseSession(context.Context, acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionClose)
}

func (recordingAgent) ListSessions(context.Context, acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionList)
}

func (recordingAgent) ResumeSession(context.Context, acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionResume)
}

func (recordingAgent) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionSetConfigOption)
}

func (recordingAgent) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, acp.NewMethodNotFound(acp.AgentMethodSessionSetMode)
}

func startSeededAgent(t *testing.T) *recordingAgent {
	t.Helper()
	agent := &recordingAgent{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		adapter := jaegerai.NewWsAdapter(conn, zaptest.NewLogger(t))
		asc := acp.NewAgentSideConnection(agent, adapter, adapter)
		<-asc.Done()
	})

	var listeners []net.Listener
	for _, addr := range []string{"127.0.0.1:16688", "[::1]:16688"} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Logf("not listening on %s: %v", addr, err)
			continue
		}
		listeners = append(listeners, ln)
		srv := &http.Server{Handler: handler}
		go func() { _ = srv.Serve(ln) }()
	}
	require.NotEmpty(t, listeners, "agent must listen on localhost:16688")
	t.Cleanup(func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	})
	return agent
}

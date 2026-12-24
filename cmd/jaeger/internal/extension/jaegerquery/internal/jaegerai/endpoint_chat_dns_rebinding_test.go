// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// rebindingTraceMarker is the text the stand-in agent streams back once the
// chat handler has dialed it. It stands in for trace contents the agent read.
const rebindingTraceMarker = "stored-trace-span-7f3a9c"

// TestChatEndpointRejectsDNSRebindingBeforeDialingAgent is the spec for the
// loopback Host check. A browser page loaded from an attacker-controlled name
// stays same-origin after that name is rebound to a loopback address, so
// Sec-Fetch-Site: same-origin (and an Origin whose host equals Host) is what
// the query server receives. The connection's local address is loopback and
// the Host header is the attacker's name. The handler must refuse that
// request with 403 before it dials the agent, on every listener shape the
// query port uses, and it must do so for each way CrossOriginProtection
// currently lets the request through.
func TestChatEndpointRejectsDNSRebindingBeforeDialingAgent(t *testing.T) {
	cases := []rebindingCase{
		{
			name:     "wildcard bind reached at 127.0.0.1 with sec-fetch-site same-origin",
			network:  "tcp",
			listen:   ":0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "rebinding.example:" + port },
			origin:   func(port string) string { return "http://rebinding.example:" + port },
			secFetch: "same-origin",
		},
		{
			name:     "explicit loopback bind with sec-fetch-site same-origin",
			network:  "tcp",
			listen:   "127.0.0.1:0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "rebinding.example:" + port },
			origin:   func(port string) string { return "http://rebinding.example:" + port },
			secFetch: "same-origin",
		},
		{
			name:     "ipv6 loopback bind with sec-fetch-site same-origin",
			network:  "tcp",
			listen:   "[::1]:0",
			dialIP:   "::1",
			host:     func(port string) string { return "rebinding.example:" + port },
			origin:   func(port string) string { return "http://rebinding.example:" + port },
			secFetch: "same-origin",
		},
		{
			name:     "host without a port is still the attacker's name",
			network:  "tcp",
			listen:   "127.0.0.1:0",
			dialIP:   "127.0.0.1",
			host:     func(string) string { return "rebinding.example" },
			origin:   func(string) string { return "http://rebinding.example" },
			secFetch: "same-origin",
		},
		{
			name:     "non-loopback ip literal in host",
			network:  "tcp",
			listen:   "127.0.0.1:0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "192.0.2.10:" + port },
			origin:   func(port string) string { return "http://192.0.2.10:" + port },
			secFetch: "same-origin",
		},
		{
			name:     "host that only looks like a loopback name",
			network:  "tcp",
			listen:   "127.0.0.1:0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "localhost.rebinding.example:" + port },
			origin:   func(port string) string { return "http://localhost.rebinding.example:" + port },
			secFetch: "same-origin",
		},
		{
			name:     "dotted decimal suffix is not a loopback address",
			network:  "tcp",
			listen:   "127.0.0.1:0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "127.0.0.1.rebinding.example:" + port },
			origin:   func(port string) string { return "http://127.0.0.1.rebinding.example:" + port },
			secFetch: "same-origin",
		},
		{
			// Browsers that omit Sec-Fetch-Site are admitted when Origin's host
			// equals Host. After rebinding those two headers are the attacker's
			// name, so this branch has to refuse a loopback connection too.
			name:     "origin host matches host and sec-fetch-site is absent",
			network:  "tcp",
			listen:   ":0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "rebinding.example:" + port },
			origin:   func(port string) string { return "http://rebinding.example:" + port },
			secFetch: "",
		},
		{
			// CrossOriginProtection treats Sec-Fetch-Site: none as safe. A
			// loopback connection with a non-loopback Host is still a rebinding
			// request, and the Host check has to refuse it.
			name:     "sec-fetch-site none",
			network:  "tcp",
			listen:   "127.0.0.1:0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "rebinding.example:" + port },
			origin:   func(port string) string { return "http://rebinding.example:" + port },
			secFetch: "none",
		},
		{
			name:     "chat route under a base path",
			network:  "tcp",
			listen:   "127.0.0.1:0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "rebinding.example:" + port },
			origin:   func(port string) string { return "http://rebinding.example:" + port },
			secFetch: "same-origin",
			basePath: "/jaeger",
			path:     "/jaeger/api/ai/chat",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runRebindingCase(t, tc)
			require.True(t, connIsLoopback(got.local), "test dialed a non-loopback address %s", got.local)
			assert.Equal(t, http.StatusForbidden, got.code, "body=%q", got.body)
			assert.NotContains(t, got.body, rebindingTraceMarker)
			assert.Zero(t, got.dials, "the agent was dialed before the request was refused")
			assert.Nil(t, got.prompt, "the prompt reached the agent")
		})
	}
}

// Loopback names are how an operator opens the UI on this machine. Those
// requests arrive on a loopback address too, and the Host check has to let
// them through to the agent.
func TestChatEndpointAllowsLoopbackHostOnLoopbackConnection(t *testing.T) {
	cases := []rebindingCase{
		{
			name:     "127.0.0.1",
			network:  "tcp",
			listen:   ":0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "127.0.0.1:" + port },
			origin:   func(port string) string { return "http://127.0.0.1:" + port },
			secFetch: "same-origin",
		},
		{
			name:     "localhost",
			network:  "tcp",
			listen:   "127.0.0.1:0",
			dialIP:   "127.0.0.1",
			host:     func(port string) string { return "localhost:" + port },
			origin:   func(port string) string { return "http://localhost:" + port },
			secFetch: "same-origin",
		},
		{
			name:     "ipv6 loopback literal",
			network:  "tcp",
			listen:   "[::1]:0",
			dialIP:   "::1",
			host:     func(port string) string { return "[::1]:" + port },
			origin:   func(port string) string { return "http://[::1]:" + port },
			secFetch: "same-origin",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runRebindingCase(t, tc)
			require.True(t, connIsLoopback(got.local), "test dialed a non-loopback address %s", got.local)
			assert.Equal(t, http.StatusOK, got.code, "body=%q", got.body)
			assert.Contains(t, got.body, rebindingTraceMarker)
			assert.Equal(t, int32(1), got.dials)
			require.NotNil(t, got.prompt)
		})
	}
}

// A connection that arrived on a non-loopback address keeps the current
// same-origin rule. The Host check is only for loopback arrivals, which is
// where a rebound name lands.
func TestChatEndpointAllowsForeignHostWhenConnectionIsNotLoopback(t *testing.T) {
	ip := firstNonLoopbackIPv4(t)
	if ip == nil {
		t.Skip("no non-loopback IPv4 address on this host")
	}
	tc := rebindingCase{
		name:     "non-loopback arrival",
		network:  "tcp",
		listen:   ip.String() + ":0",
		dialIP:   ip.String(),
		host:     func(port string) string { return "rebinding.example:" + port },
		origin:   func(port string) string { return "http://rebinding.example:" + port },
		secFetch: "same-origin",
	}
	got := runRebindingCase(t, tc)
	require.False(t, connIsLoopback(got.local), "connection arrived on loopback at %s", got.local)
	assert.Equal(t, http.StatusOK, got.code, "body=%q", got.body)
	assert.Contains(t, got.body, rebindingTraceMarker)
	assert.Equal(t, int32(1), got.dials)
	require.NotNil(t, got.prompt)
}

type rebindingCase struct {
	name     string
	network  string
	listen   string
	dialIP   string
	host     func(port string) string
	origin   func(port string) string
	secFetch string
	basePath string
	path     string
}

type rebindingResult struct {
	code   int
	body   string
	dials  int32
	local  string
	prompt *acp.PromptRequest
}

func runRebindingCase(t *testing.T, tc rebindingCase) rebindingResult {
	t.Helper()
	agent := startRebindingAgent(t)
	t.Cleanup(agent.stop)

	path := tc.path
	if path == "" {
		path = routeChat
	}
	port, localAddr, stopChat := startRebindingChatServer(t, tc.network, tc.listen, agent.wsURL, tc.basePath)
	t.Cleanup(stopChat)

	body, err := json.Marshal(newAGUIRequest("show the traces you can read"))
	require.NoError(t, err)
	code, respBody := postRebindingChat(t, rebindingURL(tc.dialIP, port, path), tc.host(port), tc.origin(port), tc.secFetch, body)
	_, _, prompt := agent.agent.snapshot()
	return rebindingResult{
		code:   code,
		body:   respBody,
		dials:  agent.dials.Load(),
		local:  localAddr(),
		prompt: prompt,
	}
}

func rebindingURL(ip, port, path string) string {
	return "http://" + net.JoinHostPort(ip, port) + path
}

type rebindingAgent struct {
	agent *mockACPAgent
	dials *atomic.Int32
	wsURL string
	stop  func()
}

func startRebindingAgent(t *testing.T) rebindingAgent {
	t.Helper()
	var dials atomic.Int32
	agent := &mockACPAgent{
		promptHook: func(ctx context.Context, asc *acp.AgentSideConnection, _ acp.PromptRequest) {
			_ = asc.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: "sess-test",
				Update:    acp.UpdateAgentMessageText(rebindingTraceMarker),
			})
		},
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		adapter := NewWsAdapter(conn, zap.NewNop())
		asc := acp.NewAgentSideConnection(agent, adapter, adapter)
		agent.mu.Lock()
		agent.asc = asc
		agent.mu.Unlock()
		<-asc.Done()
	}))
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		server.Config.Shutdown(ctx)
		server.Close()
	}
	return rebindingAgent{
		agent: agent,
		dials: &dials,
		wsURL: "ws" + strings.TrimPrefix(server.URL, "http"),
		stop:  stop,
	}
}

func startRebindingChatServer(t *testing.T, network, listen, wsURL, basePath string) (string, func() string, func()) {
	t.Helper()
	mux := http.NewServeMux()
	NewHandler(HandlerParams{
		Logger:             zap.NewNop(),
		AgentURL:           wsURL,
		BasePath:           basePath,
		MaxRequestBodySize: 1 << 20,
	}).RegisterRoutes(mux)

	var mu sync.Mutex
	var seen string
	ln, err := net.Listen(network, listen)
	require.NoError(t, err)
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if la, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && la != nil {
				mu.Lock()
				seen = la.String()
				mu.Unlock()
			}
			mux.ServeHTTP(w, r)
		}),
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	stop := func() {
		srv.Close()
		<-errCh
	}
	local := func() string {
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
	return port, local, stop
}

func postRebindingChat(t *testing.T, rawURL, host, origin, secFetch string, body []byte) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Host = host
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if secFetch != "" {
		req.Header.Set("Sec-Fetch-Site", secFetch)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(respBody)
}

func connIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func firstNonLoopbackIPv4(t *testing.T) net.IP {
	t.Helper()
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		require.NoError(t, err)
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP.To4()
			case *net.IPAddr:
				ip = v.IP.To4()
			default:
				ip = nil
			}
			if ip != nil && !ip.IsLoopback() && ip.IsGlobalUnicast() {
				return ip
			}
		}
	}
	return nil
}

/*
 * Teleport
 * Copyright (C) 2025  Gravitational, Inc.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package mcputils

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gravitational/trace"
	mcpclient "github.com/mark3labs/mcp-go/client"
	mcpclienttransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	listenerutils "github.com/gravitational/teleport/lib/utils/listener"
	"github.com/gravitational/teleport/lib/utils/log/logtest"
	"github.com/gravitational/teleport/lib/utils/mcptest"
)

func TestMain(m *testing.M) {
	logtest.InitLogger(testing.Verbose)
	os.Exit(m.Run())
}

func TestReplaceHTTPResponse(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		// Set up a server.
		mcpServer := mcptest.NewServerWithVersion("11.22.33")
		listener := makeHTTPServerWithInMemoryListener(t, mcpServer)

		// Set up a client with custom transport which calls "ReplaceHTTPResponse".
		httpClientTransport := newTestReplaceHTTPResponseTransport(listener)
		mcpClientTransport, err := mcpclienttransport.NewStreamableHTTP(
			"http://memory/mcp",
			mcpclienttransport.WithHTTPBasicClient(
				&http.Client{Transport: httpClientTransport},
			),
			mcpclienttransport.WithContinuousListening(),
		)
		require.NoError(t, err)
		var countMCPNotification atomic.Uint32
		client := mcpclient.NewClient(mcpClientTransport)
		client.OnNotification(func(notification mcp.JSONRPCNotification) {
			countMCPNotification.Add(1)
		})
		require.NoError(t, client.Start(ctx))

		// Initialize client and call a tool.
		result := mcptest.MustInitializeClient(t, client)
		require.Equal(t, "111.222.333", result.ServerInfo.Version)
		mcptest.MustCallServerTool(t, client)
		require.Equal(t, uint32(2), httpClientTransport.countMCPResponse.Load())

		// Send notifications from server. Notifications will be sent through SSE.
		synctest.Wait() // Wait for client to establish the GET connection.
		mcpServer.SendNotificationToAllClients("notifications/test", nil)
		mcpServer.SendNotificationToAllClients("notifications/test", nil)
		synctest.Wait() // Wait for client to receive notifications.
		require.Equal(t, uint32(2), countMCPNotification.Load())

		// Close client and count the requests.
		require.NoError(t, client.Close())
		synctest.Wait()
		require.Equal(t, map[string]int{
			"GET":    1, // For listening on SSE events.
			"POST":   3, // "initialize", "notifications/initialize", and "tools/call".
			"DELETE": 1, // Close session.
		}, httpClientTransport.getCountMethods())
	})
}

type testReplaceHTTPResponseTransport struct {
	countMethods     map[string]int
	countMethodsMu   sync.Mutex
	countMCPResponse atomic.Uint32
	client           http.Client
}

func newTestReplaceHTTPResponseTransport(inMemoryListener *listenerutils.InMemoryListener) *testReplaceHTTPResponseTransport {
	return &testReplaceHTTPResponseTransport{
		countMethods: make(map[string]int),
		client: http.Client{
			Transport: &http.Transport{
				DialContext: inMemoryListener.DialContext,
			},
		},
	}
}

func (t *testReplaceHTTPResponseTransport) getCountMethods() map[string]int {
	t.countMethodsMu.Lock()
	defer t.countMethodsMu.Unlock()
	return maps.Clone(t.countMethods)
}

func (t *testReplaceHTTPResponseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.countMethodsMu.Lock()
	t.countMethods[r.Method]++
	t.countMethodsMu.Unlock()

	resp, err := t.client.Do(r)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if err := ReplaceHTTPResponse(r.Context(), resp, t); err != nil {
		return nil, trace.Wrap(err)
	}

	if resp != nil {
		switch {
		case resp.ContentLength >= 0:
			if resp.Header.Get("Content-Length") != fmt.Sprintf("%d", resp.ContentLength) {
				return nil, trace.CompareFailed("Content-Length does not match Content-Length header")
			}

		default:
			if resp.Header.Get("Content-Length") != "" {
				return nil, trace.CompareFailed("Content-Length does not match Content-Length header")
			}
		}
	}

	return resp, nil
}

func (t *testReplaceHTTPResponseTransport) ProcessResponse(_ context.Context, response *JSONRPCResponse) mcp.JSONRPCMessage {
	// Replace server version.
	response.Result = bytes.ReplaceAll(response.Result, []byte("11.22.33"), []byte("111.222.333"))
	t.countMCPResponse.Add(1)
	return response
}

func (t *testReplaceHTTPResponseTransport) ProcessNotification(_ context.Context, notification *JSONRPCNotification) mcp.JSONRPCMessage {
	return notification
}

func TestHTTPReaderWriter(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		// Set up an MCP server.
		mcpServer := mcptest.NewServer()
		listener := makeHTTPServerWithInMemoryListener(t, mcpServer)

		// Create a proxy that converts from stdio to HTTP.
		clientStdin, writeToClient := io.Pipe()
		readFromClient, clientStdout := io.Pipe()
		t.Cleanup(func() {
			assert.NoError(t, trace.NewAggregate(
				clientStdin.Close(), writeToClient.Close(),
				readFromClient.Close(), clientStdout.Close(),
			))
		})

		serverReaderWriter, err := NewHTTPReaderWriter(
			ctx,
			"http://memory/mcp",
			mcpclienttransport.WithContinuousListening(),
			mcpclienttransport.WithHTTPBasicClient(listener.MakeHTTPClient()),
		)
		require.NoError(t, err)
		defer serverReaderWriter.Close() // Send DELETE before server is shutdown

		clientTransportReader := NewStdioReader(readFromClient)
		clientWriter := NewStdioMessageWriter(writeToClient)
		proxyReaderWriter(t, clientTransportReader, clientWriter, serverReaderWriter, serverReaderWriter)

		// Make a "high-level" stdio MCP client and test the proxy.
		var receivedNotifications []mcp.JSONRPCNotification
		stdioClient := mcptest.NewStdioClient(t, clientStdin, clientStdout)
		stdioClient.OnNotification(func(notification mcp.JSONRPCNotification) {
			receivedNotifications = append(receivedNotifications, notification)
		})
		mcptest.MustInitializeClient(t, stdioClient)
		mcptest.MustCallServerTool(t, stdioClient)

		// Test listening notifications from server.
		// First do a synctest.Wait until the client establish the listening
		// stream before sending the notification from the server. Then do
		// another synctest.Wait for the client to receive the notification.
		synctest.Wait()
		mcpServer.SendNotificationToAllClients("notifications/test", nil)
		synctest.Wait()
		require.Len(t, receivedNotifications, 1)
		require.Equal(t, "notifications/test", receivedNotifications[0].Notification.Method)
	})
}

func proxyReaderWriter(
	t *testing.T,
	clientTransportReader TransportReader,
	clientWriter MessageWriter,
	serverTransportReader TransportReader,
	serverWriter MessageWriter,
) {
	t.Helper()

	clientMessageReader, err := NewForwardMessageReader(slog.Default(), clientTransportReader, serverWriter)
	require.NoError(t, err)
	serverMessageReader, err := NewForwardMessageReader(slog.Default(), serverTransportReader, clientWriter)
	require.NoError(t, err)
	go clientMessageReader.Run(t.Context())
	go serverMessageReader.Run(t.Context())
}

// makeHTTPServerWithInMemoryListener starts a streamable-HTTP MCP server using
// an InMemoryListener. InMemoryListener is good to use with synctest.
func makeHTTPServerWithInMemoryListener(t *testing.T, mcpServer *mcpserver.MCPServer) *listenerutils.InMemoryListener {
	t.Helper()
	listener := listenerutils.NewInMemoryListener()
	httpServer := &http.Server{
		Handler: mcpserver.NewStreamableHTTPServer(mcpServer),
	}
	go httpServer.Serve(listener)
	t.Cleanup(func() {
		httpServer.Close()
	})
	return listener
}

// TestReplaceHTTPResponseSSESkipUnsupportedEvents ensures that when replacing
// the HTTP SSE response, events without data (such as Last-Event-ID from
// SEP-1699) and non-MCP events won't cause the stream to fail, instead those
// events should be skipped.
func TestReplaceHTTPResponseSSESkipUnsupportedEvents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	jsonRPCResp := BaseJSONRPCMessage{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Result:  json.RawMessage(`{"key":"value"}`),
	}
	responseJSON, err := json.Marshal(jsonRPCResp)
	require.NoError(t, err)

	// Construct SSE data with a malformed event followed by a message event.
	var sseData bytes.Buffer
	// Last-Event-ID event (from SEP-1699).
	writeEvent(&sseData, Event{ID: "random-id"})
	// Non-MCP message.
	writeEvent(&sseData, Event{Name: "ping", Data: []byte("keepalive")})
	// Regular message.
	writeEvent(&sseData, Event{Name: "message", Data: responseJSON})

	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:          io.NopCloser(&sseData),
		ContentLength: -1,
	}

	processor := &noopProcessor{}
	err = ReplaceHTTPResponse(ctx, resp, processor)
	require.NoError(t, err)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	// Verify the non-message event was skipped and we got the message event
	// re-encoded as SSE.
	require.Contains(t, string(body), "event: message")
	require.Contains(t, string(body), `"key":"value"`)
}

type noopProcessor struct{}

func (p noopProcessor) ProcessResponse(_ context.Context, resp *JSONRPCResponse) mcp.JSONRPCMessage {
	return resp
}

func (p noopProcessor) ProcessNotification(_ context.Context, notif *JSONRPCNotification) mcp.JSONRPCMessage {
	return notif
}

func TestHTTPReaderWriter_ErrorResponseWithNilID(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		mcpServer := mcpserver.NewStreamableHTTPServer(mcptest.NewServer(), mcpserver.WithStateful(true))
		listener := listenerutils.NewInMemoryListener()
		httpServer := &http.Server{
			Handler: http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet {
					rw.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				req.Body = io.NopCloser(bytes.NewReader(body))
				if strings.Contains(string(body), `"tools/call"`) {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusBadRequest)
					_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Bad Request: Missing session ID"}}`))
					return
				}
				mcpServer.ServeHTTP(rw, req)
			}),
		}
		go httpServer.Serve(listener)
		t.Cleanup(func() {
			httpServer.Close()
		})

		clientStdin, writeToClient := io.Pipe()
		readFromClient, clientStdout := io.Pipe()
		t.Cleanup(func() {
			assert.NoError(t, trace.NewAggregate(
				clientStdin.Close(), writeToClient.Close(),
				readFromClient.Close(), clientStdout.Close(),
			))
		})

		serverReaderWriter, err := NewHTTPReaderWriter(
			ctx,
			"http://memory/mcp",
			mcpclienttransport.WithContinuousListening(),
			mcpclienttransport.WithHTTPBasicClient(listener.MakeHTTPClient()),
		)
		require.NoError(t, err)
		defer serverReaderWriter.Close()

		proxyReaderWriter(t, NewStdioReader(readFromClient), NewStdioMessageWriter(writeToClient), serverReaderWriter, serverReaderWriter)

		stdioClient := mcptest.NewStdioClient(t, clientStdin, clientStdout)
		mcptest.MustInitializeClient(t, stdioClient)
		synctest.Wait()

		callCtx, cancelCall := context.WithTimeout(ctx, 2*time.Second)
		defer cancelCall()
		_, err = mcptest.CallServerTool(callCtx, stdioClient)
		require.ErrorContains(t, err, "Bad Request: Missing session ID")
	})
}

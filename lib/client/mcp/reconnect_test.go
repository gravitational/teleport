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

package mcp

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mcpclienttransport "github.com/mark3labs/mcp-go/client/transport"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gravitational/teleport/api/types"
	listenerutils "github.com/gravitational/teleport/lib/utils/listener"
	"github.com/gravitational/teleport/lib/utils/mcptest"
)

func TestProxyStdioConn_autoReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		app := newAppFromURI(t, "some-mcp", "mcp+stdio://")

		var serverStdioSource atomic.Value
		prepServerWithVersion := func(version string) context.CancelFunc {
			testServer := mcptest.NewServerWithVersion(version)
			testServerSource, testServerDest := mustMakeConnPair(t)
			serverStdioSource.Store(testServerSource)
			listenCtx, cancel := context.WithCancel(ctx)

			// Note that "Listen" creates a background go-routine to handle
			// notifications that keeps running until ctx is canceled. Thus,
			// cancel must be called before synctest.Wait.
			go mcpserver.NewStdioServer(testServer).Listen(listenCtx, testServerDest, testServerDest)
			return cancel
		}
		cancelServer := prepServerWithVersion("1.0.0")

		clientStdioSource, clientStdioDest := mustMakeConnPair(t)
		stdioClient := mcptest.NewStdioClientFromConn(t, clientStdioSource)
		proxyError := make(chan error, 1)

		// Start proxy.
		go func() {
			proxyError <- ProxyStdioConn(ctx, ProxyStdioConnConfig{
				ClientStdio: clientStdioDest,
				GetApp: func(ctx context.Context) (types.Application, error) {
					return app, nil
				},
				DialServer: func(ctx context.Context) (net.Conn, error) {
					return serverStdioSource.Load().(net.Conn), nil
				},
				AutoReconnect: true,
			})
		}()

		// Initialize.
		mcptest.MustInitializeClient(t, stdioClient)

		// Call tool success.
		mcptest.MustCallServerTool(t, stdioClient)

		// Let's kill the server, CallTool should fail.
		serverStdioSource.Load().(io.ReadWriteCloser).Close()
		cancelServer()
		synctest.Wait()
		_, err := mcptest.CallServerTool(ctx, stdioClient)
		require.ErrorContains(t, err, "on closed pipe")

		// Let it try again with a successful reconnect.
		cancelServer = prepServerWithVersion("1.0.0")
		mcptest.MustCallServerTool(t, stdioClient)

		// Let's kill the server again, and prepare a different version.
		serverStdioSource.Load().(io.ReadWriteCloser).Close()
		cancelServer()
		synctest.Wait()
		cancelServer = prepServerWithVersion("2.0.0")
		_, err = mcptest.CallServerTool(ctx, stdioClient)
		require.ErrorContains(t, err, "server info has changed")

		// Cleanup.
		clientStdioSource.Close()
		cancelServer()
		synctest.Wait()
		require.NoError(t, <-proxyError)
	})
}

func TestProxyStdioConn_http(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		app := newAppFromURI(t, "some-mcp", "mcp+http://127.0.0.1:8888/mcp")

		// Remote MCP server.
		mcpServer := mcpserver.NewStreamableHTTPServer(mcptest.NewServer())
		listener := listenerutils.NewInMemoryListener()
		var receivedSessionEnd atomic.Bool
		httpServer := http.Server{
			Handler: http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodDelete {
					receivedSessionEnd.Store(true)
				}
				mcpServer.ServeHTTP(rw, req)
			}),
		}
		t.Cleanup(func() { httpServer.Close() })
		go httpServer.Serve(listener)

		// Start proxy.
		clientStdioSource, clientStdioDest := mustMakeConnPair(t)
		proxyError := make(chan error, 1)
		go func() {
			proxyError <- ProxyStdioConn(ctx, ProxyStdioConnConfig{
				ClientStdio: clientStdioDest,
				GetApp: func(ctx context.Context) (types.Application, error) {
					return app, nil
				},
				DialServer: func(ctx context.Context) (net.Conn, error) {
					return listener.DialContext(ctx, "tcp", "")
				},
				AutoReconnect: true,
			})
		}()

		// Local stdio client.
		stdioClient := mcptest.NewStdioClientFromConn(t, clientStdioSource)
		mcptest.MustInitializeClient(t, stdioClient)
		mcptest.MustCallServerTool(t, stdioClient)

		// Shut down.
		stdioClient.Close()
		synctest.Wait()
		require.NoError(t, <-proxyError)

		// Make sure the transport has sent out "session end" message before
		// ProxyStdioConn returns.
		assert.True(t, receivedSessionEnd.Load())
	})
}

func TestProxyStdioConn_autoReconnectDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		app := newAppFromURI(t, "some-mcp", "mcp+stdio://")

		var mcpServerConnCount atomic.Uint32
		var mcpServerConn atomic.Value
		listenCtx, cancelListen := context.WithCancel(ctx)
		listener := listenerutils.NewInMemoryListener()
		t.Cleanup(func() { listener.Close() })

		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				mcpServerConnCount.Add(1)
				mcpServerConn.Store(conn)

				// Note that "Listen" creates a background go-routine to handle
				// notifications that keeps running until ctx is canceled. Thus,
				// cancelListen must be called before synctest.Wait.
				go mcpserver.NewStdioServer(mcptest.NewServer()).Listen(listenCtx, conn, conn)
			}
		}()

		// Start proxy.
		clientStdioSource, clientStdioDest := mustMakeConnPair(t)
		proxyError := make(chan error, 1)
		go func() {
			proxyError <- ProxyStdioConn(ctx, ProxyStdioConnConfig{
				ClientStdio: clientStdioDest,
				GetApp: func(ctx context.Context) (types.Application, error) {
					return app, nil
				},
				DialServer: func(ctx context.Context) (net.Conn, error) {
					return listener.DialContext(ctx, "tcp", "")
				},
				AutoReconnect: false,
			})
		}()

		// Local stdio client.
		stdioClient := mcptest.NewStdioClientFromConn(t, clientStdioSource)
		mcptest.MustInitializeClient(t, stdioClient)
		mcptest.MustCallServerTool(t, stdioClient)

		// Let's kill the server conn.
		connCloser, ok := mcpServerConn.Load().(io.Closer)
		require.True(t, ok)
		require.NoError(t, connCloser.Close())

		// Wait for ProxyStdioConn.
		cancelListen()
		synctest.Wait()
		require.NoError(t, <-proxyError)

		// New request should fail and no retry is performed.
		_, err := mcptest.CallServerTool(ctx, stdioClient)
		require.ErrorContains(t, err, "transport closed")
		require.Equal(t, uint32(1), mcpServerConnCount.Load())
	})
}

func mustMakeConnPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	source, dest := net.Pipe()
	t.Cleanup(func() {
		source.Close()
		dest.Close()
	})
	return source, dest
}

func newAppFromURI(t *testing.T, name, uri string) types.Application {
	t.Helper()
	spec := types.AppSpecV3{
		URI: uri,
	}
	if types.GetMCPServerTransportType(uri) == types.MCPTransportStdio {
		spec.MCP = &types.MCP{
			Command:       "test",
			RunAsHostUser: "test",
		}
	}
	app, err := types.NewAppV3(types.Metadata{Name: name}, spec)
	require.NoError(t, err)
	return app
}

type serverGeneration struct {
	handler  *mcpserver.StreamableHTTPServer
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	sessions map[string]struct{}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type restartableMCPHTTPServer struct {
	baseCtx               context.Context
	allowGet              bool
	restartAfterFirstInit atomic.Bool
	current               atomic.Pointer[serverGeneration]
	get404Count           atomic.Uint32
	getNoSessionCount     atomic.Uint32
	post404Count          atomic.Uint32

	mu                 sync.Mutex
	get404Signal       chan struct{}
	sessionIDs         []string
	initReqCount       int
	initNotifBySession map[string]int
}

func newRestartableMCPHTTPServer(t *testing.T, baseCtx context.Context, allowGet bool) *restartableMCPHTTPServer {
	t.Helper()
	s := &restartableMCPHTTPServer{
		baseCtx:            baseCtx,
		allowGet:           allowGet,
		get404Signal:       make(chan struct{}),
		initNotifBySession: make(map[string]int),
	}
	t.Cleanup(func() {
		if cur := s.current.Load(); cur != nil {
			cur.cancel()
		}
	})
	s.restart("1.0.0")
	return s
}

func (s *restartableMCPHTTPServer) restart(version string) {
	genCtx, cancel := context.WithCancel(s.baseCtx)
	next := &serverGeneration{
		handler: mcpserver.NewStreamableHTTPServer(
			mcptest.NewServerWithVersion(version),
			mcpserver.WithStateful(true),
		),
		ctx:      genCtx,
		cancel:   cancel,
		sessions: make(map[string]struct{}),
	}
	prev := s.current.Swap(next)
	if prev != nil {
		prev.cancel()
	}
}

func (s *restartableMCPHTTPServer) resetGet404Signal() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get404Signal = make(chan struct{})
	return s.get404Signal
}

func (s *restartableMCPHTTPServer) recordedSessionIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sessionIDs)
}

func (s *restartableMCPHTTPServer) recordedInitCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initReqCount
}

func (s *restartableMCPHTTPServer) recordedInitNotifCount(sessionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initNotifBySession[sessionID]
}

func (s *restartableMCPHTTPServer) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodGet && !s.allowGet {
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	gen := s.current.Load()
	reqCtx, cancelReq := context.WithCancel(req.Context())
	defer cancelReq()
	stopWatch := context.AfterFunc(gen.ctx, cancelReq)
	defer stopWatch()

	sessionHdr := req.Header.Get(mcpclienttransport.HeaderKeySessionID)
	isInit := false
	isInitNotif := false
	if req.Method == http.MethodPost {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		if strings.Contains(string(body), `"method":"initialize"`) {
			isInit = true
		} else if strings.Contains(string(body), `"method":"notifications/initialized"`) {
			isInitNotif = true
		}
	}

	if isInit {
		s.mu.Lock()
		s.initReqCount++
		s.mu.Unlock()
	} else {
		if sessionHdr == "" {
			if req.Method == http.MethodGet {
				s.getNoSessionCount.Add(1)
			}
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Bad Request: Missing session ID"}}`))
			return
		}
		gen.mu.Lock()
		_, validSession := gen.sessions[sessionHdr]
		gen.mu.Unlock()
		if !validSession {
			http.Error(rw, "Session not found", http.StatusNotFound)
			switch req.Method {
			case http.MethodGet:
				s.get404Count.Add(1)
				s.mu.Lock()
				select {
				case <-s.get404Signal:
				default:
					close(s.get404Signal)
				}
				s.mu.Unlock()
			case http.MethodPost:
				s.post404Count.Add(1)
			}
			return
		}
		if isInitNotif {
			s.mu.Lock()
			s.initNotifBySession[sessionHdr]++
			s.mu.Unlock()
		}
	}

	rec := &statusRecorder{ResponseWriter: rw, status: http.StatusOK}
	gen.handler.ServeHTTP(rec, req.WithContext(reqCtx))

	if sid := rec.Header().Get(mcpclienttransport.HeaderKeySessionID); sid != "" {
		gen.mu.Lock()
		gen.sessions[sid] = struct{}{}
		gen.mu.Unlock()
		s.mu.Lock()
		if !slices.Contains(s.sessionIDs, sid) {
			s.sessionIDs = append(s.sessionIDs, sid)
		}
		s.mu.Unlock()
	}
	if isInit && s.restartAfterFirstInit.CompareAndSwap(true, false) {
		s.restart("1.0.0")
	}
}

func TestProxyStdioConn_httpSessionTerminated(t *testing.T) {
	t.Run("GET receives 404 on restarted server and triggers re-initialize", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			app := newAppFromURI(t, "some-mcp", "mcp+http://127.0.0.1:8888/mcp")

			mcpSrv := newRestartableMCPHTTPServer(t, ctx, true)
			listener := listenerutils.NewInMemoryListener()
			httpServer := http.Server{Handler: mcpSrv}
			t.Cleanup(func() { httpServer.Close() })
			go httpServer.Serve(listener)

			clientStdioSource, clientStdioDest := mustMakeConnPair(t)
			proxyError := make(chan error, 1)
			go func() {
				proxyError <- ProxyStdioConn(ctx, ProxyStdioConnConfig{
					ClientStdio: clientStdioDest,
					GetApp: func(context.Context) (types.Application, error) {
						return app, nil
					},
					DialServer: func(context.Context) (net.Conn, error) {
						return listener.DialContext(ctx, "tcp", "")
					},
					AutoReconnect: true,
				})
			}()

			stdioClient := mcptest.NewStdioClientFromConn(t, clientStdioSource)
			mcptest.MustInitializeClient(t, stdioClient)
			mcptest.MustCallServerTool(t, stdioClient)
			synctest.Wait()
			require.Len(t, mcpSrv.recordedSessionIDs(), 1)

			// Simulate stateful MCP server restart.
			get404Ch := mcpSrv.resetGet404Signal()
			mcpSrv.restart("1.0.0")
			<-get404Ch
			synctest.Wait()

			// The client must not enter an infinite sessionless GET retry loop.
			require.Zero(t, mcpSrv.getNoSessionCount.Load())

			// Subsequent tool calls transparently re-initialize a new session.
			callCtx, cancelCall := context.WithTimeout(ctx, 2*time.Second)
			defer cancelCall()
			res, err := mcptest.CallServerTool(callCtx, stdioClient)
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Len(t, mcpSrv.recordedSessionIDs(), 2)
			require.Equal(t, 2, mcpSrv.recordedInitCount())

			stdioClient.Close()
			synctest.Wait()
			require.NoError(t, <-proxyError)
		})
	})

	t.Run("POST receives 404 when GET returns 405 and transparently re-initializes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			app := newAppFromURI(t, "some-mcp", "mcp+http://127.0.0.1:8888/mcp")

			mcpSrv := newRestartableMCPHTTPServer(t, ctx, false)
			listener := listenerutils.NewInMemoryListener()
			httpServer := http.Server{Handler: mcpSrv}
			t.Cleanup(func() { httpServer.Close() })
			go httpServer.Serve(listener)

			clientStdioSource, clientStdioDest := mustMakeConnPair(t)
			proxyError := make(chan error, 1)
			go func() {
				proxyError <- ProxyStdioConn(ctx, ProxyStdioConnConfig{
					ClientStdio: clientStdioDest,
					GetApp: func(context.Context) (types.Application, error) {
						return app, nil
					},
					DialServer: func(context.Context) (net.Conn, error) {
						return listener.DialContext(ctx, "tcp", "")
					},
					AutoReconnect: true,
				})
			}()

			stdioClient := mcptest.NewStdioClientFromConn(t, clientStdioSource)
			mcptest.MustInitializeClient(t, stdioClient)
			mcptest.MustCallServerTool(t, stdioClient)
			synctest.Wait()
			require.Len(t, mcpSrv.recordedSessionIDs(), 1)

			// Restart stateful MCP server; next POST hits 404 first.
			mcpSrv.restart("1.0.0")

			callCtx, cancelCall := context.WithTimeout(ctx, 2*time.Second)
			defer cancelCall()
			res, err := mcptest.CallServerTool(callCtx, stdioClient)
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Equal(t, uint32(1), mcpSrv.post404Count.Load())
			require.Len(t, mcpSrv.recordedSessionIDs(), 2)
			require.Equal(t, 2, mcpSrv.recordedInitCount())

			stdioClient.Close()
			synctest.Wait()
			require.NoError(t, <-proxyError)
		})
	})

	t.Run("server info changed after session termination returns error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			app := newAppFromURI(t, "some-mcp", "mcp+http://127.0.0.1:8888/mcp")

			mcpSrv := newRestartableMCPHTTPServer(t, ctx, false)
			listener := listenerutils.NewInMemoryListener()
			httpServer := http.Server{Handler: mcpSrv}
			t.Cleanup(func() { httpServer.Close() })
			go httpServer.Serve(listener)

			clientStdioSource, clientStdioDest := mustMakeConnPair(t)
			proxyError := make(chan error, 1)
			go func() {
				proxyError <- ProxyStdioConn(ctx, ProxyStdioConnConfig{
					ClientStdio: clientStdioDest,
					GetApp: func(context.Context) (types.Application, error) {
						return app, nil
					},
					DialServer: func(context.Context) (net.Conn, error) {
						return listener.DialContext(ctx, "tcp", "")
					},
					AutoReconnect: true,
				})
			}()

			stdioClient := mcptest.NewStdioClientFromConn(t, clientStdioSource)
			mcptest.MustInitializeClient(t, stdioClient)
			mcptest.MustCallServerTool(t, stdioClient)
			synctest.Wait()

			mcpSrv.restart("2.0.0")

			callCtx, cancelCall := context.WithTimeout(ctx, 2*time.Second)
			defer cancelCall()
			_, err := mcptest.CallServerTool(callCtx, stdioClient)
			require.ErrorContains(t, err, "server info has changed")

			stdioClient.Close()
			synctest.Wait()
			require.NoError(t, <-proxyError)
		})
	})

	t.Run("autoReconnect disabled exits on 404", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			app := newAppFromURI(t, "some-mcp", "mcp+http://127.0.0.1:8888/mcp")

			mcpSrv := newRestartableMCPHTTPServer(t, ctx, true)
			listener := listenerutils.NewInMemoryListener()
			httpServer := http.Server{Handler: mcpSrv}
			t.Cleanup(func() { httpServer.Close() })
			go httpServer.Serve(listener)

			clientStdioSource, clientStdioDest := mustMakeConnPair(t)
			proxyError := make(chan error, 1)
			go func() {
				proxyError <- ProxyStdioConn(ctx, ProxyStdioConnConfig{
					ClientStdio: clientStdioDest,
					GetApp: func(context.Context) (types.Application, error) {
						return app, nil
					},
					DialServer: func(context.Context) (net.Conn, error) {
						return listener.DialContext(ctx, "tcp", "")
					},
					AutoReconnect: false,
				})
			}()

			stdioClient := mcptest.NewStdioClientFromConn(t, clientStdioSource)
			mcptest.MustInitializeClient(t, stdioClient)
			mcptest.MustCallServerTool(t, stdioClient)
			synctest.Wait()

			get404Ch := mcpSrv.resetGet404Signal()
			mcpSrv.restart("1.0.0")
			<-get404Ch
			synctest.Wait()

			require.NoError(t, <-proxyError)
			require.Equal(t, 1, mcpSrv.recordedInitCount())

			_, err := mcptest.CallServerTool(ctx, stdioClient)
			require.ErrorContains(t, err, "transport closed")
		})
	})

	t.Run("initialized notification 404 is not resent after replay", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			app := newAppFromURI(t, "some-mcp", "mcp+http://127.0.0.1:8888/mcp")

			mcpSrv := newRestartableMCPHTTPServer(t, ctx, false)
			mcpSrv.restartAfterFirstInit.Store(true)
			listener := listenerutils.NewInMemoryListener()
			httpServer := http.Server{Handler: mcpSrv}
			t.Cleanup(func() { httpServer.Close() })
			go httpServer.Serve(listener)

			clientStdioSource, clientStdioDest := mustMakeConnPair(t)
			proxyError := make(chan error, 1)
			go func() {
				proxyError <- ProxyStdioConn(ctx, ProxyStdioConnConfig{
					ClientStdio: clientStdioDest,
					GetApp: func(context.Context) (types.Application, error) {
						return app, nil
					},
					DialServer: func(context.Context) (net.Conn, error) {
						return listener.DialContext(ctx, "tcp", "")
					},
					AutoReconnect: true,
				})
			}()

			stdioClient := mcptest.NewStdioClientFromConn(t, clientStdioSource)
			mcptest.MustInitializeClient(t, stdioClient)
			mcptest.MustCallServerTool(t, stdioClient)
			synctest.Wait()

			require.Equal(t, uint32(1), mcpSrv.post404Count.Load())
			sessionIDs := mcpSrv.recordedSessionIDs()
			require.Len(t, sessionIDs, 2)
			require.Equal(t, 2, mcpSrv.recordedInitCount())
			require.Equal(t, 0, mcpSrv.recordedInitNotifCount(sessionIDs[0]))
			require.Equal(t, 1, mcpSrv.recordedInitNotifCount(sessionIDs[1]))

			stdioClient.Close()
			synctest.Wait()
			require.NoError(t, <-proxyError)
		})
	})
}

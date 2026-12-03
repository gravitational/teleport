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
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"

	"github.com/gravitational/trace"
	mcpclienttransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/gravitational/teleport"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/lib/utils"
)

// ServerMessageProcessor defines an interface that process JSON RPC responses
// and notifications.
type ServerMessageProcessor interface {
	// ProcessResponse process a response and returns the message for client.
	ProcessResponse(context.Context, *JSONRPCResponse) mcp.JSONRPCMessage
	// ProcessNotification process a notification and returns the message for client.
	ProcessNotification(context.Context, *JSONRPCNotification) mcp.JSONRPCMessage
}

// ReplaceHTTPResponse handles replacing the MCP server response for the
// streamable HTTP transport.
//
// https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#streamable-http
func ReplaceHTTPResponse(ctx context.Context, resp *http.Response, processor ServerMessageProcessor) error {
	// Nothing to replace.
	if resp.StatusCode != http.StatusOK || resp.ContentLength == 0 {
		return nil
	}

	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return trace.Wrap(err)
	}
	switch mediaType {
	case "application/json":
		// Single response.
		respBody, err := utils.ReadAtMost(resp.Body, teleport.MaxHTTPRequestSize)
		if err != nil {
			return trace.Wrap(err)
		}
		respFromServer, err := unmarshalResponse(string(respBody))
		if err != nil {
			return trace.Wrap(err)
		}
		respToClient := processor.ProcessResponse(ctx, respFromServer)
		respToClientAsBody, err := json.Marshal(respToClient)
		if err != nil {
			return trace.Wrap(err)
		}
		resp.Body = io.NopCloser(bytes.NewReader(respToClientAsBody))

		// Make sure content length in both the response field and the header
		// are updated.
		resp.ContentLength = int64(len(respToClientAsBody))
		resp.Header.Set("Content-Length", strconv.FormatInt(int64(len(respToClientAsBody)), 10))
		return nil

	case "text/event-stream":
		// Multiple messages (response or notification) can be sent through SSE.
		// Instead of reading all messages then replacing them, here we replace
		// the body with a reader that process the event one a time.
		resp.Body = &httpSSEResponseReplacer{
			ctx:               ctx,
			SSEResponseReader: NewSSEResponseReader(resp.Body),
			processor:         processor,
		}

		// Content-Length should be -1 from server for streams. Force to -1 again just to
		// be sure.
		resp.ContentLength = -1
		resp.Header.Del("Content-Length")
		return nil
	default:
		return trace.BadParameter("unsupported response type %s", mediaType)
	}
}

type httpSSEResponseReplacer struct {
	*SSEResponseReader
	ctx       context.Context
	processor ServerMessageProcessor
	buf       []byte
}

func (r *httpSSEResponseReplacer) Read(p []byte) (int, error) {
	if len(r.buf) != 0 {
		n := copy(p, r.buf)
		r.buf = r.buf[n:]
		return n, nil
	}

	var msg string
	for {
		var err error
		msg, err = r.ReadMessage(r.ctx)
		if err != nil {
			switch {
			// Note that the underlying connection may be canceled by connection
			// monitoring.
			case utils.IsOKNetworkError(err) || errors.Is(err, context.Canceled):
				return 0, io.EOF
			case errors.Is(err, errSSEEventNoData):
				slog.DebugContext(r.ctx, "empty data event received, ignoring it", "error", err)
				continue
			case isReaderParseError(err):
				slog.WarnContext(r.ctx, "non-MCP event received, this can indicate a protocol that is currently not supported by Teleport or a malfunction on the MCP server", "error", err)
				continue
			default:
				return 0, trace.Wrap(err)
			}
		}
		break
	}

	var base BaseJSONRPCMessage
	if err := json.Unmarshal([]byte(msg), &base); err != nil {
		return 0, trace.Wrap(err)
	}

	var respToClient mcp.JSONRPCMessage
	switch {
	case base.IsResponse():
		respToClient = r.processor.ProcessResponse(r.ctx, base.MakeResponse())
	case base.IsNotification():
		respToClient = r.processor.ProcessNotification(r.ctx, base.MakeNotification())
	default:
		return 0, trace.BadParameter("message is not a response or a notification")
	}

	respToSendAsBody, err := json.Marshal(respToClient)
	if err != nil {
		return 0, trace.Wrap(err)
	}

	// Convert to SSE.
	e := Event{
		Name: sseEventMessage,
		Data: respToSendAsBody,
	}
	var buf bytes.Buffer
	if _, err := writeEvent(&buf, e); err != nil {
		return 0, trace.Wrap(err)
	}
	r.buf = buf.Bytes()
	return r.Read(p)
}

// HTTPReaderWriter implements MessageWriter and TransportReader for
// streamable HTTP transport.
type HTTPReaderWriter struct {
	targetClient   *mcpclienttransport.StreamableHTTP
	messagesToRead chan string
	transportCtx   context.Context
	cancel         context.CancelFunc
}

// NewHTTPReaderWriter creates a new HTTPReaderWriter that implements
// MessageWriter and TransportReader that connects to provided serverURL in
// streamable HTTP transport.
func NewHTTPReaderWriter(
	ctx context.Context,
	serverURL string,
	opts ...mcpclienttransport.StreamableHTTPCOption,
) (*HTTPReaderWriter, error) {
	transportCtx, cancel := context.WithCancel(ctx)
	// Use a real client transport from mcp-go to avoid writing custom logic.
	targetClient, err := mcpclienttransport.NewStreamableHTTP(serverURL, opts...)
	if err != nil {
		cancel()
		return nil, trace.Wrap(err)
	}

	h := &HTTPReaderWriter{
		targetClient: targetClient,
		// Normally only one message at a time. Use a small buffer just in case.
		messagesToRead: make(chan string, 10),
		transportCtx:   transportCtx,
		cancel:         cancel,
	}

	// Notification will only be received if mcpclienttransport.WithContinuousListening
	// is set and the listen (GET) request is successful.
	h.targetClient.SetNotificationHandler(func(notification mcp.JSONRPCNotification) {
		if err := h.sendMessageToRead(notification); err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			// Error should never happen. Log a warning just in case.
			slog.WarnContext(transportCtx, "failed to marshal msg", "error", err)
		}
	})
	if err := h.targetClient.Start(transportCtx); err != nil {
		cancel()
		return nil, trace.Wrap(err)
	}
	return h, nil
}

func (h *HTTPReaderWriter) sendMessageToRead(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return trace.Wrap(err)
	}
	select {
	case h.messagesToRead <- string(data):
		return nil
	case <-h.transportCtx.Done():
		return io.EOF
	}
}

// WriteMessage sends out a HTTP request to target. WriteMessage implements
// MessageWriter.
func (h *HTTPReaderWriter) WriteMessage(ctx context.Context, msg mcp.JSONRPCMessage) error {
	switch v := msg.(type) {
	case *JSONRPCRequest:
		resp, err := h.targetClient.SendRequest(ctx, mcpclienttransport.JSONRPCRequest{
			JSONRPC: v.JSONRPC,
			ID:      v.ID,
			Method:  v.Method,
			Params:  v.Params,
		})
		if err != nil {
			return trace.Wrap(err)
		}
		if resp.ID.IsNil() {
			if resp.Error == nil {
				return trace.BadParameter("received response without id for request %s", v.ID.String())
			}
			// A server error response with `"id": null` (e.g. HTTP 400 on
			// missing session ID) would otherwise be treated as a notification
			// by MessageReader and leave the pending request hanging.
			resp.ID = v.ID
		}
		return trace.Wrap(h.sendMessageToRead(resp))

	case *JSONRPCNotification:
		return trace.Wrap(h.targetClient.SendNotification(ctx, mcp.JSONRPCNotification{
			JSONRPC: v.JSONRPC,
			Notification: mcp.Notification{
				Method: v.Method,
				Params: mcp.NotificationParams{
					AdditionalFields: v.Params,
				},
			},
		}))

	default:
		return trace.BadParameter("unrecognized message type: %T", msg)
	}
}

// Type implements TransportReader.
func (h *HTTPReaderWriter) Type() string {
	return types.MCPTransportHTTP
}

// ReadMessage returns responses and notifications received from the target.
// ReadMessage implements TransportReader.
func (h *HTTPReaderWriter) ReadMessage(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", io.EOF
	case <-h.transportCtx.Done():
		return "", io.EOF
	case msg := <-h.messagesToRead:
		return msg, nil
	}
}

// Close implements TransportReader.
func (h *HTTPReaderWriter) Close() error {
	h.cancel()
	return trace.Wrap(h.targetClient.Close())
}

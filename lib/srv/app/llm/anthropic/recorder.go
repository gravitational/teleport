// Teleport
// Copyright (C) 2026 Gravitational, Inc.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package anthropic

import (
	"context"
	"io"
	"log/slog"
	"net/http"

	"github.com/gravitational/trace"

	"github.com/gravitational/teleport/lib/httplib/sse"
	llmquota "github.com/gravitational/teleport/lib/llm/quota"
	llmerrors "github.com/gravitational/teleport/lib/srv/app/llm/errors"
	llmrecorder "github.com/gravitational/teleport/lib/srv/app/llm/recorder"
	"github.com/gravitational/teleport/lib/utils"
)

// NewResponseRecorder creates a new Anthropic response recorder.
func NewResponseRecorder(log *slog.Logger, w http.ResponseWriter) (*llmrecorder.ResponseRecorder, error) {
	return llmrecorder.NewResponseRecorder(log, w, Endpoint{})
}

// Endpoint implements [llmrecorder.Endpoint] for the Anthropic messages API.
type Endpoint struct{}

// ParseError implements [llmrecorder.Endpoint]. The Anthropic API presents
// errors in the body, so the status code is ignored.
func (Endpoint) ParseError(_ int, body []byte) (*llmerrors.ProviderError, error) {
	return parseProviderError(body)
}

// MarshalError implements [llmrecorder.Endpoint].
func (Endpoint) MarshalError(err error) []byte {
	return marshalError(newErrorMessage(err))
}

// ParseUsage implements [llmrecorder.Endpoint].
func (Endpoint) ParseUsage(body []byte) (*llmquota.Usage, error) {
	var result messagesAPIResult
	if err := utils.FastUnmarshal(body, &result); err != nil {
		return nil, trace.Wrap(err)
	}
	return &llmquota.Usage{
		InputTokens:  uint(result.Usage.InputTokens),
		OutputTokens: uint(result.Usage.OutputTokens),
	}, nil
}

// ProcessSSE implements [llmrecorder.Endpoint].
func (Endpoint) ProcessSSE(ctx context.Context, log *slog.Logger, r io.ReadCloser, w io.Writer) (*llmquota.Usage, error) {
	return processSSEEvents(ctx, log, r, w)
}

// processSSEEvents processes Messages API streaming (SSE) events.
//
// A successful response needs to:
//   - Have sent one `message_start` event.
//   - At least one `message_delta` event.
//   - Final event must be `message_stop`.
func processSSEEvents(ctx context.Context, log *slog.Logger, r io.ReadCloser, w io.Writer) (*llmquota.Usage, error) {
	defer r.Close()

	var (
		inputTokens  *int
		outputTokens *int
		done         bool
	)
	for event, err := range sse.ReadEvents(r) {
		if err != nil {
			return nil, trace.Wrap(err)
		}

		switch event.Event {
		case "error":
			apiErr, parseErr := parseProviderError(event.Data)
			if parseErr == nil {
				if _, err := sse.WriteEvent(w, sse.Event{Event: "error", Data: marshalError(newErrorMessage(apiErr))}); err != nil {
					// Preserve the provider error for recorder Err(). A failed
					// downstream write here often means the client canceled or
					// timed out after the provider had already rejected the
					// request.
					log.ErrorContext(ctx, "failed to write error event", "error", err)
				}
				return nil, apiErr
			}
			log.ErrorContext(ctx, "failed to parse error event", "error", parseErr)
			if _, err := sse.WriteEvent(w, sse.Event{Event: "error", Data: marshalError(newErrorMessage(llmerrors.ErrBadResponse))}); err != nil {
				// Preserve the provider response for recorder Err().
				// Downstream delivery failure is a secondary transport
				// condition here.
				log.ErrorContext(ctx, "failed to write error event", "error", err)
			}
			return nil, llmerrors.ErrBadResponse
		case "message_start":
			// This event will include the input tokens information.
			//
			// https://platform.claude.com/docs/en/api/messages/create#raw_message_start_event
			var d sseMessageStartEvent
			if err := utils.FastUnmarshal(event.Data, &d); err != nil {
				log.ErrorContext(ctx, "failed to parse message_start event", "error", err)
				continue
			}
			inputTokens = &d.Message.Usage.InputTokens
		case "message_delta":
			// This event includes the output tokens usage information.
			//
			// The API can send more than one event, and since it is cumulative,
			// we can overwrite the information extracted from previous event.
			//
			// https://platform.claude.com/docs/en/api/messages/create#raw_message_delta_event
			var d messagesAPIResult
			if err := utils.FastUnmarshal(event.Data, &d); err != nil {
				log.ErrorContext(ctx, "failed to parse message_delta event", "error", err)
				continue
			}
			outputTokens = &d.Usage.OutputTokens
		case "message_stop":
			// This event indicates the stream is done.
			//
			// https://platform.claude.com/docs/en/api/messages/create#raw_message_stream_event
			done = true
		}

		if _, err := sse.WriteEvent(w, event); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	if !done || inputTokens == nil || outputTokens == nil {
		log.WarnContext(
			ctx, "stream missing events",
			"missing_message_stop", !done,
			"missing_message_start", inputTokens == nil,
			"missing_message_delta", outputTokens == nil,
		)
		return nil, llmerrors.NewProviderError(llmerrors.ErrBadResponse, "provider sent invalid stream")
	}

	return &llmquota.Usage{
		InputTokens:  uint(*inputTokens),
		OutputTokens: uint(*outputTokens),
	}, nil
}

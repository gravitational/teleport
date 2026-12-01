/*
 * Teleport
 * Copyright (C) 2026  Gravitational, Inc.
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

package tracing

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/gravitational/trace"

	"github.com/gravitational/teleport/api/observability/tracing"
)

// CommandConfig configures tracing for a CLI command invocation.
type CommandConfig struct {
	// Service is the service name reported for all spans.
	Service string
	// Command is the name of the root span.
	Command string
	// ExporterURL is optional. If empty, spans wait for [Provider.SetClient].
	ExporterURL string
	// Parent is an optional propagated trace context.
	Parent tracing.PropagationContext
}

// StartCommand starts a sampled root span for a CLI command. The returned
// function records err on the span and flushes spans. On error, both returned
// values are no-ops and ctx is unchanged.
func StartCommand(ctx context.Context, cfg CommandConfig) (context.Context, *Provider, func(err error), error) {
	provider, err := NewTraceProvider(ctx, Config{
		Service:              cfg.Service,
		ExporterURL:          cfg.ExporterURL,
		SamplingRate:         1.0,
		WaitForDelayedClient: cfg.ExporterURL == "",
	})
	if err != nil {
		return ctx, NoopProvider(), func(error) {}, trace.Wrap(err)
	}

	// Extract after NewTraceProvider, which installs the global propagator.
	if len(cfg.Parent) > 0 {
		ctx = tracing.WithPropagationContext(ctx, cfg.Parent)
	}
	ctx, rootSpan := provider.Tracer(cfg.Service).Start(ctx, cfg.Command)
	finish := func(err error) {
		tracing.EndSpan(rootSpan, err)

		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := provider.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			slog.DebugContext(shutdownCtx, "Failed to shut down trace provider", "error", err)
		}
	}

	return ctx, provider, finish, nil
}

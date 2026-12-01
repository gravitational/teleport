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

package common

import (
	"context"
	"log/slog"
	"time"

	"github.com/gravitational/teleport"
	apitracing "github.com/gravitational/teleport/api/observability/tracing"
	"github.com/gravitational/teleport/lib/observability/tracing"
	"github.com/gravitational/teleport/lib/service/servicecfg"
	commonclient "github.com/gravitational/teleport/tool/tctl/common/client"
	tctlcfg "github.com/gravitational/teleport/tool/tctl/common/config"
)

const forwardTimeout = 5 * time.Second

// initializeTracing sets up --trace. Call the returned function with the
// command's error before exit.
func initializeTracing(ctx context.Context, ccf tctlcfg.GlobalCLIFlags, cfg *servicecfg.Config, command string) (context.Context, func(err error)) {
	ctx, provider, finish, err := tracing.StartCommand(ctx, tracing.CommandConfig{
		Service:     teleport.ComponentTCTL,
		Command:     command,
		ExporterURL: ccf.TraceExporter,
	})
	if err != nil {
		slog.WarnContext(ctx, "Failed to set up tracing, spans will not be exported",
			"error", err,
			"exporter", ccf.TraceExporter,
		)
		return ctx, finish
	}

	return ctx, func(err error) {
		if ccf.TraceExporter == "" {
			dialCtx, cancel := context.WithTimeout(ctx, forwardTimeout)
			defer cancel()
			forwardSpans(dialCtx, ctx, ccf, cfg, provider)
		}
		slog.DebugContext(ctx, "Exporting trace")
		finish(err)
	}
}

func forwardSpans(dialCtx, ctx context.Context, ccf tctlcfg.GlobalCLIFlags, cfg *servicecfg.Config, provider *tracing.Provider) {
	clt, _, err := commonclient.GetInitFunc(ccf, cfg)(dialCtx)
	if err != nil {
		slog.WarnContext(ctx, "Failed to connect to the Auth Service to forward spans, spans will not be exported", "error", err)
		return
	}
	if err := provider.SetClient(ctx, apitracing.NewClient(clt.GetConnection())); err != nil {
		slog.WarnContext(ctx, "Failed to set up span forwarding to the Auth Service, spans will not be exported", "error", err)
	}
}

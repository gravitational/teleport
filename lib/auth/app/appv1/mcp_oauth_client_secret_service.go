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

package appv1

import (
	"context"
	"log/slog"
	"slices"

	"github.com/gravitational/trace"

	"github.com/gravitational/teleport"
	appv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/app/v1"
	"github.com/gravitational/teleport/api/types"
	apievents "github.com/gravitational/teleport/api/types/events"
	"github.com/gravitational/teleport/lib/authz"
	"github.com/gravitational/teleport/lib/events"
	"github.com/gravitational/teleport/lib/itertools/stream"
	"github.com/gravitational/teleport/lib/scopes"
	scopedaccess "github.com/gravitational/teleport/lib/scopes/access"
	"github.com/gravitational/teleport/lib/services"
	"github.com/gravitational/teleport/lib/services/local/generic"
)

// MCPOAuthClientSecretServiceConfig holds creation parameters for
// [MCPOAuthClientSecretService].
type MCPOAuthClientSecretServiceConfig struct {
	// ScopedAuthorizer used by the service.
	ScopedAuthorizer authz.ScopedAuthorizer
	// ScopesFeatures dictates whether secrets can be written to a scope.
	ScopesFeatures scopes.Features
	// Backend stores the secrets. There is no cache for this resource, so reads
	// go straight to the backend.
	Backend services.MCPOAuthClientSecrets
	// Emitter emits audit events for writes.
	Emitter apievents.Emitter
}

// MCPOAuthClientSecretService implements the
// teleport.app.v1.MCPOAuthClientSecretService gRPC API. Secret values are
// stripped from every response.
type MCPOAuthClientSecretService struct {
	appv1.UnimplementedMCPOAuthClientSecretServiceServer

	authorizer     authz.ScopedAuthorizer
	scopesFeatures scopes.Features
	backend        services.MCPOAuthClientSecrets
	emitter        apievents.Emitter
	logger         *slog.Logger
}

// NewMCPOAuthClientSecretService creates a new [MCPOAuthClientSecretService].
func NewMCPOAuthClientSecretService(cfg MCPOAuthClientSecretServiceConfig) (*MCPOAuthClientSecretService, error) {
	if cfg.ScopedAuthorizer == nil {
		return nil, trace.BadParameter("scoped authorizer is required for MCP OAuth client secret service")
	}
	if cfg.Backend == nil {
		return nil, trace.BadParameter("backend is required for MCP OAuth client secret service")
	}
	if cfg.Emitter == nil {
		return nil, trace.BadParameter("emitter is required for MCP OAuth client secret service")
	}
	return &MCPOAuthClientSecretService{
		authorizer:     cfg.ScopedAuthorizer,
		scopesFeatures: cfg.ScopesFeatures,
		backend:        cfg.Backend,
		emitter:        cfg.Emitter,
		logger:         slog.With(teleport.ComponentKey, "app.mcp_oauth_client_secret.service"),
	}, nil
}

// CreateMCPOAuthClientSecret creates a new MCPOAuthClientSecret.
func (s *MCPOAuthClientSecretService) CreateMCPOAuthClientSecret(ctx context.Context, req *appv1.CreateMCPOAuthClientSecretRequest) (*appv1.CreateMCPOAuthClientSecretResponse, error) {
	if err := s.authorizeWrite(ctx, req.GetSecret().GetScope(), scopedaccess.Create); err != nil {
		return nil, trace.Wrap(err)
	}

	created, err := s.backend.CreateMCPOAuthClientSecret(ctx, req.GetSecret())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	s.emit(ctx, &apievents.MCPOAuthClientSecretCreate{
		Metadata:           apievents.Metadata{Type: events.MCPOAuthClientSecretCreateEvent, Code: events.MCPOAuthClientSecretCreateCode},
		ResourceMetadata:   apievents.ResourceMetadata{Name: created.GetMetadata().GetName(), Scope: created.GetScope()},
		UserMetadata:       authz.ClientUserMetadata(ctx),
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
		Status:             apievents.Status{Success: true},
	})
	return appv1.CreateMCPOAuthClientSecretResponse_builder{Secret: withoutClientSecret(created)}.Build(), nil
}

// GetMCPOAuthClientSecret returns the specified MCPOAuthClientSecret.
func (s *MCPOAuthClientSecretService) GetMCPOAuthClientSecret(ctx context.Context, req *appv1.GetMCPOAuthClientSecretRequest) (*appv1.GetMCPOAuthClientSecretResponse, error) {
	authCtx, verbs, err := s.authorizeRead(ctx, req.GetWithSecrets())
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// a missing secret and a denied one return the same error, so callers
	// cannot probe for secrets in other scopes
	secret, err := s.backend.GetMCPOAuthClientSecret(ctx, req)
	if err != nil {
		if trace.IsNotFound(err) {
			return nil, trace.NotFound("mcp_oauth_client_secret %q not found", req.GetName())
		}
		return nil, trace.Wrap(err)
	}
	if err := checkScopedAccess(ctx, authCtx, secret.GetScope(), verbs...); err != nil {
		if trace.IsAccessDenied(err) {
			return nil, trace.NotFound("mcp_oauth_client_secret %q not found", req.GetName())
		}
		return nil, trace.Wrap(err)
	}
	if !req.GetWithSecrets() {
		withoutClientSecret(secret)
	}
	return appv1.GetMCPOAuthClientSecretResponse_builder{Secret: secret}.Build(), nil
}

// ListMCPOAuthClientSecrets lists MCPOAuthClientSecret resources.
func (s *MCPOAuthClientSecretService) ListMCPOAuthClientSecrets(ctx context.Context, req *appv1.ListMCPOAuthClientSecretsRequest) (*appv1.ListMCPOAuthClientSecretsResponse, error) {
	authCtx, verbs, err := s.authorizeRead(ctx, req.GetWithSecrets(), scopedaccess.List)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	// list method scope filters must use identity-based defaults per RFD 0229i
	req.SetScopeFilter(authCtx.CheckerContext.ResolveScopeFilter(req.GetScopeFilter()))

	page, nextPageToken, err := generic.CollectPageAndCursor(
		stream.FilterMap(
			s.backend.RangeMCPOAuthClientSecrets(ctx, req),
			func(secret *appv1.MCPOAuthClientSecret) (*appv1.MCPOAuthClientSecret, bool) {
				if checkScopedAccess(ctx, authCtx, secret.GetScope(), verbs...) != nil {
					return nil, false
				}
				if !req.GetWithSecrets() {
					withoutClientSecret(secret)
				}
				return secret, true
			},
		),
		int(req.GetPageSize()),
		services.GetCursorForMCPOAuthClientSecret,
	)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return appv1.ListMCPOAuthClientSecretsResponse_builder{
		Secrets:       page,
		NextPageToken: nextPageToken,
	}.Build(), nil
}

// UpdateMCPOAuthClientSecret updates an existing MCPOAuthClientSecret.
func (s *MCPOAuthClientSecretService) UpdateMCPOAuthClientSecret(ctx context.Context, req *appv1.UpdateMCPOAuthClientSecretRequest) (*appv1.UpdateMCPOAuthClientSecretResponse, error) {
	if err := s.authorizeWrite(ctx, req.GetSecret().GetScope(), scopedaccess.Update); err != nil {
		return nil, trace.Wrap(err)
	}

	updated, err := s.backend.UpdateMCPOAuthClientSecret(ctx, req.GetSecret())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	s.emitUpdate(ctx, updated)
	return appv1.UpdateMCPOAuthClientSecretResponse_builder{Secret: withoutClientSecret(updated)}.Build(), nil
}

// UpsertMCPOAuthClientSecret creates or replaces an MCPOAuthClientSecret.
func (s *MCPOAuthClientSecretService) UpsertMCPOAuthClientSecret(ctx context.Context, req *appv1.UpsertMCPOAuthClientSecretRequest) (*appv1.UpsertMCPOAuthClientSecretResponse, error) {
	if err := s.authorizeWrite(ctx, req.GetSecret().GetScope(), scopedaccess.Create, scopedaccess.Update); err != nil {
		return nil, trace.Wrap(err)
	}

	upserted, err := s.backend.UpsertMCPOAuthClientSecret(ctx, req.GetSecret())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	s.emitUpdate(ctx, upserted)
	return appv1.UpsertMCPOAuthClientSecretResponse_builder{Secret: withoutClientSecret(upserted)}.Build(), nil
}

// DeleteMCPOAuthClientSecret deletes the specified MCPOAuthClientSecret.
func (s *MCPOAuthClientSecretService) DeleteMCPOAuthClientSecret(ctx context.Context, req *appv1.DeleteMCPOAuthClientSecretRequest) (*appv1.DeleteMCPOAuthClientSecretResponse, error) {
	if err := s.authorizeWrite(ctx, req.GetScope(), scopedaccess.Delete); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := s.backend.DeleteMCPOAuthClientSecret(ctx, req); err != nil {
		return nil, trace.Wrap(err)
	}
	s.emit(ctx, &apievents.MCPOAuthClientSecretDelete{
		Metadata:           apievents.Metadata{Type: events.MCPOAuthClientSecretDeleteEvent, Code: events.MCPOAuthClientSecretDeleteCode},
		ResourceMetadata:   apievents.ResourceMetadata{Name: req.GetName(), Scope: req.GetScope()},
		UserMetadata:       authz.ClientUserMetadata(ctx),
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
		Status:             apievents.Status{Success: true},
	})
	return &appv1.DeleteMCPOAuthClientSecretResponse{}, nil
}

func (s *MCPOAuthClientSecretService) emitUpdate(ctx context.Context, secret *appv1.MCPOAuthClientSecret) {
	s.emit(ctx, &apievents.MCPOAuthClientSecretUpdate{
		Metadata:           apievents.Metadata{Type: events.MCPOAuthClientSecretUpdateEvent, Code: events.MCPOAuthClientSecretUpdateCode},
		ResourceMetadata:   apievents.ResourceMetadata{Name: secret.GetMetadata().GetName(), Scope: secret.GetScope()},
		UserMetadata:       authz.ClientUserMetadata(ctx),
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
		Status:             apievents.Status{Success: true},
	})
}

// emit only logs a failure because the write it reports has already happened.
func (s *MCPOAuthClientSecretService) emit(ctx context.Context, event apievents.AuditEvent) {
	if err := s.emitter.EmitAuditEvent(ctx, event); err != nil {
		s.logger.WarnContext(ctx, "Failed to emit MCP OAuth client secret audit event", "event", event.GetType(), "error", err)
	}
}

// authorizeRead checks that the caller may read some secrets, and returns the
// verbs to check against each secret's scope.
func (s *MCPOAuthClientSecretService) authorizeRead(ctx context.Context, withSecrets bool, extraVerbs ...scopedaccess.Verb) (*authz.ScopedContext, []scopedaccess.Verb, error) {
	authCtx, err := s.authorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, nil, trace.Wrap(err)
	}
	readVerb := scopedaccess.Read
	if withSecrets {
		readVerb = scopedaccess.Secrets
	}
	verbs := append([]scopedaccess.Verb{readVerb}, extraVerbs...)
	ruleCtx := authCtx.RuleContext()
	if err := authCtx.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, types.KindMCPOAuthClientSecret, verbs...); err != nil {
		return nil, nil, trace.Wrap(err)
	}
	if withSecrets {
		if err := authorizeAdminAction(authCtx); err != nil {
			return nil, nil, trace.Wrap(err)
		}
	}
	return authCtx, verbs, nil
}

func (s *MCPOAuthClientSecretService) authorizeWrite(ctx context.Context, scope string, verbs ...scopedaccess.Verb) error {
	authCtx, err := s.authorizer.AuthorizeScoped(ctx)
	if err != nil {
		return trace.Wrap(err)
	}
	if err := checkScopedAccess(ctx, authCtx, scope, verbs...); err != nil {
		return trace.Wrap(err)
	}
	// deletes stay allowed so scoped secrets can be cleaned up after scopes are turned off
	if scope != "" && !slices.Contains(verbs, scopedaccess.Delete) {
		if err := s.scopesFeatures.AssertEnabled(); err != nil {
			return trace.Wrap(err)
		}
	}
	return trace.Wrap(authorizeAdminAction(authCtx))
}

func checkScopedAccess(ctx context.Context, authCtx *authz.ScopedContext, scope string, verbs ...scopedaccess.Verb) error {
	ruleCtx := authCtx.RuleContext()
	_, err := authCtx.CheckerContext.Decision(ctx, scope, func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, types.KindMCPOAuthClientSecret, verbs...)
	})
	return trace.Wrap(err)
}

// authorizeAdminAction requires admin MFA, which only unscoped identities can
// provide.
func authorizeAdminAction(authCtx *authz.ScopedContext) error {
	unscoped, ok := authCtx.UnscopedContext()
	if !ok {
		return trace.AccessDenied("cannot perform admin action on %s as scoped identity", types.KindMCPOAuthClientSecret)
	}
	return trace.Wrap(unscoped.AuthorizeAdminActionAllowReusedMFA())
}

func withoutClientSecret(secret *appv1.MCPOAuthClientSecret) *appv1.MCPOAuthClientSecret {
	if secret.GetSpec() != nil {
		secret.GetSpec().SetClientSecret("")
	}
	return secret
}

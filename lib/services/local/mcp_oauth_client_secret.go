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

package local

import (
	"context"
	"iter"

	"github.com/gravitational/trace"

	appv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/app/v1"
	"github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/lib/backend"
	"github.com/gravitational/teleport/lib/itertools/stream"
	libscopes "github.com/gravitational/teleport/lib/scopes"
	"github.com/gravitational/teleport/lib/services"
	"github.com/gravitational/teleport/lib/services/local/generic"
)

const mcpOAuthClientSecretPrefix = "mcp_oauth_client_secrets"

// MCPOAuthClientSecretService manages [appv1.MCPOAuthClientSecret] resources
// in the backend.
type MCPOAuthClientSecretService struct {
	svc *generic.ScopeAwareServiceWrapper[*appv1.MCPOAuthClientSecret]
}

// NewMCPOAuthClientSecretService creates a new MCPOAuthClientSecretService.
func NewMCPOAuthClientSecretService(b backend.Backend) (*MCPOAuthClientSecretService, error) {
	svc, err := generic.NewScopeAwareServiceWrapper(
		generic.ScopeAwareServiceWrapperConfig[*appv1.MCPOAuthClientSecret]{
			Backend:               b,
			ResourceKind:          types.KindMCPOAuthClientSecret,
			UnscopedBackendPrefix: backend.NewKey(mcpOAuthClientSecretPrefix),
			ScopedBackendPrefix:   backend.NewKey(scopedPrefix, mcpOAuthClientSecretPrefix),
			MarshalFunc:           services.MarshalProtoResource[*appv1.MCPOAuthClientSecret],
			UnmarshalFunc:         services.UnmarshalProtoResource[*appv1.MCPOAuthClientSecret],
			ValidateFunc:          services.ValidateMCPOAuthClientSecret,
		})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return &MCPOAuthClientSecretService{svc: svc}, nil
}

// CreateMCPOAuthClientSecret creates a new MCP OAuth client secret.
func (s *MCPOAuthClientSecretService) CreateMCPOAuthClientSecret(ctx context.Context, secret *appv1.MCPOAuthClientSecret) (*appv1.MCPOAuthClientSecret, error) {
	created, err := s.svc.CreateResource(ctx, secret)
	return created, trace.Wrap(err)
}

// GetMCPOAuthClientSecret fetches the scoped or unscoped MCP OAuth client
// secret named in the request.
func (s *MCPOAuthClientSecretService) GetMCPOAuthClientSecret(ctx context.Context, req *appv1.GetMCPOAuthClientSecretRequest) (*appv1.MCPOAuthClientSecret, error) {
	secret, err := s.svc.GetResource(ctx, scopes.QualifiedName{Scope: req.GetScope(), Name: req.GetName()})
	return secret, trace.Wrap(err)
}

// RangeMCPOAuthClientSecrets returns MCP OAuth client secrets starting at the
// request's page token, respecting its scope filter.
func (s *MCPOAuthClientSecretService) RangeMCPOAuthClientSecrets(ctx context.Context, req *appv1.ListMCPOAuthClientSecretsRequest) iter.Seq2[*appv1.MCPOAuthClientSecret, error] {
	scopeFilter := req.GetScopeFilter()
	if err := libscopes.ValidateFilter(scopeFilter); err != nil {
		return stream.Fail[*appv1.MCPOAuthClientSecret](trace.Wrap(err))
	}
	return stream.FilterMap(s.svc.Resources(ctx, req.GetPageToken(), ""), func(secret *appv1.MCPOAuthClientSecret) (*appv1.MCPOAuthClientSecret, bool) {
		return secret, libscopes.MatchScope(scopeFilter, secret.GetScope())
	})
}

// UpdateMCPOAuthClientSecret updates an existing MCP OAuth client secret.
func (s *MCPOAuthClientSecretService) UpdateMCPOAuthClientSecret(ctx context.Context, secret *appv1.MCPOAuthClientSecret) (*appv1.MCPOAuthClientSecret, error) {
	updated, err := s.svc.ConditionalUpdateResource(ctx, secret)
	return updated, trace.Wrap(err)
}

// UpsertMCPOAuthClientSecret creates or replaces an MCP OAuth client secret.
func (s *MCPOAuthClientSecretService) UpsertMCPOAuthClientSecret(ctx context.Context, secret *appv1.MCPOAuthClientSecret) (*appv1.MCPOAuthClientSecret, error) {
	upserted, err := s.svc.UpsertResource(ctx, secret)
	return upserted, trace.Wrap(err)
}

// DeleteMCPOAuthClientSecret deletes the scoped or unscoped MCP OAuth client
// secret named in the request.
func (s *MCPOAuthClientSecretService) DeleteMCPOAuthClientSecret(ctx context.Context, req *appv1.DeleteMCPOAuthClientSecretRequest) error {
	return trace.Wrap(s.svc.DeleteResource(ctx, scopes.QualifiedName{Scope: req.GetScope(), Name: req.GetName()}))
}

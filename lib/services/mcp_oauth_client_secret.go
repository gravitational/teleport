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

package services

import (
	"context"
	"iter"
	"net/url"

	"github.com/gravitational/trace"

	appv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/app/v1"
	"github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/types"
	libscopes "github.com/gravitational/teleport/lib/scopes"
)

// MCPOAuthClientSecretGetter reads MCP OAuth client secrets. The returned
// resources have spec.client_secret set.
type MCPOAuthClientSecretGetter interface {
	// GetMCPOAuthClientSecret fetches the scoped or unscoped MCP OAuth client
	// secret named in the request.
	GetMCPOAuthClientSecret(ctx context.Context, req *appv1.GetMCPOAuthClientSecretRequest) (*appv1.MCPOAuthClientSecret, error)
	// RangeMCPOAuthClientSecrets returns MCP OAuth client secrets starting at
	// the request's page token, respecting its scope filter.
	RangeMCPOAuthClientSecrets(ctx context.Context, req *appv1.ListMCPOAuthClientSecretsRequest) iter.Seq2[*appv1.MCPOAuthClientSecret, error]
}

// MCPOAuthClientSecrets manages [appv1.MCPOAuthClientSecret] resources.
type MCPOAuthClientSecrets interface {
	MCPOAuthClientSecretGetter

	// CreateMCPOAuthClientSecret creates a new MCP OAuth client secret.
	CreateMCPOAuthClientSecret(ctx context.Context, secret *appv1.MCPOAuthClientSecret) (*appv1.MCPOAuthClientSecret, error)
	// UpdateMCPOAuthClientSecret updates an existing MCP OAuth client secret.
	UpdateMCPOAuthClientSecret(ctx context.Context, secret *appv1.MCPOAuthClientSecret) (*appv1.MCPOAuthClientSecret, error)
	// UpsertMCPOAuthClientSecret creates or replaces an MCP OAuth client secret.
	UpsertMCPOAuthClientSecret(ctx context.Context, secret *appv1.MCPOAuthClientSecret) (*appv1.MCPOAuthClientSecret, error)
	// DeleteMCPOAuthClientSecret deletes the scoped or unscoped MCP OAuth
	// client secret named in the request.
	DeleteMCPOAuthClientSecret(ctx context.Context, req *appv1.DeleteMCPOAuthClientSecretRequest) error
}

// GetCursorForMCPOAuthClientSecret returns the cursor of an MCP OAuth client
// secret in the resource stream.
func GetCursorForMCPOAuthClientSecret(secret *appv1.MCPOAuthClientSecret) string {
	return libscopes.MakeResourceCursor(secret.GetScope(), secret.GetMetadata().GetName())
}

// ValidateMCPOAuthClientSecret validates an MCP OAuth client secret.
func ValidateMCPOAuthClientSecret(s *appv1.MCPOAuthClientSecret) error {
	switch {
	case s == nil:
		return trace.BadParameter("object must not be nil")
	case s.GetKind() != types.KindMCPOAuthClientSecret:
		return trace.BadParameter("kind must be %q, got %q", types.KindMCPOAuthClientSecret, s.GetKind())
	case s.GetSubKind() != "":
		return trace.BadParameter("sub_kind must be empty")
	case s.GetVersion() != types.V1:
		return trace.BadParameter("only version %q is supported, got %q", types.V1, s.GetVersion())
	case s.GetMetadata().GetName() == "":
		return trace.BadParameter("metadata.name is missing")
	case s.GetMetadata().GetExpires() != nil:
		return trace.BadParameter("metadata.expires must not be set")
	case s.GetSpec().GetClientId() == "":
		return trace.BadParameter("spec.client_id is missing")
	case s.GetSpec().GetClientSecret() == "":
		return trace.BadParameter("spec.client_secret is missing")
	case s.GetSpec().GetTokenUrl() == "":
		return trace.BadParameter("spec.token_url is missing")
	case s.GetSpec().GetMcpServerUri() == "":
		return trace.BadParameter("spec.mcp_server_uri is missing")
	}
	if err := scopes.StrongValidateResourceName(s.GetMetadata().GetName()); err != nil {
		return trace.Wrap(err)
	}
	if s.GetScope() != "" {
		if err := scopes.StrongValidate(s.GetScope()); err != nil {
			return trace.Wrap(err, "scope")
		}
		if scopes.Compare(s.GetScope(), scopes.Root) == scopes.Equivalent {
			return trace.BadParameter("scope must not be the root scope")
		}
	}
	if u, err := url.Parse(s.GetSpec().GetTokenUrl()); err != nil || u.Scheme != "https" || u.Host == "" {
		return trace.BadParameter("spec.token_url must be an absolute https URL")
	}
	if u, err := url.Parse(s.GetSpec().GetMcpServerUri()); err != nil || u.Host == "" {
		return trace.BadParameter("spec.mcp_server_uri must be an absolute URL")
	}
	switch types.GetMCPServerTransportType(s.GetSpec().GetMcpServerUri()) {
	case types.MCPTransportHTTP, types.MCPTransportSSE:
	default:
		return trace.BadParameter("spec.mcp_server_uri must use one of the %q, %q, %q or %q schemes",
			types.SchemeMCPHTTP, types.SchemeMCPHTTPS, types.SchemeMCPSSEHTTP, types.SchemeMCPSSEHTTPS)
	}
	return nil
}

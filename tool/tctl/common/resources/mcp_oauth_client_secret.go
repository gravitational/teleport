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

package resources

import (
	"context"
	"fmt"
	"io"

	"github.com/gravitational/trace"

	appv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/app/v1"
	scopesv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/scopes/v1"
	"github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/api/utils/clientutils"
	"github.com/gravitational/teleport/lib/asciitable"
	"github.com/gravitational/teleport/lib/auth/authclient"
	"github.com/gravitational/teleport/lib/itertools/stream"
	"github.com/gravitational/teleport/lib/services"
)

// mcpOAuthClientSecretCollection is a collection of MCPOAuthClientSecret
// resources.
type mcpOAuthClientSecretCollection []*appv1.MCPOAuthClientSecret

func (c mcpOAuthClientSecretCollection) Resources() []types.Resource {
	out := make([]types.Resource, 0, len(c))
	for _, item := range c {
		out = append(out, types.ProtoResource153ToLegacy(item))
	}
	return out
}

func (c mcpOAuthClientSecretCollection) WriteText(w io.Writer, verbose bool) error {
	headers := []string{"Name", "Client ID", "Token URL", "MCP Server URI"}
	var rows [][]string
	for _, item := range c {
		spec := item.GetSpec()
		rows = append(rows, []string{
			mcpOAuthClientSecretName(item).String(),
			spec.GetClientId(),
			spec.GetTokenUrl(),
			spec.GetMcpServerUri(),
		})
	}
	t := asciitable.MakeTable(headers, rows...)

	// stable sort by name.
	t.SortRowsBy([]int{0}, true)
	_, err := t.AsBuffer().WriteTo(w)
	return trace.Wrap(err)
}

func mcpOAuthClientSecretHandler() Handler {
	return Handler{
		getHandler:    getMCPOAuthClientSecret,
		createHandler: createMCPOAuthClientSecret,
		updateHandler: updateMCPOAuthClientSecret,
		deleteHandler: deleteMCPOAuthClientSecret,
		mfaRequired:   true,
		description:   "Stores OAuth client secrets for MCP servers",
	}
}

func mcpOAuthClientSecretScopedHandler() ScopedHandler {
	return ScopedHandler{
		getHandler:    getScopedMCPOAuthClientSecret,
		createHandler: createMCPOAuthClientSecret,
		updateHandler: updateMCPOAuthClientSecret,
		deleteHandler: deleteScopedMCPOAuthClientSecret,
		mfaRequired:   true,
		description:   "Stores OAuth client secrets for MCP servers",
	}
}

func mcpOAuthClientSecretName(secret *appv1.MCPOAuthClientSecret) scopes.QualifiedName {
	return scopes.QualifiedName{Scope: secret.GetScope(), Name: secret.GetMetadata().GetName()}
}

func createMCPOAuthClientSecret(ctx context.Context, clt *authclient.Client, raw services.UnknownResource, opts CreateOpts) error {
	secret, err := services.UnmarshalProtoResource[*appv1.MCPOAuthClientSecret](raw.Raw, services.DisallowUnknown())
	if err != nil {
		return trace.Wrap(err)
	}

	sclt := clt.MCPOAuthClientSecretClient()
	if opts.Force {
		_, err = sclt.UpsertMCPOAuthClientSecret(ctx, appv1.UpsertMCPOAuthClientSecretRequest_builder{Secret: secret}.Build())
	} else {
		_, err = sclt.CreateMCPOAuthClientSecret(ctx, appv1.CreateMCPOAuthClientSecretRequest_builder{Secret: secret}.Build())
	}
	if err != nil {
		return trace.Wrap(err)
	}

	fmt.Printf("mcp_oauth_client_secret %q has been created\n", mcpOAuthClientSecretName(secret))
	return nil
}

func updateMCPOAuthClientSecret(ctx context.Context, clt *authclient.Client, raw services.UnknownResource, opts CreateOpts) error {
	secret, err := services.UnmarshalProtoResource[*appv1.MCPOAuthClientSecret](raw.Raw, services.DisallowUnknown())
	if err != nil {
		return trace.Wrap(err)
	}
	if _, err := clt.MCPOAuthClientSecretClient().UpdateMCPOAuthClientSecret(ctx, appv1.UpdateMCPOAuthClientSecretRequest_builder{Secret: secret}.Build()); err != nil {
		return trace.Wrap(err)
	}
	fmt.Printf("mcp_oauth_client_secret %q has been updated\n", mcpOAuthClientSecretName(secret))
	return nil
}

func getMCPOAuthClientSecret(ctx context.Context, clt *authclient.Client, ref services.Ref, opts GetOpts) (Collection, error) {
	sclt := clt.MCPOAuthClientSecretClient()
	if ref.Name != "" {
		resp, err := sclt.GetMCPOAuthClientSecret(ctx, appv1.GetMCPOAuthClientSecretRequest_builder{
			Name:        ref.Name,
			WithSecrets: opts.WithSecrets,
		}.Build())
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return mcpOAuthClientSecretCollection{resp.GetSecret()}, nil
	}
	return listMCPOAuthClientSecrets(ctx, clt, opts)
}

func getScopedMCPOAuthClientSecret(ctx context.Context, clt *authclient.Client, subKind string, sqn *scopes.QualifiedName, opts GetOpts) (Collection, error) {
	if subKind != "" {
		return nil, rejectSubKind(types.KindMCPOAuthClientSecret, subKind)
	}
	if sqn == nil {
		return listMCPOAuthClientSecrets(ctx, clt, opts)
	}
	resp, err := clt.MCPOAuthClientSecretClient().GetMCPOAuthClientSecret(ctx, appv1.GetMCPOAuthClientSecretRequest_builder{
		Scope:       sqn.Scope,
		Name:        sqn.Name,
		WithSecrets: opts.WithSecrets,
	}.Build())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return mcpOAuthClientSecretCollection{resp.GetSecret()}, nil
}

func listMCPOAuthClientSecrets(ctx context.Context, clt *authclient.Client, opts GetOpts) (Collection, error) {
	sclt := clt.MCPOAuthClientSecretClient()
	secrets, err := stream.Collect(clientutils.Resources(ctx,
		func(ctx context.Context, pageSize int, pageToken string) ([]*appv1.MCPOAuthClientSecret, string, error) {
			resp, err := sclt.ListMCPOAuthClientSecrets(ctx, appv1.ListMCPOAuthClientSecretsRequest_builder{
				PageSize:    int32(pageSize),
				PageToken:   pageToken,
				WithSecrets: opts.WithSecrets,
				ScopeFilter: scopesv1.Filter_builder{Mode: scopesv1.Mode_MODE_ALL}.Build(),
			}.Build())
			return resp.GetSecrets(), resp.GetNextPageToken(), trace.Wrap(err)
		}))
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return mcpOAuthClientSecretCollection(secrets), nil
}

func deleteMCPOAuthClientSecret(ctx context.Context, clt *authclient.Client, ref services.Ref) error {
	if _, err := clt.MCPOAuthClientSecretClient().DeleteMCPOAuthClientSecret(ctx, appv1.DeleteMCPOAuthClientSecretRequest_builder{Name: ref.Name}.Build()); err != nil {
		return trace.Wrap(err)
	}
	fmt.Printf("mcp_oauth_client_secret %q has been deleted\n", ref.Name)
	return nil
}

func deleteScopedMCPOAuthClientSecret(ctx context.Context, clt *authclient.Client, subKind string, sqn scopes.QualifiedName) error {
	if subKind != "" {
		return rejectSubKind(types.KindMCPOAuthClientSecret, subKind)
	}
	if _, err := clt.MCPOAuthClientSecretClient().DeleteMCPOAuthClientSecret(ctx, appv1.DeleteMCPOAuthClientSecretRequest_builder{
		Scope: sqn.Scope,
		Name:  sqn.Name,
	}.Build()); err != nil {
		return trace.Wrap(err)
	}
	fmt.Printf("mcp_oauth_client_secret %q has been deleted\n", sqn.String())
	return nil
}

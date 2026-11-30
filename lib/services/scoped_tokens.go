// Teleport
// Copyright (C) 2025 Gravitational, Inc.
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

	"github.com/gravitational/trace"

	joiningv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/scopes/joining/v1"
	scopesv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/scopes/v1"
	apiscopes "github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/lib/scopes"
	"github.com/gravitational/teleport/lib/scopes/joining"
)

// ScopedTokenUpstream implements fetching and listing over [*joiningv1.ScopedToken] resources.
type ScopedTokenUpstream interface {
	// GetScopedToken fetches a scoped join token by unique name
	GetScopedToken(ctx context.Context, req *joiningv1.GetScopedTokenRequest) (*joiningv1.ScopedToken, error)

	// ListScopedTokens retrieves a paginated list of scoped join tokens
	ListScopedTokens(ctx context.Context, req *joiningv1.ListScopedTokensRequest) (*joiningv1.ListScopedTokensResponse, error)
}

// ScopedTokenService handles CRUD operations for the ScopedToken resource.
type ScopedTokenService interface {
	ScopedTokenUpstream

	// CreateScopedToken creates a scoped join token.
	CreateScopedToken(ctx context.Context, req *joiningv1.CreateScopedTokenRequest) (*joiningv1.CreateScopedTokenResponse, error)

	// UseScopedToken attempts to use a scoped token to provision a resource. The given public
	// key should be used as an idempotency key in cases where the usage limits apply and retries
	// should not the token.
	UseScopedToken(ctx context.Context, token *joiningv1.ScopedToken, publicKey []byte) (*joiningv1.ScopedToken, error)

	// DeleteScopedToken deletes a named scoped join token. Imlementations must guarantee that
	// this returns trace.NotFound error if the token doesn't exist
	DeleteScopedToken(ctx context.Context, req *joiningv1.DeleteScopedTokenRequest) (*joiningv1.DeleteScopedTokenResponse, error)

	// UpsertScopedToken updates or creates a scoped join token. If updating an existing token, the scope and usage mode must not be modified.
	// Updates to the status will also be ignored.
	UpsertScopedToken(ctx context.Context, req *joiningv1.UpsertScopedTokenRequest) (*joiningv1.UpsertScopedTokenResponse, error)

	// UpdateScopedToken updates an existing scoped join token. Returns trace.NotFound if the token doesn't exist.
	// The scope and usage mode must not be modified. Any changes to status will be ignored.
	UpdateScopedToken(ctx context.Context, req *joiningv1.UpdateScopedTokenRequest) (*joiningv1.UpdateScopedTokenResponse, error)

	// PatchScopedToken uses the supplied function to attempt to patch a scoped
	// token resource. Up to 3 update attempts will be made if the conditional
	// update fails due to a revision comparison failure.
	PatchScopedToken(
		ctx context.Context,
		tokenName apiscopes.QualifiedName,
		updateFn func(*joiningv1.ScopedToken) (*joiningv1.ScopedToken, error),
	) (*joiningv1.ScopedToken, error)
}

// GetCursorForScopedToken returns the backend key for a scoped token.
func GetCursorForScopedToken(token *joiningv1.ScopedToken) string {
	return scopes.MakeResourceCursor(token.GetScope(), token.GetMetadata().GetName())
}

// ScopedTokenFilter contains all possible filters for a
// [*joiningv1.ScopedToken].
type ScopedTokenFilter struct {
	ScopeFilter         *scopesv1.Filter
	AssignedScopeFilter *scopesv1.Filter
	Roles               types.SystemRoles
	Labels              map[string]string
}

// ScopedTokenFilterFromListReq converts a [*joiningv1.ListScopedTokensRequest]
// into a [ScopedTokenFilter].
func ScopedTokenFilterFromListReq(req *joiningv1.ListScopedTokensRequest) (ScopedTokenFilter, error) {
	var roles types.SystemRoles
	if len(req.GetRoles()) > 0 {
		var err error
		roles, err = types.NewTeleportRoles(req.GetRoles())
		if err != nil {
			return ScopedTokenFilter{}, trace.Wrap(err, "converting system roles")
		}
	}

	if err := scopes.ValidateFilter(req.GetScopeFilter()); err != nil {
		return ScopedTokenFilter{}, trace.Wrap(err, "validating scope filter")
	}

	if err := scopes.ValidateFilter(req.GetAssignedScopeFilter()); err != nil {
		return ScopedTokenFilter{}, trace.Wrap(err, "validating assigned_scope filter")
	}

	return ScopedTokenFilter{
		ScopeFilter:         req.GetScopeFilter(),
		AssignedScopeFilter: req.GetAssignedScopeFilter(),
		Roles:               roles,
		Labels:              req.GetLabels(),
	}, nil
}

// Filters a given [*joiningv1.ScopedToken], returning false if it does not
// match the [ScopedTokenFilter].
func (f ScopedTokenFilter) Filter(token *joiningv1.ScopedToken) bool {
	if len(f.Roles) > 0 {
		roles, err := types.NewTeleportRoles(token.GetSpec().GetRoles())
		if err != nil {
			return false
		}

		if !f.Roles.IncludeAny(roles...) {
			return false
		}
	}

	if !scopes.MatchScope(f.AssignedScopeFilter, token.GetSpec().GetAssignedScope()) {
		return false
	}

	if !scopes.MatchScope(f.ScopeFilter, token.GetScope()) {
		return false
	}

	for k, v := range f.Labels {
		if token.GetMetadata().GetLabels()[k] != v {
			return false
		}
	}

	if err := joining.WeakValidateToken(token); err != nil {
		return false
	}

	return true
}

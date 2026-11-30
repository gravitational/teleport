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

package cache

import (
	"context"

	"github.com/gravitational/trace"
	"google.golang.org/protobuf/proto"

	headerv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/header/v1"
	joiningv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/scopes/joining/v1"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/api/utils/clientutils"
	"github.com/gravitational/teleport/lib/itertools/stream"
	"github.com/gravitational/teleport/lib/scopes"
	"github.com/gravitational/teleport/lib/scopes/joining"
	"github.com/gravitational/teleport/lib/services"
)

type staticScopedTokensIndex string

const staticScopedTokensNameIndex staticScopedTokensIndex = "name"

func newStaticScopedTokensCollection(upstream services.StaticScopedTokenService, w types.WatchKind) (*collection[*joiningv1.StaticScopedTokens, staticScopedTokensIndex], error) {
	if upstream == nil {
		return nil, trace.BadParameter("missing parameter StaticScopedTokenService")
	}

	return &collection[*joiningv1.StaticScopedTokens, staticScopedTokensIndex]{
		store: newStore(
			types.KindStaticScopedTokens,
			proto.CloneOf[*joiningv1.StaticScopedTokens],
			map[staticScopedTokensIndex]func(*joiningv1.StaticScopedTokens) string{
				staticScopedTokensNameIndex: func(s *joiningv1.StaticScopedTokens) string {
					return s.GetMetadata().GetName()
				},
			},
		),
		fetcher: func(ctx context.Context, loadSecrets bool) ([]*joiningv1.StaticScopedTokens, error) {
			tokens, err := upstream.GetStaticScopedTokens(ctx)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			if !loadSecrets {
				for _, token := range tokens.GetSpec().GetTokens() {
					joining.RemoveSecretsFromScopedToken(token)
				}
			}
			return []*joiningv1.StaticScopedTokens{tokens}, trace.Wrap(err)
		},
		headerTransform: func(hdr *types.ResourceHeader) *joiningv1.StaticScopedTokens {
			return joiningv1.StaticScopedTokens_builder{
				Kind:    hdr.Kind,
				Version: hdr.Version,
				Metadata: headerv1.Metadata_builder{
					Name: types.MetaNameStaticScopedTokens,
				}.Build(),
			}.Build()
		},
		watch: w,
	}, nil
}

// GetStaticScopedTokens gets the list of static scoped tokens used to provision nodes.
func (c *Cache) GetStaticScopedTokens(ctx context.Context) (*joiningv1.StaticScopedTokens, error) {
	ctx, span := c.Tracer.Start(ctx, "cache/GetStaticScopedTokens")
	defer span.End()

	getter := genericGetter[*joiningv1.StaticScopedTokens, staticScopedTokensIndex]{
		cache:      c,
		collection: c.collections.staticScopedTokens,
		index:      staticScopedTokensNameIndex,
		upstreamGet: func(ctx context.Context, ident string) (*joiningv1.StaticScopedTokens, error) {
			tokens, err := c.Config.StaticScopedToken.GetStaticScopedTokens(ctx)
			return tokens, trace.Wrap(err)
		},
	}

	out, err := getter.get(ctx, types.MetaNameStaticScopedTokens)
	return out, trace.Wrap(err)
}

type scopedTokenIndex string

const scopedTokenNameIndex scopedTokenIndex = "name"

func newScopedTokensCollection(upstream services.ScopedTokenUpstream, w types.WatchKind) (*collection[*joiningv1.ScopedToken, scopedTokenIndex], error) {
	if upstream == nil {
		return nil, trace.BadParameter("missing parameter ScopedTokenUpstream")
	}

	return &collection[*joiningv1.ScopedToken, scopedTokenIndex]{
		store: newStore(
			types.KindScopedToken,
			proto.CloneOf,
			map[scopedTokenIndex]func(*joiningv1.ScopedToken) string{
				scopedTokenNameIndex: services.GetCursorForScopedToken,
			}),
		fetcher: func(ctx context.Context, loadSecrets bool) ([]*joiningv1.ScopedToken, error) {
			return stream.Collect(clientutils.Resources(ctx, func(ctx context.Context, pageSize int, pageToken string) ([]*joiningv1.ScopedToken, string, error) {
				res, err := upstream.ListScopedTokens(ctx, joiningv1.ListScopedTokensRequest_builder{
					Limit:       uint32(pageSize),
					Cursor:      pageToken,
					ScopeFilter: w.ScopeFilter.ToProto(),
					WithSecrets: loadSecrets,
				}.Build())
				return res.GetTokens(), res.GetCursor(), err
			}))
		},
		watch: w,
	}, nil
}

// GetScopedToken finds and returns token by SQN.
func (c *Cache) GetScopedToken(ctx context.Context, req *joiningv1.GetScopedTokenRequest) (*joiningv1.ScopedToken, error) {
	ctx, span := c.Tracer.Start(ctx, "cache/GetScopedToken")
	defer span.End()

	tokenCursor := scopes.MakeResourceCursor(req.GetScope(), req.GetName())

	getter := genericGetter[*joiningv1.ScopedToken, scopedTokenIndex]{
		cache:      c,
		collection: c.collections.scopedTokens,
		index:      scopedTokenNameIndex,
		upstreamGet: func(ctx context.Context, _ string) (*joiningv1.ScopedToken, error) {
			return c.ScopedToken.GetScopedToken(ctx, req)
		},
	}

	out, err := getter.get(ctx, tokenCursor)
	if trace.IsNotFound(err) {
		// fallback to upstream if scoped token isn't found
		out, err = c.Config.ScopedToken.GetScopedToken(ctx, req)
	}
	if out == nil {
		return nil, trace.Wrap(err)
	}

	if !req.GetWithSecret() {
		joining.RemoveSecretsFromScopedToken(out)
	}
	return out, trace.Wrap(err)
}

// ListScopedTokens returns a paginated list of scoped tokens. Items can
// be filtered by role. Tokens with ANY of the provided roles are returned.
func (c *Cache) ListScopedTokens(ctx context.Context, req *joiningv1.ListScopedTokensRequest) (*joiningv1.ListScopedTokensResponse, error) {
	ctx, span := c.Tracer.Start(ctx, "cache/ListScopedTokens")
	defer span.End()

	filter, err := services.ScopedTokenFilterFromListReq(req)
	if err != nil {
		return nil, trace.Wrap(err, "building scoped token filter")
	}
	lister := genericLister[*joiningv1.ScopedToken, scopedTokenIndex]{
		cache:      c,
		collection: c.collections.scopedTokens,
		index:      scopedTokenNameIndex,
		upstreamList: func(ctx context.Context, _ int, _ string) ([]*joiningv1.ScopedToken, string, error) {
			res, err := c.ScopedToken.ListScopedTokens(ctx, req)
			return res.GetTokens(), res.GetCursor(), err
		},
		nextToken: services.GetCursorForScopedToken,
		filter:    filter.Filter,
	}
	tokens, next, err := lister.list(ctx, int(req.GetLimit()), req.GetCursor())
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// censor here rather than relying on the store (which holds secrets whenever this cache's watch
	// loads them) or the upstream (which is only consulted when the cache is unhealthy).
	if !req.GetWithSecrets() {
		for _, token := range tokens {
			joining.RemoveSecretsFromScopedToken(token)
		}
	}
	return joiningv1.ListScopedTokensResponse_builder{
		Tokens: tokens,
		Cursor: next,
	}.Build(), nil
}

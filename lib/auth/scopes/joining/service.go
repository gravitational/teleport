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

package joining

import (
	"cmp"
	"context"
	"iter"
	"log/slog"
	"time"

	"github.com/gravitational/trace"
	"google.golang.org/protobuf/proto"

	"github.com/gravitational/teleport"
	headerv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/header/v1"
	scopedjoiningv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/scopes/joining/v1"
	apiscopes "github.com/gravitational/teleport/api/scopes"
	apievents "github.com/gravitational/teleport/api/types/events"
	"github.com/gravitational/teleport/lib/authz"
	"github.com/gravitational/teleport/lib/events"
	"github.com/gravitational/teleport/lib/scopes"
	scopedaccess "github.com/gravitational/teleport/lib/scopes/access"
	"github.com/gravitational/teleport/lib/services"
)

const defaultTokenPageSize = 100

// Config contains the parameters for [New].
type Config struct {
	ScopedAuthorizer authz.ScopedAuthorizer
	Logger           *slog.Logger
	Backend          services.ScopedTokenService
	MaxPageSize      int
	Emitter          apievents.Emitter
}

// Server is the [scopedjoiningv1.ScopedJoiningServiceServer] returned by [New].
type Server struct {
	scopedjoiningv1.UnsafeScopedJoiningServiceServer

	authorizer  authz.ScopedAuthorizer
	logger      *slog.Logger
	backend     services.ScopedTokenService
	emitter     apievents.Emitter
	maxPageSize uint32
}

// New returns the auth server implementation for the scoped provisioning
// service, including the gRPC interface, authz enforcement, and business logic.
func New(c Config) (*Server, error) {
	if c.ScopedAuthorizer == nil {
		return nil, trace.BadParameter("missing Authorizer")
	}

	if c.Backend == nil {
		return nil, trace.BadParameter("missing Backend")
	}

	if c.Emitter == nil {
		return nil, trace.BadParameter("missing Emitter")
	}

	if c.Logger == nil {
		c.Logger = slog.With(teleport.ComponentKey, "scopes")
	}

	return &Server{
		authorizer:  c.ScopedAuthorizer,
		logger:      c.Logger,
		backend:     c.Backend,
		emitter:     c.Emitter,
		maxPageSize: cmp.Or(uint32(c.MaxPageSize), defaultTokenPageSize),
	}, nil
}

// CreateScopedToken implements [scopedjoiningv1.ScopedJoiningServiceServer].
func (s *Server) CreateScopedToken(ctx context.Context, req *scopedjoiningv1.CreateScopedTokenRequest) (res *scopedjoiningv1.CreateScopedTokenResponse, err error) {
	authzContext, err := s.authorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	defer func() {
		token := res.GetToken()
		if err != nil {
			token = req.GetToken()
		}
		s.emitEvent(ctx, events.ScopedTokenCreateEvent, token, err)
	}()
	ruleCtx := authzContext.RuleContext()
	if _, err := authzContext.CheckerContext.Decision(ctx, req.GetToken().GetScope(), func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, scopedaccess.Create)
	}); err != nil {
		s.logger.WarnContext(ctx, "user does not have permission to create scoped tokens in the requested scope", "user", authzContext.User.GetName(), "scope", req.GetToken().GetScope())
		return nil, trace.Wrap(err)
	}

	res, err = s.backend.CreateScopedToken(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return res, nil
}

// DeleteScopedToken implements [scopedjoiningv1.ScopedJoiningServiceServer].
func (s *Server) DeleteScopedToken(ctx context.Context, req *scopedjoiningv1.DeleteScopedTokenRequest) (res *scopedjoiningv1.DeleteScopedTokenResponse, err error) {
	authzContext, err := s.authorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Delete events don't capture ScopedTokenMetadata, but they do include the scope in ResourceMetadata when it's available.
	// We declare tokenForEvent so we can pass along the extant token's scope.
	tokenForEvent := scopedjoiningv1.ScopedToken_builder{
		Metadata: headerv1.Metadata_builder{
			Name: req.GetName(),
		}.Build(),
	}.Build()
	defer func() {
		s.emitEvent(ctx, events.ScopedTokenDeleteEvent, tokenForEvent, err)
	}()
	ruleCtx := authzContext.RuleContext()

	// perform an early check for root scope delete permission to allow us to short-circuit
	// and perform an unconditional delete. this is not strictly necessary, but allows us to
	// have an escape hatch for deleting tokens that are so malformed that they cannot be read.
	if _, err := authzContext.CheckerContext.Decision(ctx, apiscopes.Root, func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, scopedaccess.Delete)
	}); err == nil {
		res, err := s.backend.DeleteScopedToken(ctx, req)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return res, nil
	}

	// fetch the token so we can determine the resource scope
	preAuthzToken, err := s.backend.GetScopedToken(ctx, scopedjoiningv1.GetScopedTokenRequest_builder{
		Name:  req.GetName(),
		Scope: req.GetScope(),
	}.Build())
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// capture token to be used in deferred event emission
	tokenForEvent = preAuthzToken
	if _, err := authzContext.CheckerContext.Decision(ctx, preAuthzToken.GetScope(), func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, scopedaccess.Delete)
	}); err != nil {
		s.logger.WarnContext(ctx, "user does not have permission to delete scoped tokens in the requested scope", "user", authzContext.User.GetName(), "scope", preAuthzToken.GetScope())
		return nil, trace.Wrap(err)
	}

	res, err = s.backend.DeleteScopedToken(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return res, nil
}

// GetScopedToken implements [scopedjoiningv1.ScopedJoiningServiceServer].
func (s *Server) GetScopedToken(ctx context.Context, req *scopedjoiningv1.GetScopedTokenRequest) (*scopedjoiningv1.GetScopedTokenResponse, error) {
	authzContext, err := s.authorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	readVerb := scopedaccess.Read
	if req.GetWithSecret() {
		readVerb = scopedaccess.Secrets
	}

	ruleCtx := authzContext.RuleContext()
	if err := authzContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, readVerb); err != nil {
		return nil, trace.Wrap(err)
	}

	preAuthzToken, err := s.backend.GetScopedToken(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if _, err := authzContext.CheckerContext.Decision(ctx, preAuthzToken.GetScope(), func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, readVerb)
	}); err != nil {
		s.logger.WarnContext(ctx, "user does not have permission to read scoped tokens in the requested scope", "user", authzContext.User.GetName(), "scope", preAuthzToken.GetScope())
		return nil, trace.Wrap(err)
	}

	token := preAuthzToken
	return scopedjoiningv1.GetScopedTokenResponse_builder{
		Token: token,
	}.Build(), trace.Wrap(err)
}

func makeCursor(token *scopedjoiningv1.ScopedToken) string {
	if token == nil {
		return ""
	}
	return scopes.MakeResourceCursor(token.GetScope(), token.GetMetadata().GetName())
}

func (s *Server) scopedTokenIter(ctx context.Context, req *scopedjoiningv1.ListScopedTokensRequest) iter.Seq2[*scopedjoiningv1.ScopedToken, error] {
	return func(yield func(token *scopedjoiningv1.ScopedToken, err error) bool) {
		iterReq := proto.CloneOf(req)
		iterReq.SetLimit(s.maxPageSize)

		// Public cursors identify the last token returned. Backend cursors are
		// inclusive, so skip that token once if it is still present.
		cursor := req.GetCursor()
		for {
			res, err := s.backend.ListScopedTokens(ctx, iterReq)
			if err != nil {
				yield(nil, trace.Wrap(err))
				return
			}

			for _, tok := range res.GetTokens() {
				if cursor != "" {
					if makeCursor(tok) == cursor {
						cursor = ""
						continue
					}
					cursor = ""
				}
				if !yield(tok, nil) {
					return
				}
			}

			// make sure we stop when we reach the end
			if res.GetCursor() == "" {
				return
			}
			iterReq.SetCursor(res.GetCursor())
		}
	}
}

// ListScopedTokens implements [scopedjoiningv1.ScopedJoiningServiceServer].
func (s *Server) ListScopedTokens(ctx context.Context, req *scopedjoiningv1.ListScopedTokensRequest) (*scopedjoiningv1.ListScopedTokensResponse, error) {
	authzContext, err := s.authorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	readVerb := scopedaccess.Read
	if req.GetWithSecrets() {
		readVerb = scopedaccess.Secrets
	}

	ruleCtx := authzContext.RuleContext()
	if err := authzContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, readVerb, scopedaccess.List); err != nil {
		return nil, trace.Wrap(err)
	}

	// list method scope filters must use identity-based defaults per RFD 0229i
	req.SetScopeFilter(authzContext.CheckerContext.ResolveScopeFilter(req.GetScopeFilter()))

	limit := int(req.GetLimit())
	if limit == 0 {
		limit = defaultTokenPageSize
	}

	var authorizedTokens []*scopedjoiningv1.ScopedToken
	for token, err := range s.scopedTokenIter(ctx, req) {
		if err != nil {
			return nil, trace.Wrap(err)
		}

		if _, err := authzContext.CheckerContext.Decision(ctx, token.GetScope(), func(checker *services.ScopedAccessChecker) error {
			return checker.CheckAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, readVerb, scopedaccess.List)
		}); err != nil {
			continue
		}
		authorizedTokens = append(authorizedTokens, token)

		// stop once we've fulfilled the requested page size
		if len(authorizedTokens) >= limit {
			break
		}
	}

	var lastToken *scopedjoiningv1.ScopedToken
	if len(authorizedTokens) >= limit {
		lastToken = authorizedTokens[len(authorizedTokens)-1]
	}
	return scopedjoiningv1.ListScopedTokensResponse_builder{
		Tokens: authorizedTokens,
		Cursor: makeCursor(lastToken),
	}.Build(), nil
}

// UpsertScopedToken implements [scopedjoiningv1.ScopedJoiningServiceServer].
func (s *Server) UpsertScopedToken(ctx context.Context, req *scopedjoiningv1.UpsertScopedTokenRequest) (res *scopedjoiningv1.UpsertScopedTokenResponse, err error) {
	authzContext, err := s.authorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	defer func() {
		token := res.GetToken()
		if err != nil {
			token = req.GetToken()
		}
		s.emitEvent(ctx, events.ScopedTokenUpsertEvent, token, err)
	}()
	// We rely on the backend guarantee that scoped tokens updates won't overwrite an existing token if it has a different scope, usage mode, or secret.
	ruleCtx := authzContext.RuleContext()
	if _, err := authzContext.CheckerContext.Decision(ctx, req.GetToken().GetScope(), func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, scopedaccess.Update, scopedaccess.Create)
	}); err != nil {
		s.logger.WarnContext(ctx, "user does not have permission to upsert scoped tokens in the requested scope", "user", authzContext.User.GetName(), "scope", req.GetToken().GetScope())
		return nil, trace.Wrap(err)
	}

	res, err = s.backend.UpsertScopedToken(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return res, nil
}

// UpdateScopedToken implements [scopedjoiningv1.ScopedJoiningServiceServer].
func (s *Server) UpdateScopedToken(ctx context.Context, req *scopedjoiningv1.UpdateScopedTokenRequest) (res *scopedjoiningv1.UpdateScopedTokenResponse, err error) {
	authzContext, err := s.authorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	defer func() {
		token := res.GetToken()
		if err != nil {
			token = req.GetToken()
		}
		s.emitEvent(ctx, events.ScopedTokenUpdateEvent, token, err)
	}()
	ruleCtx := authzContext.RuleContext()

	// do a pre-check to weed out requests that definitely won't be authorized.
	if err := authzContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, scopedaccess.Update); err != nil {
		return nil, trace.Wrap(err)
	}

	extant, err := s.backend.GetScopedToken(ctx, scopedjoiningv1.GetScopedTokenRequest_builder{
		Name:  req.GetToken().GetMetadata().GetName(),
		Scope: req.GetToken().GetScope(),
	}.Build())
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if apiscopes.Compare(req.GetToken().GetScope(), extant.GetScope()) != apiscopes.Equivalent {
		return nil, trace.BadParameter("cannot modify the resource scope of scoped token %q (%q -> %q)", req.GetToken().GetMetadata().GetName(), extant.GetScope(), req.GetToken().GetScope())
	}

	if _, err := authzContext.CheckerContext.Decision(ctx, req.GetToken().GetScope(), func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, scopedaccess.KindScopedToken, scopedaccess.Update)
	}); err != nil {
		s.logger.WarnContext(ctx, "user does not have permission to update scoped tokens in the requested scope", "user", authzContext.User.GetName(), "scope", req.GetToken().GetScope())
		return nil, trace.Wrap(err)
	}

	res, err = s.backend.UpdateScopedToken(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return res, nil
}

func (s *Server) emitEvent(ctx context.Context, kind string, token *scopedjoiningv1.ScopedToken, err error) {
	userMetadata := authz.ClientUserMetadata(ctx)

	// AsTime() will return the epoch if GetExpires() is nil, so we need to convert it to
	// the time.Time zero value in that case
	expires := token.GetMetadata().GetExpires().AsTime()
	if token.GetMetadata().GetExpires() == nil {
		expires = time.Time{}
	}
	resourceMetadata := apievents.ResourceMetadata{
		Name:      token.GetMetadata().GetName(),
		Expires:   expires,
		UpdatedBy: userMetadata.GetUser(),
		Scope:     token.GetScope(),
	}
	scopedTokenMetadata := apievents.ScopedTokenMetadata{
		Roles:         token.GetSpec().GetRoles(),
		JoinMethod:    token.GetSpec().GetJoinMethod(),
		UsageMode:     token.GetSpec().GetUsageMode(),
		AssignedScope: token.GetSpec().GetAssignedScope(),
	}

	var errMsg string
	if err != nil {
		errMsg = err.Error()
	}
	status := apievents.Status{
		Success: err == nil,
		Error:   errMsg,
	}

	var event apievents.AuditEvent
	switch kind {
	case events.ScopedTokenCreateEvent:
		code := events.ScopedTokenCreateCode
		if err != nil {
			code = events.ScopedTokenCreateFailureCode
		}
		event = &apievents.ScopedTokenCreate{
			Metadata: apievents.Metadata{
				Type: events.ScopedTokenCreateEvent,
				Code: code,
			},
			ResourceMetadata:    resourceMetadata,
			UserMetadata:        userMetadata,
			Status:              status,
			ScopedTokenMetadata: scopedTokenMetadata,
		}
	case events.ScopedTokenUpsertEvent:
		code := events.ScopedTokenUpsertCode
		if err != nil {
			code = events.ScopedTokenUpsertFailureCode
		}
		event = &apievents.ScopedTokenCreate{
			Metadata: apievents.Metadata{
				Type: events.ScopedTokenUpsertEvent,
				Code: code,
			},
			ResourceMetadata:    resourceMetadata,
			UserMetadata:        userMetadata,
			Status:              status,
			ScopedTokenMetadata: scopedTokenMetadata,
		}
	case events.ScopedTokenUpdateEvent:
		code := events.ScopedTokenUpdateCode
		if err != nil {
			code = events.ScopedTokenUpdateFailureCode
		}
		event = &apievents.ScopedTokenUpdate{
			Metadata: apievents.Metadata{
				Type: events.ScopedTokenUpdateEvent,
				Code: code,
			},
			ResourceMetadata:    resourceMetadata,
			UserMetadata:        userMetadata,
			Status:              status,
			ScopedTokenMetadata: scopedTokenMetadata,
		}
	case events.ScopedTokenDeleteEvent:
		code := events.ScopedTokenDeleteCode
		if err != nil {
			code = events.ScopedTokenDeleteFailureCode
		}
		event = &apievents.ScopedTokenDelete{
			Metadata: apievents.Metadata{
				Type: events.ScopedTokenDeleteEvent,
				Code: code,
			},
			ResourceMetadata: resourceMetadata,
			UserMetadata:     userMetadata,
			Status:           status,
		}
	default:
		return
	}

	if err := s.emitter.EmitAuditEvent(ctx, event); err != nil {
		s.logger.WarnContext(ctx, "failed to emit scoped token event", "error", err, "type", kind)
	}
}

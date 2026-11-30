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

package userexternalcredentialsv1

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gravitational/trace"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/types/known/timestamppb"

	appv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/app/v1"
	pb "github.com/gravitational/teleport/api/gen/proto/go/teleport/userexternalcredentials/v1"
	"github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/lib/auth/credentialencryption"
	"github.com/gravitational/teleport/lib/authz"
	"github.com/gravitational/teleport/lib/services"
)

type mcpOAuthCredential struct {
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret,omitempty"`
	TokenEndpoint string `json:"token_endpoint"`
	AppURI        string `json:"app_uri"`
	// ClientSecretRef names the mcp_oauth_client_secret that refresh reads
	// the client secret from, replacing ClientSecret.
	ClientSecretRef string `json:"client_secret_ref,omitempty"`
	// Resource is the RFC 8707 resource indicator if any.
	Resource string        `json:"resource,omitempty"`
	Token    *oauth2.Token `json:"token"`
}

// ExchangeMCPOAuthCode exchanges an authorization code and stores the tokens
// for the caller. If the caller is a delegate, we store them for its delegator.
func (s *Service) ExchangeMCPOAuthCode(ctx context.Context, req *pb.ExchangeMCPOAuthCodeRequest) (*pb.ExchangeMCPOAuthCodeResponse, error) {
	if req.GetAppName() == "" {
		return nil, trace.BadParameter("missing app_name")
	}
	if req.GetAppUri() == "" {
		return nil, trace.BadParameter("missing app_uri")
	}

	authCtx, err := s.cfg.ScopedAuthorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	// a remote cluster's Proxy can use any username
	if !authz.ScopedIsLocalUser(authCtx) {
		return nil, trace.AccessDenied("only this cluster's users can store MCP OAuth credentials")
	}
	identity := authCtx.Identity.GetIdentity()
	owner, err := credentialOwner(&identity)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if err := s.writeLimiter.RegisterRequest(owner); err != nil {
		return nil, trace.Wrap(err)
	}
	app := scopes.QualifiedName{Name: req.GetAppName(), Scope: req.GetAppScope()}
	clientSecretRef, err := s.authorizeMCPApp(ctx, authCtx, app, req.GetAppUri(), req.GetClientId())
	if err != nil {
		return nil, trace.Wrap(err)
	}

	cred := &mcpOAuthCredential{
		ClientID:      req.GetClientId(),
		ClientSecret:  req.GetClientSecret(),
		TokenEndpoint: req.GetTokenEndpoint(),
		AppURI:        req.GetAppUri(),
		Resource:      req.GetResource(),
	}

	clientSecret := req.GetClientSecret()
	// if the request included a client secret and the app has a configured secret ref, we reject it
	// because the secret should only be used from the ref, not passed in from args.
	if clientSecretRef != "" && clientSecret != "" {
		return nil, trace.BadParameter("MCP server %q uses a client secret stored in the cluster, don't pass --client-secret", app)
	}

	if clientSecretRef != "" {
		secret, err := s.getMCPOAuthClientSecret(ctx, clientSecretRef, app, cred.AppURI, cred.ClientID)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		clientSecret = secret.GetClientSecret()
		cred.TokenEndpoint = secret.GetTokenUrl()
		// the secret isn't stored in the cred but the ref is.
		// this way, during refresh, we get the secret again. makes it safe for secret changes
		cred.ClientSecretRef = clientSecretRef
	}

	config := &oauth2.Config{
		ClientID:     cred.ClientID,
		ClientSecret: clientSecret,
		Endpoint:     oauth2.Endpoint{TokenURL: cred.TokenEndpoint},
		RedirectURL:  req.GetRedirectUri(),
	}
	opts := []oauth2.AuthCodeOption{oauth2.VerifierOption(req.GetCodeVerifier())}
	if req.GetResource() != "" {
		opts = append(opts, oauth2.SetAuthURLParam("resource", req.GetResource()))
	}
	exchangeCtx := context.WithValue(ctx, oauth2.HTTPClient, s.cfg.mcpHTTPClient)
	if cred.Token, err = config.Exchange(exchangeCtx, req.GetCode(), opts...); err != nil {
		s.cfg.Logger.DebugContext(ctx, "Failed to exchange MCP OAuth authorization code",
			"app", app.String(),
			"error", mcpOAuthProviderError(err),
		)
		return nil, trace.BadParameter("failed to exchange the authorization code for MCP server %q", app)
	}

	// a refresh that's already running would overwrite this login with the old one
	err = s.cfg.Backend.RunWhileMCPOAuthCredentialLocked(ctx, owner, app, func(ctx context.Context) error {
		return trace.Wrap(s.putMCPOAuthCredential(ctx, owner, app, cred))
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	s.cfg.Logger.DebugContext(ctx, "Stored MCP OAuth credential",
		"owner", owner,
		"initiator", identity.Username,
		"app", app.String(),
	)
	return &pb.ExchangeMCPOAuthCodeResponse{}, nil
}

// authorizeMCPApp runs before we call the token endpoint because the caller
// chooses that endpoint. It returns the app's client_secret_ref, if any.
func (s *Service) authorizeMCPApp(ctx context.Context, authCtx *authz.ScopedContext, sqn scopes.QualifiedName, uri, clientID string) (string, error) {
	app, err := s.accessibleMCPApp(ctx, authCtx, sqn)
	if err != nil {
		return "", trace.Wrap(err)
	}
	if app.GetURI() != uri {
		return "", trace.BadParameter("MCP server %q does not have URI %q", sqn, uri)
	}
	mcp := app.GetMCP()
	if mcp == nil || mcp.Oauth == nil {
		return "", nil
	}
	// if the app has a client set, users can't pick their own
	if mcp.Oauth.ClientId != "" && mcp.Oauth.ClientId != clientID {
		return "", trace.BadParameter("MCP server %q does not use OAuth client %q", sqn, clientID)
	}
	return mcp.Oauth.ClientSecretRef, nil
}

// accessibleMCPApp looks up an HTTP MCP server by name and checks that the
// caller can access it. A server that doesn't exist also returns AccessDenied,
// so callers can't use this to find out which apps exist. It doesn't check MFA
// because that's checked when the user connects to the app.
func (s *Service) accessibleMCPApp(ctx context.Context, authCtx *authz.ScopedContext, sqn scopes.QualifiedName) (types.Application, error) {
	for server, err := range s.cfg.Cache.RangeApplicationServersWithName(ctx, sqn.Name) {
		if err != nil {
			return nil, trace.Wrap(err)
		}
		// names are only unique within a scope
		if server.GetScope() != sqn.Scope {
			continue
		}
		app := server.GetApp()
		if types.GetMCPServerTransportType(app.GetURI()) != types.MCPTransportHTTP {
			break
		}
		_, err := authCtx.CheckerContext.Decision(ctx, app.GetScope(), func(checker *services.ScopedAccessChecker) error {
			return trace.Wrap(checker.App().CanAccessApp(app))
		})
		if err != nil {
			break
		}
		return app, nil
	}
	return nil, trace.AccessDenied("no access to MCP server %q", sqn)
}

// getMCPOAuthClientSecret returns the spec of the client secret an app
// references, if the app and OAuth client are allowed to use it.
func (s *Service) getMCPOAuthClientSecret(ctx context.Context, ref string, app scopes.QualifiedName, appURI, clientID string) (*appv1.MCPOAuthClientSecretSpec, error) {
	sqn, err := scopes.ParseOptionallyQualifiedName(ref)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if sqn.Scope != app.Scope && (sqn.Scope == "" || !scopes.PolicyResourceScope(app.Scope).CanDependOnStateFromPolicyResourceAtScope(sqn.Scope)) {
		return nil, trace.AccessDenied("MCP server %q cannot use MCP OAuth client secret %q", app, ref)
	}
	secret, err := s.cfg.MCPOAuthClientSecrets.GetMCPOAuthClientSecret(ctx, appv1.GetMCPOAuthClientSecretRequest_builder{
		Name:  sqn.Name,
		Scope: sqn.Scope,
	}.Build())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if secret.GetSpec().GetMcpServerUri() != appURI {
		return nil, trace.BadParameter("MCP OAuth client secret %q is not for MCP server URI %q", ref, appURI)
	}
	if secret.GetSpec().GetClientId() != clientID {
		return nil, trace.BadParameter("MCP OAuth client secret %q is not for OAuth client %q", ref, clientID)
	}
	return secret.GetSpec(), nil
}

// GetMCPOAuthAccessToken returns the plaintext access token for the certificate's
// user and the app it's routed to.
func (s *Service) GetMCPOAuthAccessToken(ctx context.Context, req *pb.GetMCPOAuthAccessTokenRequest) (*pb.GetMCPOAuthAccessTokenResponse, error) {
	authCtx, err := s.cfg.ScopedAuthorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if !authCtx.HasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("only proxies can get MCP OAuth access tokens")
	}
	identity, err := s.verifyUserCertificate(ctx, req.GetUserCertificate())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	app := scopes.QualifiedName{Name: identity.RouteToApp.Name, Scope: identity.RouteToApp.Scope}
	if app.Name == "" {
		return nil, trace.BadParameter("user certificate has no app route")
	}
	owner, err := credentialOwner(identity)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	cred, err := s.getMCPOAuthCredential(ctx, owner, app)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if s.needsMCPOAuthRefresh(cred) {
		refreshed, err := s.refreshMCPOAuthCredential(ctx, owner, app)
		switch {
		case err == nil:
			cred = refreshed
		case cred.Token.Expiry.Before(s.cfg.Clock.Now()):
			return nil, trace.Wrap(err)
		default:
			// the token still works, so a failed refresh shouldn't stop the user early
			s.cfg.Logger.WarnContext(ctx, "Failed to refresh MCP OAuth token, using the current one until it expires",
				"owner", owner,
				"app", app.String(),
				"error", err,
			)
		}
	}
	// without this the Proxy would ask us again on every request
	if !cred.Token.Expiry.IsZero() && cred.Token.Expiry.Before(s.cfg.Clock.Now()) {
		return nil, trace.NotFound("the MCP OAuth login for app %q has expired", app)
	}

	resp := pb.GetMCPOAuthAccessTokenResponse_builder{
		AccessToken: cred.Token.AccessToken,
		AppUri:      cred.AppURI,
	}.Build()
	if !cred.Token.Expiry.IsZero() {
		resp.SetExpires(timestamppb.New(cred.Token.Expiry))
	}
	return resp, nil
}

// DeleteMCPOAuthCredentials deletes the caller's stored OAuth tokens for one MCP
// server, or for every server when app_name is empty. A delegate deletes its
// delegator's tokens, and only for servers the delegate can access itself.
// Other callers can delete tokens even if the server no longer exists or they
// lost access to it, so they can still log out of it.
func (s *Service) DeleteMCPOAuthCredentials(ctx context.Context, req *pb.DeleteMCPOAuthCredentialsRequest) (*pb.DeleteMCPOAuthCredentialsResponse, error) {
	requestedApp, scope := req.GetAppName(), req.GetAppScope()
	// we can send an empty name (delete all) but we can't send it empty with a scope
	if requestedApp == "" && scope != "" {
		return nil, trace.BadParameter("missing app_name")
	}
	// the name goes straight into the backend key, where a separator would reach
	// another user's credentials
	if strings.Contains(requestedApp, "/") {
		return nil, trace.BadParameter("invalid app_name")
	}
	authCtx, err := s.cfg.ScopedAuthorizer.AuthorizeScoped(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	// a remote cluster's Proxy can use any username
	if !authz.ScopedIsLocalUser(authCtx) {
		return nil, trace.AccessDenied("only this cluster's users can delete MCP OAuth credentials")
	}
	identity := authCtx.Identity.GetIdentity()
	owner, err := credentialOwner(&identity)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	names := []string{requestedApp}
	if requestedApp == "" {
		names, err = s.cfg.Backend.ListMCPOAuthCredentialApps(ctx, owner, "")
		if err != nil {
			return nil, trace.Wrap(err)
		}
	}
	// a delegation session's certificate has the delegator's name but no chain
	if len(identity.Delegation.GetChain()) > 0 || identity.DelegationSessionID != "" {
		// a delegate can only log its delegator out of the MCP servers it can use
		// itself
		var allowed []string
		for _, name := range names {
			_, err := s.accessibleMCPApp(ctx, authCtx, scopes.QualifiedName{Name: name, Scope: scope})
			switch {
			case err == nil:
				allowed = append(allowed, name)
			case !trace.IsAccessDenied(err):
				return nil, trace.Wrap(err)
			}
		}
		if requestedApp != "" && len(allowed) == 0 {
			return nil, trace.AccessDenied("no access to MCP server %q", scopes.QualifiedName{Name: requestedApp, Scope: scope})
		}
		names = allowed
	}
	var deleted []string
	for _, name := range names {
		app := scopes.QualifiedName{Name: name, Scope: scope}
		// a refresh that's already running would store the credential again
		err := s.cfg.Backend.RunWhileMCPOAuthCredentialLocked(ctx, owner, app, func(ctx context.Context) error {
			return trace.Wrap(s.cfg.Backend.DeleteMCPOAuthCredential(ctx, owner, app))
		})
		switch {
		case err == nil:
			deleted = append(deleted, name)
		case !trace.IsNotFound(err):
			return nil, trace.Wrap(err)
		}
	}
	s.cfg.Logger.DebugContext(ctx, "Deleted MCP OAuth credentials",
		"owner", owner,
		"initiator", identity.Username,
		"apps", deleted,
	)
	return &pb.DeleteMCPOAuthCredentialsResponse{}, nil
}

func (s *Service) needsMCPOAuthRefresh(cred *mcpOAuthCredential) bool {
	window := services.MCPOAuthRefreshWindow
	// a token this short-lived would otherwise need a refresh as soon as we get it
	if lifetime := time.Duration(cred.Token.ExpiresIn) * time.Second; lifetime > 0 {
		window = min(window, lifetime/2)
	}
	return cred.Token.RefreshToken != "" &&
		!cred.Token.Expiry.IsZero() &&
		cred.Token.Expiry.Before(s.cfg.Clock.Now().Add(window))
}

// refreshMCPOAuthCredential holds a lock because concurrent refreshes would spend a
// rotating refresh token twice, and the loser's request would get a 401.
func (s *Service) refreshMCPOAuthCredential(ctx context.Context, owner string, app scopes.QualifiedName) (*mcpOAuthCredential, error) {
	var cred *mcpOAuthCredential
	err := s.cfg.Backend.RunWhileMCPOAuthCredentialLocked(ctx, owner, app, func(ctx context.Context) error {
		var err error
		if cred, err = s.getMCPOAuthCredential(ctx, owner, app); err != nil {
			return trace.Wrap(err)
		}
		// someone else can have refreshed it while we waited for the lock
		if !s.needsMCPOAuthRefresh(cred) {
			return nil
		}
		clientSecret := cred.ClientSecret
		if cred.ClientSecretRef != "" {
			secret, err := s.getMCPOAuthClientSecret(ctx, cred.ClientSecretRef, app, cred.AppURI, cred.ClientID)
			if err != nil {
				s.cfg.Logger.DebugContext(ctx, "Failed to get MCP OAuth client secret", "owner", owner, "app", app.String(), "error", err)
				return trace.NotFound("the MCP OAuth login for app %q is no longer valid", app)
			}
			clientSecret = secret.GetClientSecret()
			cred.TokenEndpoint = secret.GetTokenUrl()
		}
		refreshCtx := context.WithValue(ctx, oauth2.HTTPClient, s.mcpRefreshHTTPClient(cred.Resource))
		config := &oauth2.Config{
			ClientID:     cred.ClientID,
			ClientSecret: clientSecret,
			Endpoint:     oauth2.Endpoint{TokenURL: cred.TokenEndpoint},
		}
		token, err := config.TokenSource(refreshCtx, &oauth2.Token{RefreshToken: cred.Token.RefreshToken}).Token()
		if err != nil {
			s.cfg.Logger.DebugContext(ctx, "Failed to refresh MCP OAuth token",
				"owner", owner,
				"app", app.String(),
				"error", mcpOAuthProviderError(err),
			)
			// the Proxy treats NotFound as no token, so the user gets the app's 401
			if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok && retrieveErr.ErrorCode == "invalid_grant" {
				// it can't be refreshed again, but the access token is good until it expires
				if cred.Token.Expiry.Before(s.cfg.Clock.Now()) {
					if err := s.cfg.Backend.DeleteMCPOAuthCredential(ctx, owner, app); err != nil {
						s.cfg.Logger.WarnContext(ctx, "Failed to delete rejected MCP OAuth credential", "owner", owner, "app", app.String(), "error", err)
					}
				}
				return trace.NotFound("the MCP OAuth login for app %q is no longer valid", app)
			}
			return trace.Errorf("failed to refresh the MCP OAuth token for app %q", app)
		}
		cred.Token = token
		if err := s.putMCPOAuthCredential(ctx, owner, app, cred); err != nil {
			return trace.Wrap(err)
		}
		s.cfg.Logger.DebugContext(ctx, "Refreshed MCP OAuth token", "owner", owner, "app", app.String(), "expiry", cred.Token.Expiry)
		return nil
	})
	return cred, trace.Wrap(err)
}

// mcpOAuthProviderError leaves out the response body because it could have anything
// in it.
func mcpOAuthProviderError(err error) string {
	if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		return retrieveErr.Response.Status + " " + retrieveErr.ErrorCode
	}
	return err.Error()
}

// oauth2's TokenSource can't send the resource indicator, so we add it here.
func (s *Service) mcpRefreshHTTPClient(resource string) *http.Client {
	if resource == "" {
		return s.cfg.mcpHTTPClient
	}
	client := *s.cfg.mcpHTTPClient
	client.Transport = mcpOAuthResourceTransport{base: client.Transport, resource: resource}
	return &client
}

type mcpOAuthResourceTransport struct {
	base     http.RoundTripper
	resource string
}

func (t mcpOAuthResourceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, trace.Wrap(err)
	}
	form.Set("resource", t.resource)
	encoded := form.Encode()
	r = r.Clone(r.Context())
	r.Body = io.NopCloser(strings.NewReader(encoded))
	r.ContentLength = int64(len(encoded))
	return t.base.RoundTrip(r)
}

func (s *Service) getMCPOAuthCredential(ctx context.Context, owner string, app scopes.QualifiedName) (*mcpOAuthCredential, error) {
	encrypted, err := s.cfg.Backend.GetMCPOAuthCredential(ctx, owner, app)
	if trace.IsNotFound(err) {
		return nil, trace.NotFound("no MCP OAuth credential for app %q", app)
	} else if err != nil {
		return nil, trace.Wrap(err)
	}
	// only here so sessions without a login don't use up the limit
	if err := s.decryptLimiter.RegisterRequest(owner); err != nil {
		return nil, trace.Wrap(err)
	}
	payload, err := s.cfg.Encryptor.DecryptPayload(ctx, encrypted)
	if err != nil {
		return nil, trace.Wrap(err, "decrypting MCP OAuth credential")
	}
	// sure, we may have just pulled it by the key, but should check the decrypted payload to ensure
	// it belongs to the user and app we're looking for
	if payload.User != owner || payload.ResourceKind != types.KindApp || payload.ResourceName != app.String() {
		return nil, trace.AccessDenied("MCP OAuth credential does not belong to user %q and app %q", owner, app)
	}
	var cred mcpOAuthCredential
	if err := json.Unmarshal(payload.Credential, &cred); err != nil {
		return nil, trace.Wrap(err)
	}
	if cred.Token == nil {
		return nil, trace.BadParameter("MCP OAuth credential has no token")
	}
	return &cred, nil
}

func (s *Service) putMCPOAuthCredential(ctx context.Context, owner string, app scopes.QualifiedName, cred *mcpOAuthCredential) error {
	plaintext, err := json.Marshal(cred)
	if err != nil {
		return trace.Wrap(err)
	}
	encrypted, err := s.cfg.Encryptor.EncryptPayload(ctx, &credentialencryption.Payload{
		User:         owner,
		ResourceKind: types.KindApp,
		ResourceName: app.String(),
		Credential:   plaintext,
	})
	if err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(s.cfg.Backend.UpsertMCPOAuthCredential(ctx, owner, app, encrypted))
}

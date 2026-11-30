/*
 * Teleport
 * Copyright (C) 2023  Gravitational, Inc.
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

package auth

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-semver/semver"
	"github.com/google/uuid"
	"github.com/gravitational/trace"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	otlpcommonv1 "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/gravitational/teleport"
	"github.com/gravitational/teleport/api/client"
	"github.com/gravitational/teleport/api/client/proto"
	"github.com/gravitational/teleport/api/constants"
	apidefaults "github.com/gravitational/teleport/api/defaults"
	auditlogpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/auditlog/v1"
	headerv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/header/v1"
	identitycenterv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/identitycenter/v1"
	linuxdesktopv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/linuxdesktop/v1"
	mfav1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/mfa/v1"
	presencev1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/presence/v1"
	scopesv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/scopes/v1"
	"github.com/gravitational/teleport/api/metadata"
	"github.com/gravitational/teleport/api/mfa"
	apiscopes "github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/types"
	apievents "github.com/gravitational/teleport/api/types/events"
	"github.com/gravitational/teleport/api/types/wrappers"
	apiutils "github.com/gravitational/teleport/api/utils"
	"github.com/gravitational/teleport/api/utils/clientutils"
	"github.com/gravitational/teleport/api/utils/keys/hardwarekey"
	"github.com/gravitational/teleport/entitlements"
	"github.com/gravitational/teleport/lib/auth/authclient"
	"github.com/gravitational/teleport/lib/auth/clusterconfig/clusterconfigv1"
	"github.com/gravitational/teleport/lib/auth/internal/cert"
	sessionreq "github.com/gravitational/teleport/lib/auth/internal/session"
	"github.com/gravitational/teleport/lib/auth/moderation"
	"github.com/gravitational/teleport/lib/auth/okta"
	"github.com/gravitational/teleport/lib/authz"
	"github.com/gravitational/teleport/lib/defaults"
	dtauthz "github.com/gravitational/teleport/lib/devicetrust/authz"
	"github.com/gravitational/teleport/lib/events"
	"github.com/gravitational/teleport/lib/itertools/stream"
	"github.com/gravitational/teleport/lib/modules"
	"github.com/gravitational/teleport/lib/scopes"
	scopedaccess "github.com/gravitational/teleport/lib/scopes/access"
	"github.com/gravitational/teleport/lib/scopes/joining"
	"github.com/gravitational/teleport/lib/scopes/pinning"
	"github.com/gravitational/teleport/lib/services"
	"github.com/gravitational/teleport/lib/services/forproto"
	"github.com/gravitational/teleport/lib/services/local"
	"github.com/gravitational/teleport/lib/services/local/generic"
	"github.com/gravitational/teleport/lib/session"
	"github.com/gravitational/teleport/lib/tlsca"
	"github.com/gravitational/teleport/lib/utils"
	logutils "github.com/gravitational/teleport/lib/utils/log"
	"github.com/gravitational/teleport/lib/utils/set"
)

func errDynamicLabelsNotAllowed(resourceName string) error {
	return trace.AccessDenied("%s must not have dynamic labels", resourceName)
}

// serverBase holds the fields common to [ServerWithRoles] and [ScopedServerWithRoles].
type serverBase struct {
	authServer *Server
	alog       events.AuditLogSessionStreamer
}

// ServerWithRoles is a wrapper around auth service
// methods that focuses on authorizing every request
type ServerWithRoles struct {
	serverBase
	// context holds authorization context
	context authz.Context
}

// ScopedServerWithRoles is the equivalent of [ServerWithRoles] for APIs that support scoped callers.
// Like [ServerWithRoles], this type wraps the auth service and enforces authorization checks. Methods
// on ScopedServerWithRoles support scoped *and* unscoped callers. There are no APIs that *only* support
// scoped callers.
//
// NOTE: Many of the methods on this type are only partially migrated to support scopes. Some still invoke
// unscoped logic in [ServerWithRoles] when called by an unscoped identity. Others have carve-outs where the
// underlying unscoped access checker is unwrapped in order to leverage specific features not yet ported over
// to scopes.
type ScopedServerWithRoles struct {
	serverBase
	scopedContext *authz.ScopedContext
}

// ScopedServerWithRoles returns a ScopedServerWithRoles instance with a scoped authz context derived from
// this instance's unscoped authz context. Unscoped permissions can always be represented as if they were
// scoped permissions. This method may be useful if an unscoped API needs to leverage functionality that
// has already been ported to support scopes.
func (a *ServerWithRoles) ScopedServerWithRoles() *ScopedServerWithRoles {
	return &ScopedServerWithRoles{
		serverBase:    a.serverBase,
		scopedContext: authz.ScopedContextFromUnscopedContext(&a.context),
	}
}

// UnscopedServerWithRoles attempts to unwrap the underlying identity and authz context into an unscoped
// context and returns a ServerWithRoles if successful. This only succeeds if the calling identity is
// unscoped. Scoped permissions cannot be represented as if they were unscoped. This method may be useful
// if an API that has been partially ported over to support scoped callers still has substantive unscoped
// behavior which has no scoped equivalent. In that case, the unscoped logic can be conditionally invoked
// via this method if/when the caller is unscoped.
func (a *ScopedServerWithRoles) UnscopedServerWithRoles() (*ServerWithRoles, bool) {
	unscopedCtx, ok := a.scopedContext.UnscopedContext()
	if !ok {
		return nil, false
	}
	return &ServerWithRoles{
		serverBase: a.serverBase,
		context:    *unscopedCtx,
	}, true
}

// CloseContext is closed when the auth server shuts down
func (a *ServerWithRoles) CloseContext() context.Context {
	return a.ScopedServerWithRoles().CloseContext()
}

// CloseContext is closed when the auth server shuts down.
func (a *ScopedServerWithRoles) CloseContext() context.Context {
	return a.authServer.closeCtx
}

// actionForResource will determine if a user has access to the given resource. This call respects where clauses.
func (a *ServerWithRoles) actionForResource(resource types.Resource, kind string, verb string, extraVerbs ...string) error {
	sctx := &services.Context{User: a.context.User}
	if resource != nil {
		sctx.Resource = resource
	}
	return trace.Wrap(a.actionWithContext(sctx, kind, verb, extraVerbs...))
}

// actionWithContext will determine if a user has access given a services.Context. This call respects where clauses.
func (a *ServerWithRoles) actionWithContext(ctx *services.Context, resource string, verb string, extraVerbs ...string) error {
	var errs []error
	if err := a.context.Checker.CheckAccessToRule(ctx, apidefaults.Namespace, resource, verb); err != nil {
		errs = append(errs, err)
	}

	for _, verb := range extraVerbs {
		if err := a.context.Checker.CheckAccessToRule(ctx, apidefaults.Namespace, resource, verb); err != nil {
			errs = append(errs, err)
		}
	}

	return trace.NewAggregate(errs...)
}

// actionNamspace will determine if a user has access to the given verbs against the given resource kind in the given
// namespace.
func (a *ServerWithRoles) actionNamespace(namespace, resource string, verb string, extraVerbs ...string) error {
	var errs []error

	if err := a.context.Checker.CheckAccessToRule(&services.Context{User: a.context.User}, namespace, resource, verb); err != nil {
		errs = append(errs, err)
	}

	for _, verb := range extraVerbs {
		if err := a.context.Checker.CheckAccessToRule(&services.Context{User: a.context.User}, namespace, resource, verb); err != nil {
			errs = append(errs, err)
		}
	}

	return trace.NewAggregate(errs...)
}

func (a *ServerWithRoles) authorizeActionWithOrigin(resourceKind string, origin string) error {
	if origin == types.OriginConfigFile {
		return a.actionNamespace(apidefaults.Namespace, resourceKind, types.VerbUpdate, types.VerbCreate)
	}

	return a.actionNamespace(apidefaults.Namespace, resourceKind, types.VerbUpdate)
}

func (a *ServerWithRoles) authorizeAction(resource string, verb string, extraVerbs ...string) error {
	return a.actionNamespace(apidefaults.Namespace, resource, verb, extraVerbs...)
}

// currentUserAction is a special checker that allows certain actions for users
// even if they are not admins, e.g. update their own passwords,
// or generate certificates, otherwise it will require admin privileges
func (a *ServerWithRoles) currentUserAction(username string) error {
	if authz.IsCurrentUser(a.context, username) {
		return nil
	}
	return a.context.Checker.CheckAccessToRule(&services.Context{User: a.context.User},
		apidefaults.Namespace, types.KindUser, types.VerbCreate)
}

// scopedCurrentUserAction checks whether username matches the current scoped identity.
func (a *ScopedServerWithRoles) scopedCurrentUserAction(username string) error {
	if unscoped, ok := a.UnscopedServerWithRoles(); ok {
		// unscoped current user action is substantively different because it provides an exception
		// that allows global admins to also benefit from the "current user" exception, something which
		// does not currently have a scoped equivalent.
		return unscoped.currentUserAction(username)
	}
	if authz.ScopedIsCurrentUser(a.scopedContext, username) {
		return nil
	}
	return trace.AccessDenied("access denied")
}

// authConnectorAction is a special checker that grants access to auth
// connectors. It first checks if you have access to the specific connector.
// If not, it checks if the requester has the meta KindAuthConnector access
// (which grants access to all connectors).
func (a *ServerWithRoles) authConnectorAction(resource string, verb string) error {
	if err := a.context.Checker.CheckAccessToRule(&services.Context{User: a.context.User}, apidefaults.Namespace, resource, verb); err != nil {
		if err := a.context.Checker.CheckAccessToRule(&services.Context{User: a.context.User}, apidefaults.Namespace, types.KindAuthConnector, verb); err != nil {
			return trace.Wrap(err)
		}
	}
	return nil
}

// identityCenterAction is a special checker that grants access to Identity Center
// resources. In order to simplify the writing of role condition statements, the
// various Identity Center resources are bundled up under an umbrella
// `KindIdentityCenter` resource kind. This means that if access to the target
// resource is not explicitly denied, then the user has a second chance to get
// access via the generic resource kind.
func (a *ServerWithRoles) identityCenterAction(namespace string, resource string, verb string, extraVerbs ...string) error {
	err := a.actionNamespace(namespace, resource, verb, extraVerbs...)
	if err == nil || services.IsAccessExplicitlyDenied(err) {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.actionNamespace(namespace, types.KindIdentityCenter, verb, extraVerbs...))
}

// actionForListWithCondition extracts a restrictive filter condition to be
// added to a list query after a simple resource check fails.
func (a *ServerWithRoles) actionForListWithCondition(ctx context.Context, resource, identifier string) (*utils.ToFieldsConditionConfig, error) {
	origErr := a.authorizeAction(resource, types.VerbList)
	if origErr == nil || !trace.IsAccessDenied(origErr) {
		return nil, trace.Wrap(origErr)
	}
	svcCtx := &services.Context{User: a.context.User}
	cond, err := a.context.Checker.ExtractConditionForIdentifier(svcCtx, apidefaults.Namespace, resource, types.VerbList, identifier)
	if trace.IsAccessDenied(err) {
		a.authServer.logger.InfoContext(ctx, "Access to list resource denied",
			"error", err,
			"resource", resource,
		)
		// Return the original AccessDenied to avoid leaking information.
		return nil, trace.Wrap(origErr)
	}
	return &utils.ToFieldsConditionConfig{
		CanView: func(ef utils.Fields) bool {
			au, err := events.FromEventFields(events.EventFields(ef))
			if err != nil {
				slog.WarnContext(ctx, "Failed to convert event fields", "error", err)
				return false
			}
			canViewCtx := services.Context{User: a.context.User}
			canViewCtx.ExtendWithSessionEnd(au, a.context.Checker)
			return services.CanViewResourceFunc(&canViewCtx)()()
		},
		Expr: cond,
	}, trace.Wrap(err)
}

// actionWithExtendedContext performs an additional RBAC check with extended
// rule context after a simple resource check fails.
func (a *ServerWithRoles) actionWithExtendedContext(ctx context.Context, kind, verb string, extendContext func(*services.Context) error) error {
	ruleCtx := &services.Context{User: a.context.User}
	origErr := a.context.Checker.CheckAccessToRule(ruleCtx, apidefaults.Namespace, kind, verb)
	if origErr == nil || !trace.IsAccessDenied(origErr) {
		return trace.Wrap(origErr)
	}
	if err := extendContext(ruleCtx); err != nil {
		a.authServer.logger.WarnContext(ctx, "Failed to extend context for second RBAC check", "error", err)
		// Return the original AccessDenied to avoid leaking information.
		return trace.Wrap(origErr)
	}
	return trace.Wrap(a.context.Checker.CheckAccessToRule(ruleCtx, apidefaults.Namespace, kind, verb))
}

// actionForKindSession is a special checker that grants access to session
// recordings. It can allow access to a specific recording based on the
// `where` section of the user's access rule for kind `session`.
func (a *ServerWithRoles) actionForKindSession(ctx context.Context, sid session.ID) error {
	extendContext := func(servicesCtx *services.Context) error {
		sessionEnd, err := a.findSessionEndEvent(ctx, sid)
		if err != nil {
			return trace.Wrap(err)
		}
		servicesCtx.ExtendWithSessionEnd(sessionEnd, a.context.Checker)
		return nil
	}

	// Fast pre-check: if no role even mentions KindSession/VerbRead, skip the
	// more expensive predicate evaluation below.
	if err := a.context.Checker.GuessIfAccessIsPossible(
		&services.Context{User: a.context.User},
		apidefaults.Namespace, types.KindSession, types.VerbRead,
	); err != nil {
		return trace.Wrap(err)
	}

	// First try a simple check without the extended context.
	if err := a.actionWithContext(&services.Context{User: a.context.User}, types.KindSession, types.VerbRead); err == nil {
		return nil
	} else if !trace.IsAccessDenied(err) {
		// If the error is something other than AccessDenied, return it.
		return trace.Wrap(err)
	}

	return trace.Wrap(a.actionWithExtendedContext(ctx, types.KindSession, types.VerbRead, extendContext))
}

// localServerAction returns an access denied error if the role is not one of the builtin server roles.
func (a *ServerWithRoles) localServerAction() error {
	role, ok := a.context.Identity.(authz.BuiltinRole)
	if !ok || !role.IsServer() {
		return trace.AccessDenied("this request can be only executed by a teleport built-in server")
	}
	return nil
}

// remoteServerAction returns an access denied error if the role is not one of the remote builtin server roles.
func (a *ServerWithRoles) remoteServerAction() error {
	role, ok := a.context.UnmappedIdentity.(authz.RemoteBuiltinRole)
	if !ok || !role.IsRemoteServer() {
		return trace.AccessDenied("this request can be only executed by a teleport remote server")
	}
	return nil
}

// isLocalOrRemoteServerAction returns true if the role is one of the builtin server roles (local or remote).
func (a *ServerWithRoles) isLocalOrRemoteServerAction() bool {
	errLocal := a.localServerAction()
	errRemote := a.remoteServerAction()
	return errLocal == nil || errRemote == nil
}

// hasBuiltinRole checks that the attached identity is a builtin role and
// whether any of the given roles match the role set.
func (a *ServerWithRoles) hasBuiltinRole(roles ...types.SystemRole) bool {
	for _, role := range roles {
		if authz.HasBuiltinRole(a.context, string(role)) {
			return true
		}
	}
	return false
}

// HasRemoteBuiltinRole checks if the identity is a remote builtin role with the
// matching name.
func HasRemoteBuiltinRole(authContext authz.Context, name string) bool {
	if _, ok := authContext.UnmappedIdentity.(authz.RemoteBuiltinRole); !ok {
		return false
	}
	if !authContext.Checker.HasRole(name) {
		return false
	}
	return true
}

// hasRemoteBuiltinRole checks if the identity is a remote builtin role and the
// name matches.
func (a *ServerWithRoles) hasRemoteBuiltinRole(name string) bool {
	return HasRemoteBuiltinRole(a.context, name)
}

// CreateSessionTracker creates a tracker resource for an active session.
func (a *ScopedServerWithRoles) CreateSessionTracker(ctx context.Context, tracker types.SessionTracker) (types.SessionTracker, error) {
	if _, isServer := getLocalServerID(a.scopedContext.Identity); !isServer {
		return nil, trace.AccessDenied("this request can be only executed by a teleport built-in server")
	}
	tracker, err := a.authServer.CreateSessionTracker(ctx, tracker)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return tracker, nil
}

func (a *ServerWithRoles) filterSessionTracker(joinerRoles []types.Role, tracker types.SessionTracker, verb string) bool {
	// Apply RFD 45 RBAC rules to the session if it's SSH.
	// This is a bit of a hack. It converts to the old legacy format
	// which we don't have all data for, luckily the fields we don't have aren't made available
	// to the RBAC filter anyway.
	if tracker.GetSessionKind() == types.SSHSessionKind {
		ruleCtx := &services.Context{User: a.context.User}
		ruleCtx.SSHSession = &session.Session{
			Kind:           tracker.GetSessionKind(),
			ID:             session.ID(tracker.GetSessionID()),
			Namespace:      apidefaults.Namespace,
			Login:          tracker.GetLogin(),
			Created:        tracker.GetCreated(),
			LastActive:     a.authServer.GetClock().Now(),
			ServerID:       tracker.GetAddress(),
			ServerAddr:     tracker.GetAddress(),
			ServerHostname: tracker.GetHostname(),
			ClusterName:    tracker.GetClusterName(),
		}

		for _, participant := range tracker.GetParticipants() {
			// We only need to fill in User and cluster here since other fields get discarded anyway.
			ruleCtx.SSHSession.Parties = append(ruleCtx.SSHSession.Parties, session.Party{
				User:    participant.User,
				Cluster: participant.Cluster,
			})
		}

		// Skip past it if there's a deny rule in place blocking access.
		if err := a.context.Checker.CheckAccessToRule(ruleCtx, apidefaults.Namespace, types.KindSSHSession, verb); err != nil {
			return false
		}
	}

	ruleCtx := &services.Context{User: a.context.User, SessionTracker: tracker}
	if a.context.Checker.CheckAccessToRule(ruleCtx, apidefaults.Namespace, types.KindSessionTracker, types.VerbList) == nil {
		return true
	}

	evaluator := moderation.NewSessionAccessEvaluator(tracker.GetHostPolicySets(), tracker.GetSessionKind(), tracker.GetHostUser())
	modes := evaluator.CanJoin(moderation.SessionAccessContext{Username: a.context.User.GetName(), Roles: joinerRoles})
	return len(modes) != 0
}

const (
	forwardedTag = "teleport.forwarded.for"
)

// Export forwards OTLP traces to the upstream collector configured in the tracing service. This allows for
// tsh, tctl, etc to be able to export traces without having to know how to connect to the upstream collector
// for the cluster.
//
// All spans received will have a `teleport.forwarded.for` attribute added to them with the value being one of
// two things depending on the role of the forwarder:
//  1. User forwarded: `teleport.forwarded.for: alice`
//  2. Instance forwarded: `teleport.forwarded.for: Proxy.clustername:Proxy,Node,Instance`
//
// This allows upstream consumers of the spans to be able to identify forwarded spans and act on them accordingly.
func (a *ServerWithRoles) Export(ctx context.Context, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	var sb strings.Builder

	sb.WriteString(a.context.User.GetName())

	// if forwarded on behalf of a Teleport service add its system roles
	if role, ok := a.context.Identity.(authz.BuiltinRole); ok {
		sb.WriteRune(':')
		sb.WriteString(role.Role.String())
		if len(role.AdditionalSystemRoles) > 0 {
			sb.WriteRune(',')
			sb.WriteString(role.AdditionalSystemRoles.String())
		}
	}

	// the forwarded attribute to add
	value := &otlpcommonv1.KeyValue{
		Key: forwardedTag,
		Value: &otlpcommonv1.AnyValue{
			Value: &otlpcommonv1.AnyValue_StringValue{
				StringValue: sb.String(),
			},
		},
	}

	// returns the index at which the attribute with
	// the forwardedTag key exists, -1 if not found
	tagIndex := func(attrs []*otlpcommonv1.KeyValue) int {
		for i, attr := range attrs {
			if attr.Key == forwardedTag {
				return i
			}
		}

		return -1
	}

	for _, resourceSpans := range req.ResourceSpans {
		// if there is a resource, tag it with the
		// forwarded attribute instead of each of tagging
		// each span
		if resourceSpans.Resource != nil {
			if index := tagIndex(resourceSpans.Resource.Attributes); index != -1 {
				resourceSpans.Resource.Attributes[index] = value
			} else {
				resourceSpans.Resource.Attributes = append(resourceSpans.Resource.Attributes, value)
			}

			// override any span attributes with a forwarded tag,
			// but we don't need to add one if the span isn't already
			// tagged since we just tagged the resource
			for _, scopeSpans := range resourceSpans.ScopeSpans {
				for _, span := range scopeSpans.Spans {
					if index := tagIndex(span.Attributes); index != -1 {
						span.Attributes[index] = value
					}
				}
			}

			continue
		}

		// there was no resource, so we must now tag all the
		// individual spans with the forwarded tag
		for _, scopeSpans := range resourceSpans.ScopeSpans {
			for _, span := range scopeSpans.Spans {
				if index := tagIndex(span.Attributes); index != -1 {
					span.Attributes[index] = value
				} else {
					span.Attributes = append(span.Attributes, value)
				}
			}
		}
	}

	if err := a.authServer.traceClient.UploadTraces(ctx, req.ResourceSpans); err != nil {
		return &collectortracev1.ExportTraceServiceResponse{}, trace.Wrap(err)
	}

	return &collectortracev1.ExportTraceServiceResponse{}, nil
}

// GetSessionTracker returns the current state of a session tracker for an active session.
func (a *ServerWithRoles) GetSessionTracker(ctx context.Context, sessionID string) (types.SessionTracker, error) {
	tracker, err := a.authServer.GetSessionTracker(ctx, sessionID)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.localServerAction(); err == nil {
		return tracker, nil
	}

	user := a.context.User
	joinerRoles, err := services.FetchRolesForUser(user, a.authServer)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	ok := a.filterSessionTracker(joinerRoles, tracker, types.VerbRead)
	if !ok {
		return nil, trace.NotFound("session %v not found", sessionID)
	}

	return tracker, nil
}

// GetActiveSessionTrackers returns a list of active session trackers.
func (a *ServerWithRoles) GetActiveSessionTrackers(ctx context.Context) ([]types.SessionTracker, error) {
	sessions, err := a.authServer.GetActiveSessionTrackers(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.localServerAction(); err == nil {
		return sessions, nil
	}

	var filteredSessions []types.SessionTracker
	user := a.context.User
	joinerRoles, err := services.FetchRolesForUser(user, a.authServer)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	for _, sess := range sessions {
		ok := a.filterSessionTracker(joinerRoles, sess, types.VerbList)
		if ok {
			filteredSessions = append(filteredSessions, sess)
		}
	}

	return filteredSessions, nil
}

// GetActiveSessionTrackersWithFilter returns a list of active sessions filtered by a filter.
func (a *ServerWithRoles) GetActiveSessionTrackersWithFilter(ctx context.Context, filter *types.SessionTrackerFilter) ([]types.SessionTracker, error) {
	sessions, err := a.authServer.GetActiveSessionTrackersWithFilter(ctx, filter)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.localServerAction(); err == nil {
		return sessions, nil
	}

	var filteredSessions []types.SessionTracker
	user := a.context.User
	joinerRoles, err := services.FetchRolesForUser(user, a.authServer)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	for _, sess := range sessions {
		ok := a.filterSessionTracker(joinerRoles, sess, types.VerbList)
		if ok {
			filteredSessions = append(filteredSessions, sess)
		}
	}

	return filteredSessions, nil
}

// RemoveSessionTracker removes a tracker resource for an active session.
func (a *ServerWithRoles) RemoveSessionTracker(ctx context.Context, sessionID string) error {
	if err := a.localServerAction(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.RemoveSessionTracker(ctx, sessionID)
}

// UpdateSessionTracker updates a tracker resource for an active session.
func (a *ScopedServerWithRoles) UpdateSessionTracker(ctx context.Context, req *proto.UpdateSessionTrackerRequest) error {
	if _, isServer := getLocalServerID(a.scopedContext.Identity); !isServer {
		return trace.AccessDenied("this request can be only executed by a teleport built-in server")
	}
	return a.authServer.UpdateSessionTracker(ctx, req)
}

// AuthenticateWebUser authenticates web user, creates and returns a web session
// in case authentication is successful
func (a *ServerWithRoles) AuthenticateWebUser(ctx context.Context, req authclient.AuthenticateUserRequest) (types.WebSession, error) {
	// authentication request has its own authentication, however this limits the requests
	// types to proxies to make it harder to break
	if !a.hasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}
	return a.authServer.AuthenticateWebUser(ctx, req)
}

// AuthenticateSSHUser authenticates SSH console user, creates and  returns a pair of signed TLS and SSH
// short lived certificates as a result
func (a *ServerWithRoles) AuthenticateSSHUser(ctx context.Context, req authclient.AuthenticateSSHRequest) (*authclient.CLILoginResponse, error) {
	// authentication request has its own authentication, however this limits the requests
	// types to proxies to make it harder to break
	if !a.hasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}
	return a.authServer.AuthenticateSSHUser(ctx, req)
}

// GenerateOpenSSHCert signs a SSH certificate that can be used
// to connect to Agentless nodes.
func (a *ServerWithRoles) GenerateOpenSSHCert(ctx context.Context, req *proto.OpenSSHCertRequest) (*proto.OpenSSHCert, error) {
	// this limits the requests types to proxies to make it harder to break
	if !a.hasBuiltinRole(types.RoleProxy) && !a.hasRemoteBuiltinRole(string(types.RoleRemoteProxy)) {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}
	return a.authServer.GenerateOpenSSHCert(ctx, req)
}

// CompareAndSwapCertAuthority updates existing cert authority if the existing cert authority
// value matches the value stored in the backend.
func (a *ServerWithRoles) CompareAndSwapCertAuthority(new, existing types.CertAuthority) error {
	if err := a.authorizeAction(types.KindCertAuthority, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.CompareAndSwapCertAuthority(new, existing)
}

func (a *ServerWithRoles) GetDomainName(ctx context.Context) (string, error) {
	// anyone can read it, no harm in that
	return a.authServer.GetDomainName()
}

// GetClusterCACert returns the PEM-encoded TLS certs for the local cluster
// without signing keys. If the cluster has multiple TLS certs, they will all
// be concatenated.
func (a *ScopedServerWithRoles) GetClusterCACert(ctx context.Context) (*proto.GetClusterCACertResponse, error) {
	return a.authServer.GetClusterCACert(ctx)
}

// GenerateHostCerts generates new host certificates (signed
// by the host certificate authority) for a node.
func (a *ScopedServerWithRoles) GenerateHostCerts(ctx context.Context, req *proto.HostCertsRequest) (*proto.Certs, error) {
	clusterName, err := a.authServer.GetDomainName()
	if err != nil {
		return nil, trace.Wrap(err)
	}

	var existingRoles []string
	var serverFQDN string
	switch role := a.scopedContext.Identity.(type) {
	case authz.ScopedBuiltinRole:
		serverFQDN = role.ServerFQDN
		existingRoles = role.ScopePin.GetSystemRoles().GetAdditional()
	case authz.BuiltinRole:
		serverFQDN = a.scopedContext.User.GetName()
		existingRoles = a.scopedContext.User.GetRoles()
	default:
		return nil, trace.AccessDenied("cannot generate host cert as non-builtin role")
	}

	// serverFQDN is hostID + cluster name, so make sure server requests new keys for itself
	if serverFQDN != utils.HostFQDN(req.HostID, clusterName) {
		return nil, trace.AccessDenied("server FQDN mismatch %q and %q", serverFQDN, utils.HostFQDN(req.HostID, clusterName))
	}

	if req.Role == types.RoleInstance {
		if err := a.checkAdditionalSystemRoles(ctx, req); err != nil {
			return nil, trace.Wrap(err)
		}
	} else {
		if len(req.SystemRoles) != 0 {
			return nil, trace.AccessDenied("additional system role encoding not supported for certs of type %q", req.Role)
		}
	}

	existingServerRoles, err := types.NewTeleportRoles(existingRoles)
	if err != nil {
		return nil, trace.Wrap(err, "parsing existing server roles")
	}

	// prohibit privilege escalations through role changes (except the instance cert exception, handled above).
	if !a.scopedContext.HasBuiltinRole(req.Role) && req.Role != types.RoleInstance {
		return nil, trace.AccessDenied(
			"roles do not match: %v and %v",
			existingServerRoles,
			req.Role,
		)
	}
	identity := a.scopedContext.Identity.GetIdentity()
	return a.authServer.GenerateHostCerts(ctx, HostCertsParams{
		Req:                req,
		AgentScope:         identity.GetAgentScope(),
		ImmutableLabelHash: identity.ImmutableLabelHash,
		JoinToken:          identity.JoinToken,
	})
}

// checkAdditionalSystemRoles verifies additional system roles in host cert request.
func (a *ScopedServerWithRoles) checkAdditionalSystemRoles(ctx context.Context, req *proto.HostCertsRequest) error {
	// ensure requesting cert's primary role is a server role.
	_, isServer := getLocalServerID(a.scopedContext.Identity)
	if !isServer {
		return trace.AccessDenied("additional system roles can only be claimed by a teleport built-in server")
	}

	// check that additional system roles are theoretically valid (distinct from permissibility, which
	// is checked in the following loop).
	for _, r := range req.SystemRoles {
		if !r.IsValid() {
			return trace.AccessDenied("additional system role %+q cannot be applied (not a valid system role)", r)
		}
		if !r.IsLocalService() {
			return trace.AccessDenied("additional system role %+q cannot be applied (not a builtin service role)", r)
		}
	}

	// load system role assertions if relevant
	var assertions proto.SystemRoleAssertionSet
	var err error
	if req.SystemRoleAssertionID != "" {
		assertions, err = a.authServer.GetSystemRoleAssertions(ctx, req.HostID, req.SystemRoleAssertionID)
		if err != nil {
			// include this error in the logs, since it might be indicative of a bug if it occurs outside of the context
			// of a general backend outage.
			a.authServer.logger.WarnContext(ctx, "Failed to load system role assertion set for instance",
				"system_role_assertion", req.SystemRoleAssertionID,
				"instance", req.HostID,
				"error", err,
			)
			return trace.AccessDenied("failed to load system role assertion set with ID %+q", req.SystemRoleAssertionID)
		}
	}

	// check if additional system roles are permissible
Outer:
	for _, requestedRole := range req.SystemRoles {
		if a.scopedContext.HasBuiltinRole(requestedRole) {
			// instance is already known to hold this role
			continue Outer
		}

		for _, assertedRole := range assertions.SystemRoles {
			if requestedRole == assertedRole {
				// instance recently demonstrated that it holds this role
				continue Outer
			}
		}

		return trace.AccessDenied("additional system role %+q cannot be applied (not authorized)", requestedRole)
	}

	return nil
}

// AssertSystemRole is used by agents to prove that they have a given system role when their credentials
// originate from multiple separate join tokens so that they can be issued an instance certificate that
// encompasses all of their capabilities. This method will be deprecated once we have a more comprehensive
// model for join token joining/replacement.
func (a *ServerWithRoles) AssertSystemRole(ctx context.Context, req proto.SystemRoleAssertion) error {
	role, ok := a.context.Identity.(authz.BuiltinRole)
	if !ok || !role.IsServer() {
		return trace.AccessDenied("system role assertions can only be executed by a teleport built-in server")
	}

	if req.ServerID != role.GetServerID() {
		return trace.AccessDenied("system role assertions do not support impersonation (%q -> %q)", role.GetServerID(), req.ServerID)
	}

	if !a.hasBuiltinRole(req.SystemRole) {
		return trace.AccessDenied("cannot assert unheld system role %q", req.SystemRole)
	}

	if !req.SystemRole.IsLocalService() {
		return trace.AccessDenied("cannot assert non-service system role %q", req.SystemRole)
	}

	return a.authServer.AssertSystemRole(ctx, req)
}

// RegisterInventoryControlStream handles the upstream half of the control stream handshake, then passes the control stream to
// the auth server's main control logic. We also return the post-auth hello message back up to the grpcserver layer in order to
// use it for metrics purposes.
func (a *ScopedServerWithRoles) RegisterInventoryControlStream(ics client.UpstreamInventoryControlStream) (*proto.UpstreamInventoryHello, error) {
	// Ensure that caller is a teleport server
	serverID, isBuiltinServer := getLocalServerID(a.scopedContext.Identity)
	if !isBuiltinServer {
		return nil, trace.AccessDenied("inventory control streams can only be created by a teleport built-in server")
	}

	// wait for upstream hello
	var hello *proto.UpstreamInventoryHello
	select {
	case msg := <-ics.Recv():
		switch m := msg.(type) {
		case *proto.UpstreamInventoryHello:
			hello = m
		default:
			return nil, trace.BadParameter("expected upstream hello, got: %T", m)
		}
	case <-ics.Done():
		return nil, trace.Wrap(ics.Error())
	case <-a.CloseContext().Done():
		return nil, trace.Errorf("auth server shutdown")
	}

	// verify that server is creating stream on behalf of itself.
	if hello.GetServerID() != serverID {
		return nil, trace.AccessDenied("control streams do not support impersonation (%q -> %q)", serverID, hello.GetServerID())
	}

	// in order to reduce sensitivity to downgrades/misconfigurations, we simply filter out
	// services that are unrecognized or unauthorized, rather than rejecting hellos that claim them.
	var filteredServices []string
	for _, service := range hello.GetServices() {
		if !a.scopedContext.HasBuiltinRole(types.SystemRole(service)) {
			a.authServer.logger.WarnContext(a.CloseContext(), "Omitting unknown or unauthorized service for instance control stream",
				"omitted_service", service,
				"instance", serverID,
			)
			continue
		}
		filteredServices = append(filteredServices, service)
	}

	hello.SetServices(filteredServices)

	// If the hello message's scope is non-empty, we can verify that it matches the authenticated
	// scope in the identity. Otherwise, in order to support agents unaware of scopes, we fall back
	// to the authenticated identity's scope.
	agentScope := a.scopedContext.Identity.GetIdentity().GetAgentScope()
	if hello.GetScope() != "" && hello.GetScope() != agentScope {
		return nil, trace.AccessDenied("provided scope %q does not match agent identity %q", hello.GetScope(), agentScope)
	}
	hello.SetScope(agentScope)
	labelHash := a.scopedContext.Identity.GetIdentity().ImmutableLabelHash
	if labels := hello.GetImmutableLabels(); labels != nil || labelHash != "" {
		if !joining.VerifyImmutableLabelsHash(labels, labelHash) {
			return nil, trace.AccessDenied("immutable labels do not match their agent identity")
		}
	}
	return hello, a.authServer.RegisterInventoryControlStream(ics, hello)
}

func (a *ServerWithRoles) GetInventoryStatus(ctx context.Context, req *proto.InventoryStatusRequest) (*proto.InventoryStatusSummary, error) {
	if err := a.authorizeAction(types.KindInstance, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	if req.GetConnected() {
		if !a.hasBuiltinRole(types.RoleAdmin) {
			return nil, trace.AccessDenied("requires local tctl, try using 'tctl inventory ls' instead")
		}
	}
	return a.authServer.GetInventoryStatus(ctx, req)
}

// GetInventoryConnectedServiceCounts returns the counts of each connected service seen in the inventory.
func (a *ServerWithRoles) GetInventoryConnectedServiceCounts() (proto.InventoryConnectedServiceCounts, error) {
	// TODO(fspmarshall): switch this to being scoped to instance:read once we have a sane remote version of
	// this method. for now we're leaving it as requiring local admin because the returned value is basically
	// nonsense if you aren't connected locally.
	if !a.hasBuiltinRole(types.RoleAdmin) {
		return proto.InventoryConnectedServiceCounts{}, trace.AccessDenied("requires builtin admin role")
	}
	return a.authServer.GetInventoryConnectedServiceCounts(), nil
}

func (a *ServerWithRoles) PingInventory(ctx context.Context, req proto.InventoryPingRequest) (proto.InventoryPingResponse, error) {
	// this is scoped to admin-only not because we don't have appropriate rbac, but because this method doesn't function
	// as expected if you aren't connected locally.
	if !a.hasBuiltinRole(types.RoleAdmin) {
		return proto.InventoryPingResponse{}, trace.AccessDenied("requires builtin admin role")
	}
	return a.authServer.PingInventory(ctx, req)
}

func (a *ScopedServerWithRoles) GetInstances(ctx context.Context, filter types.InstanceFilter) stream.Stream[types.Instance] {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(
		&ruleCtx,
		types.KindInstance,
		scopedaccess.Read,
		scopedaccess.List,
	); err != nil {
		return stream.Fail[types.Instance](trace.Wrap(err))
	}

	if err := scopes.ValidateFilter(filter.ScopeFilter.ToProto()); err != nil {
		return stream.Fail[types.Instance](trace.Wrap(err))
	}

	filter.ScopeFilter = types.ScopeFilterFromProto(a.scopedContext.CheckerContext.ResolveScopeFilter(filter.ScopeFilter.ToProto()))

	return stream.FilterMap(a.authServer.GetInstances(ctx, filter),
		func(i types.Instance) (types.Instance, bool) {
			_, err := a.scopedContext.CheckerContext.Decision(ctx, i.GetScope(), func(sac *services.ScopedAccessChecker) error {
				return sac.CheckAccessToRules(&ruleCtx, types.KindInstance, scopedaccess.Read, scopedaccess.List)

			})
			return i, err == nil
		})
}

func (a *ServerWithRoles) GetClusterAlerts(ctx context.Context, query types.GetClusterAlertsRequest) ([]types.ClusterAlert, error) {
	// unauthenticated clients can never check for alerts. we don't normally explicitly
	// check for this kind of thing, but since alerts use an unusual access-control
	// pattern, explicitly rejecting the nop role makes things easier.
	if authz.HasUnauthenticatedRole(a.context, string(types.RoleNop)) {
		return nil, trace.AccessDenied("alerts not available to unauthenticated clients")
	}

	alerts, err := a.authServer.GetClusterAlerts(ctx, query)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	var acks []types.AlertAcknowledgement
	if !query.WithAcknowledged {
		// load acks so that we can filter out acknowledged alerts
		acks, err = a.authServer.GetAlertAcks(ctx)
		if err != nil {
			// we don't fail here since users are allowed to see acknowledged alerts, acks
			// are intended only as a tool for reducing noise.
			a.authServer.logger.WarnContext(ctx, "Failed to load alert acks", "error", err)
		}
	}

	// by default we only show alerts whose labels specify that a given user should see them, but users
	// with permissions to view all resources of kind 'cluster_alert' can opt into viewing all alerts
	// regardless of labels for management/debug purposes.
	var resourceLevelPermit bool
	if query.WithUntargeted && a.authorizeAction(types.KindClusterAlert, types.VerbRead, types.VerbList) == nil {
		resourceLevelPermit = true
	}

	// filter alerts by acks and teleport.internal 'permit' labels to determine whether the alert
	// was intended to be visible to the calling user.
	filtered := alerts[:0]
Outer:
	for _, alert := range alerts {
		// skip acknowledged alerts
		for _, ack := range acks {
			if ack.AlertID == alert.Metadata.Name {
				continue Outer
			}
		}

		// remaining checks in this loop are evaluating per-alert access, so short-circuit
		// if we are going off of resource-level permissions for this query.
		if resourceLevelPermit {
			filtered = append(filtered, alert)
			continue Outer
		}

		if alert.Metadata.Labels[types.AlertPermitAll] == "yes" {
			// alert may be shown to all authenticated users
			filtered = append(filtered, alert)
			continue Outer
		}

		// the verb-permit label permits users to view an alert if they hold
		// one of the specified <resource>:<verb> pairs (e.g. `node:list|token:create`
		// would be satisfied by either a user that can list nodes *or* create tokens).
	Verbs:
		for s := range strings.SplitSeq(alert.Metadata.Labels[types.AlertVerbPermit], "|") {
			rv := strings.Split(s, ":")
			if len(rv) != 2 {
				continue Verbs
			}

			if a.authorizeAction(rv[0], rv[1]) == nil {
				// user holds at least one of the resource:verb pairs specified by
				// the verb-permit label.
				filtered = append(filtered, alert)
				continue Outer
			}
		}
	}
	alerts = filtered

	if !query.WithSuperseded {
		// aggregate supersede directives and filter. we do this as a separate filter
		// step since we only obey supersede relationships within the set of
		// visible alerts (i.e. an alert that isn't visible cannot supersede an alert
		// that is visible).

		sups := make(map[string]types.AlertSeverity)

		for _, alert := range alerts {
			for id := range strings.SplitSeq(alert.Metadata.Labels[types.AlertSupersedes], ",") {
				if sups[id] < alert.Spec.Severity {
					sups[id] = alert.Spec.Severity
				}
			}
		}

		filtered = alerts[:0]
		for _, alert := range alerts {
			if sups[alert.Metadata.Name] > alert.Spec.Severity {
				continue
			}
			filtered = append(filtered, alert)
		}
		alerts = filtered
	}

	return alerts, nil
}

func (a *ServerWithRoles) UpsertClusterAlert(ctx context.Context, alert types.ClusterAlert) error {
	if err := a.authorizeAction(types.KindClusterAlert, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.UpsertClusterAlert(ctx, alert)
}

func (a *ServerWithRoles) DeleteClusterAlert(ctx context.Context, alertID string) error {
	if err := a.authorizeAction(types.KindClusterAlert, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteClusterAlert(ctx, alertID)
}

func (a *ServerWithRoles) CreateAlertAck(ctx context.Context, ack types.AlertAcknowledgement) error {
	// we treat alert acks as an extension of the cluster alert resource rather than its own resource
	if err := a.authorizeAction(types.KindClusterAlert, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.CreateAlertAck(ctx, ack)
}

func (a *ServerWithRoles) GetAlertAcks(ctx context.Context) ([]types.AlertAcknowledgement, error) {
	// we treat alert acks as an extension of the cluster alert resource rather than its own resource.
	if err := a.authorizeAction(types.KindClusterAlert, types.VerbRead, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetAlertAcks(ctx)
}

func (a *ServerWithRoles) ClearAlertAcks(ctx context.Context, req proto.ClearAlertAcksRequest) error {
	// we treat alert acks as an extension of the cluster alert resource rather than its own resource
	if err := a.authorizeAction(types.KindClusterAlert, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.ClearAlertAcks(ctx, req)
}

// GetNodes returns all registered SSH servers
// that the calling identity has permissions to view.
func (a *ScopedServerWithRoles) GetNodes(ctx context.Context, namespace string) ([]types.Server, error) {
	servers, err := a.authServer.GetNodes(ctx, namespace)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	ruleCtx := a.scopedContext.RuleContext()

	var filtered []types.Server
	for _, server := range servers {
		_, err := a.scopedContext.CheckerContext.Decision(ctx, server.GetScope(), func(checker *services.ScopedAccessChecker) error {
			if err := checker.CheckAccessToRules(&ruleCtx, types.KindNode, scopedaccess.Read, scopedaccess.List); err != nil {
				return trace.Wrap(err)
			}
			return checker.SSH().CanAccessSSHServer(server)
		})
		if err != nil && !trace.IsAccessDenied(err) {
			return nil, trace.Wrap(err)
		} else if err == nil {
			filtered = append(filtered, server)
		}
	}

	return filtered, nil
}

func (a *ScopedServerWithRoles) UpsertNode(ctx context.Context, s types.Server) (*types.KeepAlive, error) {
	agentOwned := a.scopedContext.AgentOwnedResourceAction(
		s.GetScope(),
		s.GetName(),
		types.RoleNode,
	) == nil
	ruleCtx := a.scopedContext.RuleContext()

	// Note: UpsertNode doesn't allow any namespaces but "default".
	// The Decision API only checks on the default namespace.
	if _, err := a.scopedContext.CheckerContext.Decision(ctx, s.GetScope(), func(checker *services.ScopedAccessChecker) error {
		// The OpenSSH registration join flow uses direct UpsertNode rather than
		// a control stream, so RoleNode needs permission to self-upsert.
		if agentOwned {
			return nil
		}
		return checker.CheckAccessToRules(&ruleCtx, types.KindNode, scopedaccess.Create, scopedaccess.Update)
	}); err != nil {
		return nil, trace.Wrap(err)
	}

	agentScope := a.scopedContext.Identity.GetIdentity().GetAgentScope()
	if nodeScope := s.GetScope(); agentScope != "" {
		if apiscopes.Compare(nodeScope, agentScope) != apiscopes.Equivalent {
			return nil, trace.AccessDenied("node scope %+q does not match agent identity scope %+q", nodeScope, agentScope)
		}
	}

	if !agentOwned && s.HasCmdLabels() {
		return nil, trace.Wrap(errDynamicLabelsNotAllowed("node"))
	}

	return a.authServer.UpsertNode(ctx, s)
}

// KeepAliveServer updates expiry time of a server resource.
func (a *ServerWithRoles) KeepAliveServer(ctx context.Context, handle types.KeepAlive) error {
	scopedServer := a.ScopedServerWithRoles()
	switch handle.GetType() {
	// TODO(wethreetrees): DELETE IN 20 - all supported agents will be using HeartbeatV2
	case constants.KeepAliveWindowsDesktopService:
		if err := scopedServer.scopedContext.AgentOwnedResourceAction("", handle.Name, types.RoleWindowsDesktop); err != nil {
			return trace.Wrap(err)
		}
	case constants.KeepAliveDatabaseService:
		if err := scopedServer.scopedContext.AgentOwnedResourceAction("", handle.Name, types.RoleDatabase); err != nil {
			return trace.Wrap(err)
		}
	default:
		// Node/App/Database/Kube keepalives were a HeartbeatV1 mechanism; all v18+ agents use HeartbeatV2.
		return trace.BadParameter("unknown keep alive type %q", handle.Type)
	}

	return a.authServer.KeepAliveServer(ctx, handle)
}

// NewStream returns a new event stream (equivalent to NewWatcher, but with slightly different
// performance characteristics).
func (a *ScopedServerWithRoles) NewStream(ctx context.Context, watch types.Watch) stream.Stream[types.Event] {
	// NOTE: authorizeWatchRequest modifies requests inflight in order to apply proper scope filtering to the
	// event stream and to apply partial success subselection (if appropriate).
	if err := a.authorizeWatchRequest(ctx, &watch); err != nil {
		return stream.Fail[types.Event](trace.Wrap(err))
	}

	return a.authServer.NewStream(ctx, watch)
}

// NewWatcher returns a new event watcher.
func (a *ScopedServerWithRoles) NewWatcher(ctx context.Context, watch types.Watch) (types.Watcher, error) {
	// NOTE: authorizeWatchRequest modifies requests inflight in order to apply proper scope filtering to the
	// event stream and to apply partial success subselection (if appropriate).
	if err := a.authorizeWatchRequest(ctx, &watch); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.NewWatcher(ctx, watch)
}

// authorizeWatchRequest performs permission checks and filtering on incoming watch requests from both
// scoped and unscoped callers. Each requested kind is authorized by authorizeWatchKind, and the effective
// scope filter it returns is written back onto the kind so the event stream only yields events for the scoping
// that was authorized.
func (a *ScopedServerWithRoles) authorizeWatchRequest(ctx context.Context, watch *types.Watch) error {
	if len(watch.Kinds) == 0 {
		return trace.AccessDenied("can't setup global watch")
	}
	if err := types.ValidateWatch(*watch); err != nil {
		return trace.Wrap(err)
	}
	validKinds := make([]types.WatchKind, 0, len(watch.Kinds))
	for _, kind := range watch.Kinds {
		applyLegacyWatchSecretsCompat(ctx, &kind)
		filter, err := a.authorizeWatchKind(ctx, kind)
		if err != nil {
			if watch.AllowPartialSuccess {
				continue
			}
			return trace.Wrap(err)
		}
		kind.ScopeFilter = types.ScopeFilterFromProto(filter)
		validKinds = append(validKinds, kind)
	}
	if len(validKinds) == 0 {
		return trace.BadParameter("none of the requested kinds can be watched")
	}

	watch.Kinds = validKinds
	switch {
	case a.scopedContext.HasBuiltinRole(types.RoleProxy):
		watch.QueueSize = defaults.ProxyQueueSize
	case a.scopedContext.HasBuiltinRole(types.RoleNode):
		watch.QueueSize = defaults.NodeQueueSize
	}

	return nil
}

// hasWatchPermissionForKind checks the permissions for data of each kind.
// For watching, most kinds of data just need a Read permission, but some
// have more complicated logic.
func (a *ServerWithRoles) hasWatchPermissionForKind(
	kind types.WatchKind,
) error {

	verb := types.VerbRead
	switch kind.Kind {
	case types.KindAccessRequest:
		var filter types.AccessRequestFilter
		if err := filter.FromMap(kind.Filter); err != nil {
			return trace.Wrap(err)
		}

		// Users can watch their own access requests.
		if filter.User != "" && a.currentUserAction(filter.User) == nil {
			return nil
		}
	case types.KindWebSession:
		if !kind.LoadSecrets {
			verb = types.VerbReadNoSecrets
		}

		var filter types.WebSessionFilter
		if err := filter.FromMap(kind.Filter); err != nil {
			return trace.Wrap(err)
		}

		// Allow reading Snowflake sessions to DB service.
		if kind.SubKind == types.KindSnowflakeSession && a.hasBuiltinRole(types.RoleDatabase) {
			return nil
		}

		// Users can watch their own web sessions without secrets.
		if filter.User != "" && !kind.LoadSecrets && a.currentUserAction(filter.User) == nil {
			return nil
		}
	case types.KindHeadlessAuthentication:
		var filter types.HeadlessAuthenticationFilter
		if err := filter.FromMap(kind.Filter); err != nil {
			return trace.Wrap(err)
		}

		// Users can only watch their own headless authentications, meaning we don't fallback to
		// the generalized verb-kind-action check below.
		if !authz.IsLocalUser(a.context) {
			return trace.AccessDenied("non-local user roles cannot watch headless authentications")
		} else if filter.Username == "" {
			return trace.AccessDenied("user cannot watch headless authentications without a filter for their username")
		} else if filter.Username != a.context.User.GetName() {
			return trace.AccessDenied("user %q cannot watch headless authentications of %q", a.context.User.GetName(), filter.Username)
		}

		return nil
	case types.KindRecordingEncryption, types.KindRotatedKey, types.KindInferenceSecret, types.KindMCPOAuthClientSecret:
		// These kinds only need to be watched by the auth server, and they can
		// watch the underlying Server directly.
		return trace.AccessDenied("cannot watch resources of kind %q", kind.Kind)
	}
	return trace.Wrap(a.authorizeAction(kind.Kind, verb))
}

// minKubeClusterWatchSecretsVersion is the client version after which we assume the caller would have explicitly requested
// kube cluster secrets if they intended to make a secrets-inclusive watch.
var minKubeClusterWatchSecretsVersion = &semver.Version{Major: 18, Minor: 12}

// applyLegacyWatchSecretsCompat forces LoadSecrets on kubernetes_cluster watches from clients too old
// to know they have to ask for it. Kube clusters used to always be a secrets-inclusive watch, and we
// have retroactively added the ability to express secrets-exclusive watch permissions for them.
//
// TODO(fspmarshall): DELETE IN v21
func applyLegacyWatchSecretsCompat(ctx context.Context, kind *types.WatchKind) {
	if kind.Kind != types.KindKubernetesCluster || kind.LoadSecrets {
		return
	}

	if clientVersion, ok := metadata.ClientVersionFromContext(ctx); ok {
		if current, err := utils.MinVerWithoutPreRelease(clientVersion, minKubeClusterWatchSecretsVersion.String()); err == nil && current {
			return
		}
	}

	kind.LoadSecrets = true
}

// supportedScopedWatchKind matches the set of resource kinds that have been converted to support scoped watch
// (namespaced + scope-carrying delete events). A scope filter that targets scoped
// resources is only meaningful for these kinds.
func supportedScopedWatchKind(kind string) bool {
	switch kind {
	case types.KindAccessList,
		types.KindAccessListMember,
		types.KindAccessListReview,
		types.KindBotInstance,
		scopedaccess.KindScopedRole,
		scopedaccess.KindScopedRoleAssignment,
		types.KindKubernetesCluster,
		types.KindWorkloadIdentity,
		types.KindNode,
		types.KindApp,
		types.KindInstance,
		types.KindIntegration:
		return true
	default:
		return false
	}
}

// authorizeWatchKind authorizes watching the given kind and returns the effective scope filter to apply
// to its event stream. Kinds whose classical authz includes user-filter-conditioned grants are routed
// to the classical implementation (and denied for scoped callers); everything else goes through the
// unified scoped-first path.
func (a *ScopedServerWithRoles) authorizeWatchKind(ctx context.Context, kind types.WatchKind) (*scopesv1.Filter, error) {
	if kind.Kind == types.KindPhase && !authz.ScopedIsLocalOrRemoteService(a.scopedContext) {
		return nil, trace.AccessDenied("only service identities may watch Phases")
	}

	// do a pre-check for kinds that have exceptional behavior we haven't integrated into the unified
	// scoped authz path yet.
	switch kind.Kind {
	case types.KindAccessRequest,
		types.KindWebSession,
		types.KindHeadlessAuthentication,
		types.KindRecordingEncryption,
		types.KindRotatedKey,
		types.KindInferenceSecret,
		types.KindMCPOAuthClientSecret:
		switch kind.ScopeFilter.ToProto().GetMode() {
		case scopesv1.Mode_MODE_UNSPECIFIED, scopesv1.Mode_MODE_UNSCOPED, scopesv1.Mode_MODE_ALL:
			// all equivalent to the unscoped subset for these kinds
		default:
			return nil, trace.BadParameter("kind %q does not support scope filter mode %v", kind.Kind, kind.ScopeFilter.ToProto().GetMode())
		}

		// TODO(fspmarshall/scopes): figure out how current-user exceptions/filters aught to be expressed
		// in the scoped model so that we can fully eliminate dependence on unscoped server with roles.
		unscoped, ok := a.UnscopedServerWithRoles()
		if !ok {
			return nil, trace.AccessDenied("scoped identities are not permitted to watch kind %q", kind.Kind)
		}
		if err := unscoped.hasWatchPermissionForKind(kind); err != nil {
			return nil, trace.Wrap(err)
		}
		return scopesv1.Filter_builder{Mode: scopesv1.Mode_MODE_UNSCOPED}.Build(), nil
	}

	// everything else goes through the unified scoped-first path, which reduces to a classical rule
	// check for unscoped callers and carries the named unpinned-read exceptions for scoped callers.
	return a.authorizeWatchKindCore(ctx, kind)
}

// unscopedWatchKindException maps *unscoped* kinds that permit scoped identities to read them via
// unpinned-read exceptions to their associated authorization. This category is conceptually distinct
// from optionally scoped kinds like nodes, or scoped kinds that permit upward-reaching queries such
// as scoped roles.
func unscopedWatchKindException(kind string) (ura services.UnpinnedReadAuthorization, ok bool) {
	switch kind {
	case types.KindCertAuthority:
		return services.UnpinnedReadCertAuthority, true
	case types.KindSPIFFEFederation:
		return services.UnpinnedReadSPIFFEFederation, true
	case types.KindLock:
		return services.UnpinnedReadLock, true
	case types.KindClusterName:
		return services.UnpinnedReadClusterName, true
	case types.KindClusterNetworkingConfig:
		return services.UnpinnedReadClusterNetworkingConfig, true
	case types.KindClusterAuthPreference:
		return services.UnpinnedReadAuthPreference, true
	case types.KindClusterAuditConfig:
		return services.UnpinnedReadClusterAuditConfig, true
	case types.KindSessionRecordingConfig:
		return services.UnpinnedReadSessionRecordingConfig, true
	default:
		return services.UnpinnedReadAuthorization{}, false
	}
}

// authorizeUnscopedWatchKindException authorizes a scoped identity to watch the unscoped region of
// the specific cluster-global kinds matched by unscopedWatchKindException, which are readable
// regardless of pin. Note that this is conceptually distinct from ancestral watch exceptions.
func (a *ScopedServerWithRoles) authorizeUnscopedWatchKindException(ctx context.Context, kind types.WatchKind) error {
	authorization, ok := unscopedWatchKindException(kind.Kind)
	if !ok {
		return trace.AccessDenied("scoped identities are not permitted to watch kind %q with an unscoped filter", kind.Kind)
	}
	if kind.LoadSecrets {
		return trace.AccessDenied("scoped identities are not permitted to watch kind %q with load_secrets=true", kind.Kind)
	}
	ruleCtx := a.scopedContext.RuleContext()
	return trace.Wrap(a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, authorization, &ruleCtx))
}

// authorizeAncestralWatchException authorizes the special case where a watch request is made against a scoped kind that
// includes events in ancestors of the target scope. Only specific resources permit this under specific conditions.
func (a *ScopedServerWithRoles) authorizeAncestralWatchException(ctx context.Context, kind types.WatchKind, filter *scopesv1.Filter) error {
	// if the caller is scope-pinned, we want to apply the additional requirement that the requested scope filter is subject
	// to the pinned scope. this prevents registration of filters that would select orthogonal resources, which are not
	// covered by unpinned read exceptions. we typically don't have to do this kind of check when we have per-resource RBAC
	// because the unpinned read helper can validate that the resource is non-orthogonal internally. However, for watches, we
	// need to be more strict in order to ensure that the filter *could never* match an orthogonal resource.
	if pin, ok := a.scopedContext.CheckerContext.ScopePin(); ok && !pinning.PinAppliesToResourceScope(pin, filter.GetScope()) {
		return trace.AccessDenied("scope filter %q is not subject to the caller's pinned scope %q", filter.GetScope(), pin.GetScope())
	}

	// upward-reaching filter modes are never permitted to load secrets
	if kind.LoadSecrets {
		return trace.AccessDenied("cannot watch events with mode %v and load_secrets=true for kind %q", filter.GetMode(), kind.Kind)
	}

	switch kind.Kind {
	case scopedaccess.KindScopedRole:
		// the unpinned read exception for scoped roles is only granted to services.
		if !authz.ScopedIsLocalOrRemoteService(a.scopedContext) {
			return trace.AccessDenied("non-service identities are not permitted to watch kind %q with mode %v", kind.Kind, filter.GetMode())
		}
		ruleCtx := a.scopedContext.RuleContext()
		return trace.Wrap(a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedReadWithScope(ctx, services.UnpinnedReadScopedRole, &ruleCtx, filter.GetScope()))
	default:
		return trace.AccessDenied("watches are not permitted for kind %q with mode %v", kind.Kind, filter.GetMode())
	}
}

// authorizeWatchKindCore implements the core logic of watch kind authorization and scope filter resolution
// for scoped and unscoped callers. Authz logic is specialized by scope filter mode, and pinning exceptions
// are applied to select unscoped and parent-scoped types that must be watchable because they have configuration
// or policy effects.
func (a *ScopedServerWithRoles) authorizeWatchKindCore(ctx context.Context, kind types.WatchKind) (*scopesv1.Filter, error) {
	filter := kind.ScopeFilter.ToProto()
	if err := scopes.ValidateFilter(filter); err != nil {
		return nil, trace.Wrap(err)
	}

	// apply special watcher system specific defaulting behaviors
	switch filter.GetMode() {
	case scopesv1.Mode_MODE_UNSPECIFIED:
		// certain unscoped kinds are always watchable from any scope. we override the default
		// filter setting behavior for them.
		// NOTE: in theory it would be more consistent to require setting UNSCOPED explicitly for the
		// exception to be honored, however the ubiquity of CA watching and the fact that the List APIs
		// for these types do not accept scope filter parameters makes us wary about doing that.
		if _, ok := unscopedWatchKindException(kind.Kind); ok {
			filter = scopesv1.Filter_builder{Mode: scopesv1.Mode_MODE_UNSCOPED}.Build()
		}
	case scopesv1.Mode_MODE_ALL:
		// As a special case, we need to translate mode ALL to DESCENDANTS@pin for scoped callers because we
		// don't have per-event RBAC and rely on the filter matching permissions for event RBAC to work
		// correctly.
		// NOTE: its pssible that this could instead be an inbuilt behavior of ScopedAccessCheckerContext.ResolveScopeFilter,
		// a reasonable argument could be made that no use of mode ALL aught to inherit unpinned exceptions.
		if pin, ok := a.scopedContext.CheckerContext.ScopePin(); ok {
			filter = scopesv1.Filter_builder{Scope: pin.GetScope(), Mode: scopesv1.Mode_MODE_DESCENDANTS}.Build()
		}
	}

	// apply standard defaulting behavior (unscopded callers get UNSCOPED filter and scoped calelrs get EXACT@pin filters)
	filter = a.scopedContext.CheckerContext.ResolveScopeFilter(filter)

	// scoped-kind-whitelist: going forward all kinds updated to include a scope attribute will also be
	// updated to support namespacing.  however, we haven't achieved full namespacing coverage yet. as such,
	// we need to explicitly reject attempts to use a scope-specific filter against kinds that don't support
	// namespacing since their delete events don't include `scope` yet. this check can be removed once all
	// scoped kinds are namespaced.
	if !supportedScopedWatchKind(kind.Kind) && filter.GetScope() != "" {
		return nil, trace.AccessDenied("watch of kind %q with a scope-targeting filter is not supported until the kind is namespaced (unscoped callers may use mode ALL to watch all instances)", kind.Kind)
	}

	// determine the scope of the authorization decision base on filter mode. some filter modes have special
	// behavior/rules that must be observed.
	var decisionScope string
	switch filter.GetMode() {
	case scopesv1.Mode_MODE_EXACT, scopesv1.Mode_MODE_DESCENDANTS:
		// a "standard" scoped decision
		decisionScope = filter.GetScope()
	case scopesv1.Mode_MODE_ALL, scopesv1.Mode_MODE_UNSCOPED:
		// these modes select unscoped resources. mode ALL from scoped callers was rewritten to DESCENDANT@pin
		// above. excluding the unscoped kind exceptions, scoped callers are not permitted to watch unscoped
		// resources.
		if _, ok := a.scopedContext.UnscopedContext(); !ok {
			return filter, trace.Wrap(a.authorizeUnscopedWatchKindException(ctx, kind))
		}
		decisionScope = apiscopes.Unscoped
	case scopesv1.Mode_MODE_ANCESTORS, scopesv1.Mode_MODE_RELATIVES:
		// modes that "reach up" the scope hierarchy are only permitted for specific kinds.
		// NOTE: per the scoped security model, it would be permissible to allow unscoped callers to use these
		// modes for all kinds. we have omitted making that exception for simplicity's sake, but may revisit
		// if a specific need arises.
		if _, ok := a.scopedContext.UnscopedContext(); !ok {
			return filter, trace.Wrap(a.authorizeAncestralWatchException(ctx, kind, filter))
		}
		decisionScope = apiscopes.Unscoped
	default:
		return nil, trace.BadParameter("cannot watch kind %q with unknown mode %v", kind.Kind, filter.GetMode())
	}

	verb := scopedaccess.Read
	if kind.LoadSecrets {
		verb = scopedaccess.Secrets
	}

	ruleCtx := a.scopedContext.RuleContext()
	if _, err := a.scopedContext.CheckerContext.Decision(ctx, decisionScope, func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, kind.Kind, verb)
	}); err != nil {
		return nil, trace.Wrap(err)
	}

	return filter, nil
}

// DeleteAllNodes deletes all nodes in a given namespace
func (a *ServerWithRoles) DeleteAllNodes(ctx context.Context, namespace string) error {
	if err := a.actionNamespace(namespace, types.KindNode, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteAllNodes(ctx, namespace)
}

// DeleteNode deletes an unscoped node in the namespace.
//
// Deprecated: use PresenceService.DeleteSSHServer instead.
// TODO(williamo): Remove in v20
func (a *ServerWithRoles) DeleteNode(ctx context.Context, namespace, node string) error {
	if err := a.actionNamespace(namespace, types.KindNode, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteSSHServer(ctx, presencev1.DeleteSSHServerRequest_builder{Name: node}.Build())
}

// GetNode gets an unscoped node by name and namespace.
//
// Deprecated: use PresenceService.GetSSHServer instead.
// TODO(williamo): Remove in v20
func (a *ServerWithRoles) GetNode(ctx context.Context, namespace, name string) (types.Server, error) {
	if err := a.actionNamespace(namespace, types.KindNode, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	node, err := a.authServer.GetSSHServer(ctx, presencev1.GetSSHServerRequest_builder{
		Name: name,
	}.Build())
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.checkAccessToNode(node); err != nil {
		if trace.IsAccessDenied(err) {
			return nil, trace.NotFound("not found")
		}

		return nil, trace.Wrap(err)
	}

	return node, nil
}

// unifiedResourceLister is used to check if an unified resource should be listed. It also
// memorizes all the resources which are requestable-only in the requestableMap.
type unifiedResourceLister struct {
	// accessChecker is used to check a user's access to resources. This can
	// be extended to include SearchAsRoles
	accessChecker resourceCheckerI
	// requestableAccessChecker is optional. If set it will be considered a fallback checker if
	// accessChecker denies access. If a resource is allowed by the requestableAccessChecker,
	// the resource's name will be added to the requestableMap.
	requestableAccessChecker resourceCheckerI
	// kindAccessErrMap is used to check errors for list/read verbs per kind.
	kindAccessErrMap map[string]error
	// requestableMap is used to track if a resource matches a filter but is only
	// available after an access request. This map is of Resource.GetName().
	// If the requestableMap is nil then no requestable resources will be traced.
	requestableMap map[string]struct{}
}

func (c *unifiedResourceLister) canList(resource types.ResourceWithLabels, filter services.MatchResourceFilter) (bool, error) {
	resourceKind := resource.GetKind()

	if canAccessErr := c.kindAccessErrMap[resourceKind]; canAccessErr != nil {
		// skip access denied error. It is expected that resources won't be available
		// to some users and we want to keep iterating until we've reached the request limit
		// of resources they have access to
		if trace.IsAccessDenied(canAccessErr) {
			return false, nil
		}
		return false, trace.Wrap(canAccessErr)
	}

	// Filter first and only check RBAC if there is a match to improve perf.
	match, err := services.MatchResourceByFilters(resource, filter, nil)
	if err != nil {
		logger.WarnContext(context.Background(), "Unable to determine access to resource, matching with filter failed",
			"resource_name", resource.GetName(),
			"resource_kind", resourceKind,
			"error", err,
		)
		return false, nil
	}

	if !match {
		return false, nil
	}

	// If the resource is accessible with the primary access checker, allow listing.
	if err := c.accessChecker.CanAccess(resource); err == nil {
		return true, nil
	} else if !trace.IsAccessDenied(err) {
		return false, trace.Wrap(err)
	}

	// If there isn't a requestable access checker and the resource wasn't allowed by the
	// primary checker, don't list it.
	if c.requestableAccessChecker == nil {
		return false, nil
	}

	// If the resource is requestable, allow listing it as requestable (and put it in the the
	// requestableMap if not nil).
	if err := c.requestableAccessChecker.CanAccess(resource); err == nil {
		if c.requestableMap != nil {
			c.requestableMap[resource.GetName()] = struct{}{}
		}
		return true, nil
	} else if !trace.IsAccessDenied(err) {
		return false, trace.Wrap(err)
	}

	return false, nil
}

func (l *unifiedResourceLister) getAllowedLogins(resource services.AccessCheckable) ([]string, error) {
	if l.requestableAccessChecker != nil {
		logins, err := l.requestableAccessChecker.GetAllowedLoginsForResource(resource)
		return logins, trace.Wrap(err)
	} else {
		logins, err := l.accessChecker.GetAllowedLoginsForResource(resource)
		return logins, trace.Wrap(err)
	}
}

// getLogins returns the principals allowed on a resource. `all` is the full set
// from the lister's checker; `granted`, only computed when withGranted is set,
// is the subset allowed by the user's current roles. When no search_as_roles
// widen the listing, granted is a copy of all.
func (l *unifiedResourceLister) getLogins(withGranted bool, resource services.AccessCheckable) (all, granted []string, err error) {
	all, err = l.getAllowedLogins(resource)
	if err != nil {
		return nil, nil, trace.Wrap(err)
	}
	if !withGranted {
		return all, nil, nil
	}
	if l.requestableAccessChecker == nil {
		return all, slices.Clone(all), nil
	}
	granted, err = l.accessChecker.GetAllowedLoginsForResource(resource)
	if err != nil {
		return nil, nil, trace.Wrap(err)
	}
	return all, granted, nil
}

// makeResourcePrincipalSet builds a principal set for one dimension of a
// resource, splitting the full list into granted and requestable subsets.
func makeResourcePrincipalSet(principalType string, all, granted []string) *proto.ResourcePrincipalSet {
	grantedSet := set.New(granted...)
	var requestable []string
	for _, v := range all {
		if !grantedSet.Contains(v) {
			requestable = append(requestable, v)
		}
	}
	return &proto.ResourcePrincipalSet{
		PrincipalType: principalType,
		Granted:       granted,
		Requestable:   requestable,
	}
}

func (a *ServerWithRoles) checkAction(namespace, resourceKind string, verb string, extraVerbs ...string) error {
	switch resourceKind {
	case types.KindIdentityCenterAccount, types.KindIdentityCenterAccountAssignment:
		// Identity Center resources can be specified multiple ways in a Role
		// Condition statement, so we need a special checker to handle it.
		return trace.Wrap(a.identityCenterAction(namespace, resourceKind, verb, extraVerbs...))
	default:
		return trace.Wrap(a.actionNamespace(namespace, resourceKind, verb, extraVerbs...))
	}
}

var (
	// supportedUnifiedResourceKinds is the set of kinds that
	// may be requested via ListUnifiedResources.
	// TODO(gabrielcorado): add LLM app subkind.
	supportedUnifiedResourceKinds = map[string]struct{}{
		types.KindApp:                    {},
		types.KindDatabase:               {},
		types.KindGitServer:              {},
		types.KindKubernetesCluster:      {},
		types.KindKubeServer:             {},
		types.KindNode:                   {},
		types.KindSAMLIdPServiceProvider: {},
		types.KindWindowsDesktop:         {},
		types.KindLinuxDesktop:           {},
		types.KindMCP:                    {},
	}

	defaultUnifiedResourceKinds = slices.Collect(maps.Keys(supportedUnifiedResourceKinds))
)

func (a *ServerWithRoles) checkKindAccess(kind string) error {
	// MCP are apps internally atm.
	// TODO(gabrielcorado): add support for LLM subkind.
	if kind == types.KindMCP {
		kind = types.KindApp
	}
	if _, ok := supportedUnifiedResourceKinds[kind]; !ok {
		// Treat unknown kinds as an access denied error instead of a bad parameter
		// to prevent rejecting the request if users have access to other kinds requested.
		return trace.AccessDenied("unsupported kind %q requested", kind)
	}
	switch kind {
	case types.KindNode:
		// We are checking list only for Nodes to keep backwards compatibility.
		// The read verb got added to GetNodes initially in:
		//   https://github.com/gravitational/teleport/pull/1209
		// but got removed shortly afterwards in:
		//   https://github.com/gravitational/teleport/pull/1224
		return trace.Wrap(a.checkAction(apidefaults.Namespace, kind, types.VerbList))
	default:
		return trace.Wrap(a.checkAction(apidefaults.Namespace, kind, types.VerbList, types.VerbRead))
	}
}

// ListUnifiedResources returns a paginated list of unified resources filtered by user access.
func (a *ServerWithRoles) ListUnifiedResources(ctx context.Context, req *proto.ListUnifiedResourcesRequest) (*proto.ListUnifiedResourcesResponse, error) {
	userFilter := services.MatchResourceFilter{
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
		Kinds:          req.Kinds,
	}

	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		userFilter.PredicateExpression = expression
	}

	// Validate the requested kinds and precheck that the user has read/list
	// permissions for all requested resources before doing any listing of
	// resources to conserve resources.
	requested := apiutils.Deduplicate(req.Kinds)
	if len(req.Kinds) == 0 {
		requested = defaultUnifiedResourceKinds
	}

	kindAccessErrMap := make(map[string]error)
	for _, kind := range requested {
		if err := a.checkKindAccess(kind); err != nil {
			kindAccessErrMap[kind] = trace.Wrap(err)
		}
	}

	// Before doing any listing, verify that the user is allowed to list
	// at least one of the requested kinds. If no access is permitted, then
	// return an access denied error.
	if len(kindAccessErrMap) == len(requested) {
		return nil, trace.AccessDenied("User does not have access to any of the requested kinds: %v", requested)
	}

	var err error

	resourceLister := &unifiedResourceLister{
		kindAccessErrMap: kindAccessErrMap,
	}

	resourceLister.accessChecker, err = newResourceAccessChecker(a.context, types.KindUnifiedResource)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Apply any requested additional search_as_roles and/or preview_as_roles
	// for the duration of the search.
	if req.UseSearchAsRoles || req.UsePreviewAsRoles || req.IncludeRequestable {
		extendedAuthCtx, err := a.authContextForSearch(ctx, &proto.ListResourcesRequest{
			UseSearchAsRoles:    req.UseSearchAsRoles || req.IncludeRequestable,
			UsePreviewAsRoles:   req.UsePreviewAsRoles,
			ResourceType:        types.KindUnifiedResource,
			Namespace:           apidefaults.Namespace,
			Labels:              req.Labels,
			PredicateExpression: req.PredicateExpression,
			SearchKeywords:      req.SearchKeywords,
		})
		if err != nil {
			return nil, trace.Wrap(err)
		}

		var requestableAccessChecker resourceCheckerI
		requestableAccessChecker, err = newResourceAccessChecker(*extendedAuthCtx, types.KindUnifiedResource)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		requestableAccessChecker, err = createOktaRequestableResourceChecker(ctx, a.authServer.Plugins, requestableAccessChecker)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		resourceLister.requestableAccessChecker = requestableAccessChecker

		if req.IncludeRequestable {
			// if IncludeRequestable is set, then we want to know which of the listed
			// resources are requestable in the listing.
			resourceLister.requestableMap = make(map[string]struct{})
		}
	}

	var (
		unifiedResources types.ResourcesWithLabels
		nextKey          string
	)
	if req.PinnedOnly {
		prefs, err := a.authServer.GetUserPreferences(ctx, a.context.User.GetName())
		if err != nil {
			return nil, trace.Wrap(err, "getting user preferences")
		}
		if len(prefs.GetClusterPreferences().GetPinnedResources().GetResourceIds()) == 0 {
			return &proto.ListUnifiedResourcesResponse{}, nil
		}
		unifiedResources, err = a.authServer.UnifiedResourceCache.GetUnifiedResourcesByIDs(ctx, prefs.GetClusterPreferences().GetPinnedResources().GetResourceIds(), func(resource types.ResourceWithLabels) (bool, error) {
			match, err := resourceLister.canList(resource, userFilter)
			return match, trace.Wrap(err)
		})
		if err != nil {
			return nil, trace.Wrap(err)
		}

		// we need to sort pinned resources manually because they are fetched in the order they were pinned
		if req.SortBy.Field != "" {
			if err := unifiedResources.SortByCustom(req.SortBy); err != nil {
				return nil, trace.Wrap(err, "sorting unified resources")
			}
		}
	} else {
		unifiedResources, nextKey, err = a.authServer.UnifiedResourceCache.IterateUnifiedResources(ctx, func(resource types.ResourceWithLabels) (bool, error) {
			match, err := resourceLister.canList(resource, userFilter)
			return match, trace.Wrap(err)
		}, req)
		if err != nil {
			return nil, trace.Wrap(err)
		}
	}

	paginatedResources, err := services.MakePaginatedResources(types.KindUnifiedResource, unifiedResources, resourceLister.requestableMap)
	if err != nil {
		return nil, trace.Wrap(err, "making paginated unified resources")
	}

	if req.IncludeLogins {
		// Splitting granted from requestable requires the caller to have specified
		// IncludeRequestable, or no search_as_roles to have widened listing, otherwise
		// every value would be reported as granted.
		populatePrincipals := req.IncludeRequestable || resourceLister.requestableAccessChecker == nil
		for _, r := range paginatedResources {
			var checkable services.AccessCheckable
			var principalType string
			switch {
			case r.GetNode() != nil:
				checkable = r.GetNode()
				principalType = types.PrincipalTypeLogins
			case r.GetWindowsDesktop() != nil:
				checkable = r.GetWindowsDesktop()
			case r.GetLinuxDesktop() != nil:
				checkable = proto.UnpackLinuxDesktop(r.GetLinuxDesktop())
			case r.GetAppServer() != nil:
				app := r.GetAppServer().GetApp()
				// Apps representing an Identity Center Account have a collection of Permission Sets
				// that can be thought of as individually-addressable sub-resources. To present a consitent
				// view of the account we check access for each Permission Set, filter out those that have
				// no access and treat the whole app as requiring an access request if _any_ of the contained
				// permission sets require one.
				if err := a.filterICPermissionSets(r, app, resourceLister); err != nil {
					a.authServer.logger.WarnContext(ctx, "Unable to filter",
						"error", err,
						"resource", app.GetName(),
					)
					continue
				}
				checkable = app
				principalType = types.PrincipalTypeRoleARNs
			default:
				continue
			}

			all, granted, err := resourceLister.getLogins(populatePrincipals && principalType != "", checkable)
			if err != nil {
				a.authServer.logger.WarnContext(ctx, "Unable to determine logins for resource",
					"error", err,
					"kind", checkable.GetKind(),
					"resource", checkable.GetName(),
				)
				continue
			}
			r.Logins = all
			// Resources with no allowed principals carry no dimensions, except
			// for kinds whose dimensions' empty states are meaningful, e.g.,
			// databases with auto-user provisioning.
			if principalType != "" && populatePrincipals && len(all) > 0 {
				r.Principals = []*proto.ResourcePrincipalSet{makeResourcePrincipalSet(principalType, all, granted)}
			}
		}
	}

	return &proto.ListUnifiedResourcesResponse{
		NextKey:   nextKey,
		Resources: paginatedResources,
	}, nil
}

// ListUnifiedResources is the scoped equivalent of [ServerWithRoles.ListUnifiedResources].
// Advanced features such as search-as-roles, preview-as-roles, and requestable resources are not
// yet available for scoped identities. Login inclusion is supported for nodes (SSH logins) and app
// servers (AWS IAM role ARNs).
func (a *ScopedServerWithRoles) ListUnifiedResources(ctx context.Context, req *proto.ListUnifiedResourcesRequest) (*proto.ListUnifiedResourcesResponse, error) {
	if unscoped, ok := a.UnscopedServerWithRoles(); ok {
		return unscoped.ListUnifiedResources(ctx, req)
	}
	// most advanced features don't work for scoped identities yet
	switch {
	case req.UseSearchAsRoles:
		return nil, trace.AccessDenied("search_as_roles is not supported for scoped identities")
	case req.UsePreviewAsRoles:
		return nil, trace.AccessDenied("preview_as_roles is not supported for scoped identities")
	case req.IncludeRequestable:
		return nil, trace.AccessDenied("include_requestable is not supported for scoped identities")
	case req.PinnedOnly:
		return nil, trace.AccessDenied("pinned_only is not supported for scoped identities")
	}

	supportedKinds := map[string]struct{}{
		types.KindApp:               {},
		types.KindAppServer:         {},
		types.KindNode:              {},
		types.KindKubernetesCluster: {},
		types.KindKubeServer:        {},
	}

	kindSet := make(map[string]struct{})
	for _, kind := range req.Kinds {
		if _, ok := supportedKinds[kind]; !ok {
			return nil, trace.AccessDenied("scoped identities do not support kind %q", kind)
		}
		kindSet[kind] = struct{}{}
	}

	userFilter := services.MatchResourceFilter{
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
		Kinds:          req.Kinds,
	}

	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		userFilter.PredicateExpression = expression
	}

	ruleCtx := a.scopedContext.RuleContext()

	for k := range kindSet {
		var verbs []scopedaccess.Verb
		if k == types.KindNode {
			// Nodes only require VerbList.
			verbs = []scopedaccess.Verb{scopedaccess.List}
		} else {
			// Other kinds require both list and read permissions.
			verbs = []scopedaccess.Verb{scopedaccess.List, scopedaccess.Read}
		}
		if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, k, verbs...); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	resourceLister := &unifiedResourceLister{
		accessChecker: &scopedResourceChecker{
			ctx:           ctx,
			scopedContext: *a.scopedContext,
		},
	}

	unifiedResources, nextKey, err := a.authServer.UnifiedResourceCache.IterateUnifiedResources(ctx, func(resource types.ResourceWithLabels) (bool, error) {
		if _, ok := supportedKinds[resource.GetKind()]; !ok {
			return false, nil
		}

		match, err := resourceLister.canList(resource, userFilter)
		return match, trace.Wrap(err)
	}, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	paginatedResources, err := services.MakePaginatedResources(types.KindUnifiedResource, unifiedResources, nil /* requestable resources map */)
	if err != nil {
		return nil, trace.Wrap(err, "making paginated unified resources")
	}

	if req.IncludeLogins {
		for _, r := range paginatedResources {
			var res services.AccessCheckable
			switch {
			case r.GetNode() != nil:
				res = r.GetNode()
			case r.GetAppServer() != nil:
				// For apps the logins are the AWS IAM role ARNs the caller may assume.
				res = r.GetAppServer().GetApp()
			default:
				continue
			}
			logins, err := resourceLister.getAllowedLogins(res)
			if err != nil {
				a.authServer.logger.WarnContext(ctx, "Unable to determine logins for resource",
					"error", err,
					"kind", res.GetKind(),
					"resource", res.GetName(),
				)
				continue
			}
			r.Logins = logins
		}
	}

	return &proto.ListUnifiedResourcesResponse{
		NextKey:   nextKey,
		Resources: paginatedResources,
	}, nil
}

func (a *ServerWithRoles) filterICPermissionSets(r *proto.PaginatedResource, app types.Application, checker *unifiedResourceLister) error {
	appV3, ok := app.(*types.AppV3)
	if !ok {
		return trace.BadParameter("resource must be an app")
	}

	pss := appV3.Spec.IdentityCenter.GetPermissionSets()
	if pss == nil {
		return nil
	}

	assignment := services.IdentityCenterAccountAssignment{
		AccountAssignment: identitycenterv1.AccountAssignment_builder{
			Kind:     types.KindIdentityCenterAccountAssignment,
			Version:  types.V1,
			Metadata: &headerv1.Metadata{},
			Spec: identitycenterv1.AccountAssignmentSpec_builder{
				AccountId:     appV3.GetName(),
				PermissionSet: &identitycenterv1.PermissionSetInfo{},
			}.Build(),
		}.Build(),
	}
	permissionSetQuery := assignment.Spec.GetPermissionSet()
	checkable := types.Resource153ToResourceWithLabels(assignment)

	var output []*types.IdentityCenterPermissionSet
	for _, ps := range pss {
		assignment.Metadata.SetName(ps.AssignmentID)
		permissionSetQuery.SetArn(ps.ARN)

		hasAccess, err := checker.canList(checkable, services.MatchResourceFilter{
			ResourceKind: types.KindIdentityCenterAccountAssignment,
		})
		if err != nil {
			return trace.Wrap(err)
		}

		if !hasAccess {
			continue
		}
		output = append(output, ps)
		if _, requestable := checker.requestableMap[ps.AssignmentID]; requestable {
			r.RequiresRequest = true
		}
	}
	appV3.Spec.IdentityCenter.PermissionSets = output

	return nil
}

func (a *ServerWithRoles) GetNodes(ctx context.Context, namespace string) ([]types.Server, error) {
	if err := a.actionNamespace(namespace, types.KindNode, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}

	// Fetch full list of nodes in the backend.
	startFetch := time.Now()
	nodes, err := a.authServer.GetNodes(ctx, namespace)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	elapsedFetch := time.Since(startFetch)

	// Filter nodes to return the ones for the connected identity.
	filteredNodes := make([]types.Server, 0)
	startFilter := time.Now()
	for _, node := range nodes {
		if err := a.checkAccessToNode(node); err != nil {
			if trace.IsAccessDenied(err) {
				continue
			}

			return nil, trace.Wrap(err)
		}

		filteredNodes = append(filteredNodes, node)
	}
	elapsedFilter := time.Since(startFilter)

	a.authServer.logger.DebugContext(ctx, "Retrieved servers",
		"node_count", len(nodes),
		"filtered_node_count", len(filteredNodes),
		"user", a.context.User.GetName(),
		"elapsed_fetch", elapsedFetch,
		"elapsed_filter", elapsedFilter,
		"elapsed_total", elapsedFetch+elapsedFilter,
	)

	return filteredNodes, nil
}

// authContextForSearch returns an extended authz.Context which should be used
// when searching for resources that a user may be able to request access to,
// but does not already have access to.
// Extra roles are determined from the user's search_as_roles and
// preview_as_roles if [req] requested that each be used.
func (a *ServerWithRoles) authContextForSearch(ctx context.Context, req *proto.ListResourcesRequest) (*authz.Context, error) {
	var extraRoles []string
	if req.UseSearchAsRoles {
		extraRoles = append(extraRoles, a.context.Checker.GetAllowedSearchAsRoles()...)
	}
	if req.UsePreviewAsRoles {
		extraRoles = append(extraRoles, a.context.Checker.GetAllowedPreviewAsRoles()...)
	}
	if len(extraRoles) == 0 {
		// Return the current auth context unmodified.
		return &a.context, nil
	}

	clusterName, err := a.authServer.GetClusterName(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Get a new auth context with the additional roles
	extendedContext, err := a.context.WithExtraRoles(a.authServer, clusterName.GetClusterName(), extraRoles)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return extendedContext, nil
}

var disableUnqualifiedLookups = os.Getenv("TELEPORT_UNSTABLE_DISABLE_UNQUALIFIED_LOOKUPS") == "yes"

// GetSSHTargets gets all servers that would match an equivalent ssh dial request. Note that this method
// returns all resources directly accessible to the user *and* all resources available via 'SearchAsRoles',
// which is what we want when handling things like ambiguous host errors and resource-based access requests,
// but may result in confusing behavior if it is used outside of those contexts.
func (a *ServerWithRoles) GetSSHTargets(ctx context.Context, req *proto.GetSSHTargetsRequest) (*proto.GetSSHTargetsResponse, error) {
	return a.ScopedServerWithRoles().GetSSHTargets(ctx, req)
}

func (a *ServerWithRoles) sshTargets(ctx context.Context, host, port string) stream.Stream[*types.ServerV2] {
	return a.ScopedServerWithRoles().sshTargets(ctx, host, port)
}

// GetSSHTargets handles both scoped and unscoped callers. The only behavioral difference is
// search_as_roles: unscoped callers have it enabled (full access semantics); scoped callers do
// not (not yet supported). Everything else is uniform.
func (a *ScopedServerWithRoles) GetSSHTargets(ctx context.Context, req *proto.GetSSHTargetsRequest) (*proto.GetSSHTargetsResponse, error) {
	servers, err := stream.Collect(a.sshTargets(ctx, req.GetHost(), req.GetPort()))
	if err != nil {
		return nil, err
	}
	return &proto.GetSSHTargetsResponse{Servers: servers}, nil
}

func (a *ScopedServerWithRoles) sshTargets(ctx context.Context, host, port string) stream.Stream[*types.ServerV2] {
	// try to detect case-insensitive routing setting, but default to false if we can't load
	// networking config (equivalent to proxy routing behavior).
	var caseInsensitiveRouting bool
	if cfg, err := a.authServer.GetReadOnlyClusterNetworkingConfig(ctx); err == nil {
		caseInsensitiveRouting = cfg.GetCaseInsensitiveRouting()
	}

	matcher, err := apiutils.NewSSHRouteMatcherFromConfig(apiutils.SSHRouteMatcherConfig{
		Host:                      host,
		Port:                      port,
		CaseInsensitive:           caseInsensitiveRouting,
		DisableUnqualifiedLookups: disableUnqualifiedLookups,
	})
	if err != nil {
		return stream.Fail[*types.ServerV2](trace.Wrap(err))
	}

	// search_as_roles is not yet supported for scoped identities.
	_, isUnscoped := a.UnscopedServerWithRoles()

	resources := clientutils.Resources(ctx, func(ctx context.Context, pageSize int, pageToken string) ([]*proto.PaginatedResource, string, error) {
		resp, err := a.ListUnifiedResources(ctx, &proto.ListUnifiedResourcesRequest{
			Kinds:            []string{types.KindNode},
			SortBy:           types.SortBy{Field: types.ResourceMetadataName},
			UseSearchAsRoles: isUnscoped,
			StartKey:         pageToken,
			Limit:            int32(pageSize),
		})
		if err != nil {
			return nil, "", trace.Wrap(err)
		}
		return resp.GetResources(), resp.GetNextKey(), nil
	})

	return stream.FilterMap(resources, func(rsc *proto.PaginatedResource) (*types.ServerV2, bool) {
		srv := rsc.GetNode()
		if srv == nil {
			a.authServer.logger.WarnContext(ctx, "Skipping unexpected resource type, expected *types.ServerV2",
				"resource_type", logutils.TypeAttr(rsc.GetResource()),
			)
			return nil, false
		}
		if !matcher.RouteToServer(srv) {
			return nil, false
		}
		return srv, true
	})
}

// ResolveSSHTarget gets a server that would match an equivalent ssh dial request.
func (a *ServerWithRoles) ResolveSSHTarget(ctx context.Context, req *proto.ResolveSSHTargetRequest) (*proto.ResolveSSHTargetResponse, error) {
	// try to detect case-insensitive routing setting, but default to false if we can't load
	// networking config (equivalent to proxy routing behavior).
	var routeToMostRecent bool
	if cfg, err := a.authServer.GetReadOnlyClusterNetworkingConfig(ctx); err == nil {
		routeToMostRecent = cfg.GetRoutingStrategy() == types.RoutingStrategy_MOST_RECENT
	}

	var servers stream.Stream[*types.ServerV2]
	switch {
	case req.Host != "":
		if len(req.Labels) > 0 || req.PredicateExpression != "" || len(req.SearchKeywords) > 0 {
			a.authServer.logger.WarnContext(ctx, "ssh target resolution request contained both host and a resource matcher - ignoring resource matcher")
		}

		servers = a.sshTargets(ctx, req.GetHost(), req.GetPort())

	case len(req.Labels) > 0 || req.PredicateExpression != "" || len(req.SearchKeywords) > 0:
		resources := clientutils.Resources(ctx, func(ctx context.Context, pageSize int, pageToken string) ([]*proto.PaginatedResource, string, error) {
			// Note that we're calling [ServerWithRoles.ListUnifiedResources]
			// here rather than some internal method. This method delegates all
			// RBAC filtering to ListResources, and then performs additional
			// filtering on top of that.
			resp, err := a.ListUnifiedResources(ctx, &proto.ListUnifiedResourcesRequest{
				Kinds:               []string{types.KindNode},
				SortBy:              types.SortBy{Field: types.ResourceMetadataName},
				Labels:              req.Labels,
				PredicateExpression: req.PredicateExpression,
				SearchKeywords:      req.SearchKeywords,

				StartKey: pageToken,
				Limit:    int32(pageSize),
			})
			if err != nil {
				return nil, "", trace.Wrap(err)
			}
			return resp.GetResources(), resp.GetNextKey(), nil
		})

		servers = stream.FilterMap(resources, func(rsc *proto.PaginatedResource) (*types.ServerV2, bool) {
			srv := rsc.GetNode()
			if srv == nil {
				a.authServer.logger.WarnContext(ctx, "Skipping unexpected resource type, expected *types.ServerV2",
					"resource_type", logutils.TypeAttr(rsc),
				)
				return nil, false
			}
			return srv, true
		})

	default:
		return nil, trace.BadParameter("request did not contain any host information or resource matcher")
	}

	var bestServer *types.ServerV2
	for server, err := range servers {
		if err != nil {
			return nil, trace.Wrap(err)
		}

		if bestServer == nil {
			bestServer = server
			continue
		}

		if !routeToMostRecent {
			// there's at least two matching servers and the matching strategy
			// is not MOST_RECENT
			return nil, trace.Wrap(teleport.ErrNodeIsAmbiguous)
		}

		if server.Expiry().Compare(bestServer.Expiry()) > 0 {
			// We're using the expiry as a proxy for the last heartbeat time,
			// which is itself a proxy for the last proof of life received from
			// the server. If two matching servers are both alive this is not
			// particularly meaningful, but it's a somewhat pseudorandom
			// selection that prevents us from getting stuck on one particular
			// server that might be heartbeating but not responding; we are
			// however treating all servers with infinite expiry as if they were
			// at the zero [time.Time] (i.e. January 1st, year 1) so any
			// heartbeating server will (likely) take priority.
			bestServer = server
		}
	}

	if bestServer == nil {
		return nil, trace.NotFound("no matching hosts")
	}

	return &proto.ResolveSSHTargetResponse{Server: bestServer}, nil
}

// ListResources is the scoped equivalent of [ServerWithRoles.ListResources]. Only kube_server, app_server, and
// kube_cluster resource types are currently supported for scoped identities. Advanced features like
// search_as_roles, preview_as_roles, and login inclusion are not yet available for scoped identities.
func (a *ScopedServerWithRoles) ListResources(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	if unscoped, ok := a.UnscopedServerWithRoles(); ok {
		return unscoped.ListResources(ctx, req)
	}
	switch {
	case req.UseSearchAsRoles:
		return nil, trace.AccessDenied("search_as_roles is not supported for scoped identities")
	case req.UsePreviewAsRoles:
		return nil, trace.AccessDenied("preview_as_roles is not supported for scoped identities")
	case req.IncludeLogins && req.ResourceType != types.KindAppServer:
		// include_logins is only used for AWS console apps and is otherwise unsupported for
		// scoped identities.
		return nil, trace.AccessDenied("include_logins is not supported for scoped identities for resource %q", req.ResourceType)
	}

	switch req.ResourceType {
	case types.KindKubeServer, types.KindKubernetesCluster, types.KindAppServer, types.KindNode:
	default:
		return nil, trace.AccessDenied("resource kind %q not supported for scoped identities", req.ResourceType)
	}

	if req.RequiresFakePagination() {
		return a.listResourcesWithSort(ctx, req)
	}

	if err := req.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	ruleCtx := a.scopedContext.RuleContext()
	// secret-exclusive read is the right requirement even for resource types that do carry secrets,
	// since this pre-check must never be stricter than the per-resource checks it precedes.
	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, req.ResourceType, scopedaccess.List, scopedaccess.Read); err != nil {
		return nil, trace.Wrap(err)
	}

	// Perform the label/search/expr filtering here (instead of at the backend
	// `ListResources`) to ensure that it will be applied only to resources
	// the user has access to.
	filter, err := services.MatchResourceFilterFromListResourceRequest(&req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	req.Labels = nil
	req.SearchKeywords = nil
	req.PredicateExpression = ""

	limit := int(req.Limit)
	// Increase the limit to one more than was requested so
	// that an additional page load is not needed to determine
	// the next key.
	req.Limit++

	var resp types.ListResourcesResponse
	if err := a.authServer.IterateResources(ctx, req, func(resource types.ResourceWithLabels) error {
		if len(resp.Resources) == limit {
			resp.NextKey = services.GetCursorForResource(resource)
			return ErrDone
		}

		var err error
		switch res := resource.(type) {
		case types.KubeServer:
			_, err = a.scopedContext.CheckerContext.Decision(ctx, res.GetScope(), func(checker *services.ScopedAccessChecker) error {
				return checker.Kube().CanAccessCluster(res.GetCluster())
			})
		case types.Server:
			_, err = a.scopedContext.CheckerContext.Decision(ctx, res.GetScope(), func(checker *services.ScopedAccessChecker) error {
				return checker.SSH().CanAccessSSHServer(res)
			})
		case types.KubeCluster:
			// kube clusters should always land in the fake pagination path, but we defensively ignore
			// them here as a fallback since they're a supported type to be listed
			err = trace.AccessDenied("resource type %q does not support pagination", res.GetKind())
		case types.AppServer:
			// Identity Center account apps are currently not supported for scoped applications.
			// TODO (williamo/scopes) - potentially look into adding account_assignments into scoped roles.
			if res.GetSubKind() == types.KindIdentityCenterAccount {
				err = trace.AccessDenied("identity center account apps are not supported for scoped identities")
				break
			}
			_, err = a.scopedContext.CheckerContext.Decision(ctx, res.GetScope(), func(checker *services.ScopedAccessChecker) error {
				return checker.App().CanAccessApp(res.GetApp())
			})
		}
		if err != nil {
			if trace.IsAccessDenied(err) {
				return nil
			}
			return trace.Wrap(err)
		}

		switch match, err := services.MatchResourceByFilters(resource, filter, nil /* ignore dup matches  */); {
		case err != nil:
			return trace.Wrap(err)
		case match:
			if req.IncludeLogins {
				resource = a.enrichAppServerWithLogins(ctx, resource)
			}
			resp.Resources = append(resp.Resources, resource)
			return nil
		}

		return nil
	}); err != nil {
		return nil, trace.Wrap(err)
	}

	return &resp, nil
}

// ListResources returns a paginated list of resources filtered by user access.
func (a *ServerWithRoles) ListResources(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	// Check if auth server has a license for this resource type but only return an
	// error if the requester is not a builtin or remote server.
	// Builtin and remote server roles are allowed to list resources to avoid crashes
	// even if the license is missing.
	// Users with other roles will get an error if the license is missing so they
	// can request a license with the correct features.
	if err := a.authServer.enforceLicense(req.ResourceType); err != nil && !a.isLocalOrRemoteServerAction() {
		return nil, trace.Wrap(err)
	}

	// Apply any requested additional search_as_roles and/or preview_as_roles
	// for the duration of the search.
	if req.UseSearchAsRoles || req.UsePreviewAsRoles {
		extendedContext, err := a.authContextForSearch(ctx, &req)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		baseContext := a.context
		a.context = *extendedContext
		defer func() {
			a.context = baseContext
		}()
	}

	// ListResources request coming through this auth layer gets request filters
	// stripped off and saved to be applied later after items go through rbac checks.
	// The list that gets returned from the backend comes back unfiltered and as
	// we apply request filters, we might make multiple trips to get more subsets to
	// reach our limit, which is fine b/c we can start query with our next key.
	//
	// But since sorting and counting totals requires us to work with entire list upfront,
	// special handling is needed in this layer b/c if we try to mimic the "subset" here,
	// we will be making unnecessary trips and doing needless work of deserializing every
	// item for every subset.
	if req.RequiresFakePagination() {
		resp, err := a.listResourcesWithSort(ctx, req)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		return resp, nil
	}

	// Start real pagination.
	if err := req.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	limit := int(req.Limit)
	switch req.ResourceType {
	case types.KindNode:
		// We are checking list only for Nodes to keep backwards compatibility.
		// The read verb got added to GetNodes initially in:
		//   https://github.com/gravitational/teleport/pull/1209
		// but got removed shortly afterwards in:
		//   https://github.com/gravitational/teleport/pull/1224
		if err := a.checkAction(req.Namespace, req.ResourceType, types.VerbList); err != nil {
			return nil, trace.Wrap(err)
		}
	case types.KindDatabaseServer,
		types.KindDatabaseService,
		types.KindAppServer,
		types.KindKubeServer,
		types.KindWindowsDesktop,
		types.KindLinuxDesktop,
		types.KindWindowsDesktopService,
		types.KindUserGroup,
		types.KindSAMLIdPServiceProvider,
		types.KindIdentityCenterAccount,
		types.KindIdentityCenterAccountAssignment,
		types.KindGitServer:
		if err := a.checkAction(req.Namespace, req.ResourceType, types.VerbList, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
	default:
		return nil, trace.NotImplemented("resource type %s does not support pagination", req.ResourceType)
	}

	// Perform the label/search/expr filtering here (instead of at the backend
	// `ListResources`) to ensure that it will be applied only to resources
	// the user has access to.
	filter, err := services.MatchResourceFilterFromListResourceRequest(&req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	req.Labels = nil
	req.SearchKeywords = nil
	req.PredicateExpression = ""

	// Increase the limit to one more than was requested so
	// that an additional page load is not needed to determine
	// the next key.
	req.Limit++

	resourceChecker, err := newResourceAccessChecker(a.context, req.ResourceType)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	var resp types.ListResourcesResponse
	if err := a.authServer.IterateResources(ctx, req, func(resource types.ResourceWithLabels) error {
		if len(resp.Resources) == limit {
			resp.NextKey = services.GetCursorForResource(resource)
			return ErrDone
		}

		if err := resourceChecker.CanAccess(resource); err != nil {
			if trace.IsAccessDenied(err) {
				return nil
			}

			return trace.Wrap(err)
		}

		switch match, err := services.MatchResourceByFilters(resource, filter, nil /* ignore dup matches  */); {
		case err != nil:
			return trace.Wrap(err)
		case match:
			if req.IncludeLogins {
				var checkableResource services.AccessCheckable = resource
				var mcpTools *types.MCPToolPermissions
				if appServer, ok := resource.(types.AppServer); ok {
					checkableResource = appServer.GetApp()
					if appServer.GetApp().IsMCP() {
						res := resourceChecker.EnumerateMCPTools(appServer.GetApp())
						allowed, denied := res.ToEntities()
						mcpTools = &types.MCPToolPermissions{Allowed: allowed, Denied: denied}
					}
				}

				logins, err := resourceChecker.GetAllowedLoginsForResource(checkableResource)
				if err != nil {
					a.authServer.logger.WarnContext(ctx, "Unable to determine logins for resource",
						"error", err,
						"resource", resource.GetName(),
					)
				}

				resource = &types.EnrichedResource{
					ResourceWithLabels: resource,
					Logins:             logins,
					MCPTools:           mcpTools,
				}
			}
			resp.Resources = append(resp.Resources, resource)
			return nil
		}

		return nil
	}); err != nil {
		return nil, trace.Wrap(err)
	}

	return &resp, nil
}

// resourceCheckerI is an interface for [resourceChecker] allowing extending the resourceChecker.
type resourceCheckerI interface {
	CanAccess(resource types.ResourceWithLabels) error
	GetAllowedLoginsForResource(resource services.AccessCheckable) ([]string, error)
}

// resourceChecker is a pass through checker that utilizes the provided [services.AccessChecker] to
// check access to an untyped resource.
type resourceChecker struct {
	services.AccessChecker
}

// CanAccess handles providing the proper services.AccessCheckable resource
// to the services.AccessChecker
func (r *resourceChecker) CanAccess(resource types.ResourceWithLabels) error {
	// MFA is not required for operations on app resources but
	// will be enforced at the connection time.
	state := services.AccessState{MFAVerified: true}
	switch rr := resource.(type) {
	case types.AppServer:
		if rr.GetSubKind() == types.KindIdentityCenterAccount {
			return r.CheckAccess(rr.GetApp(), state, services.NewIdentityCenterAppMatcher(rr.GetApp()))
		}

		return r.CheckAccess(rr.GetApp(), state)
	case types.KubeServer:
		return r.CheckAccess(rr.GetCluster(), state)
	case types.DatabaseServer:
		return r.CheckAccess(rr.GetDatabase(), state)
	case types.DatabaseService:
		return r.CheckAccess(rr, state)
	case types.Database:
		return r.CheckAccess(rr, state)
	case types.Server:
		return r.CheckAccess(rr, state)
	case types.WindowsDesktop:
		return r.CheckAccess(rr, state)
	case types.WindowsDesktopService:
		return r.CheckAccess(rr, state)
	case types.UserGroup:
		// Because usergroup only has ResourceWithLabels, it looks like this will match
		// everything. To get around this, we'll match on it last and then double check
		// that the kind is equal to usergroup. If it's not, we'll fall through and return
		// the bad parameter as expected.
		if rr.GetKind() == types.KindUserGroup {
			return r.CheckAccess(rr, state)
		}
	case types.SAMLIdPServiceProvider:
		return r.CheckAccessToSAMLIdP(rr,
			nil, /* cluster auth preference will be checked during connection */
			state,
		)
	case types.Resource153UnwrapperT[services.IdentityCenterAccount]:
		checkable, isCheckable := rr.(services.AccessCheckable)
		if isCheckable {
			return r.CheckAccess(checkable, state, services.NewIdentityCenterAccountMatcher(rr.UnwrapT()))
		}
	case types.Resource153UnwrapperT[services.IdentityCenterAccountAssignment]:
		checkable, isCheckable := rr.(services.AccessCheckable)
		if isCheckable {
			return r.CheckAccess(checkable, state, services.NewIdentityCenterAccountAssignmentMatcher(rr.UnwrapT()))
		}
	case types.Resource153UnwrapperT[*linuxdesktopv1.LinuxDesktop]:
		checkable, isCheckable := rr.(services.AccessCheckable)
		if isCheckable {
			return r.CheckAccess(checkable, state)
		}
	}

	return trace.BadParameter("could not check access to resource type %T", resource)
}

// newResourceAccessChecker creates a resourceChecker for the provided resource type
func newResourceAccessChecker(authCtx authz.Context, resource string) (*resourceChecker, error) {
	switch resource {
	case types.KindAppServer,
		types.KindDatabaseServer,
		types.KindDatabaseService,
		types.KindWindowsDesktop,
		types.KindLinuxDesktop,
		types.KindWindowsDesktopService,
		types.KindNode,
		types.KindKubeServer,
		types.KindUserGroup,
		types.KindUnifiedResource,
		types.KindSAMLIdPServiceProvider,
		types.KindIdentityCenterAccount,
		types.KindIdentityCenterAccountAssignment,
		types.KindGitServer:
		return &resourceChecker{AccessChecker: authCtx.Checker}, nil
	default:
		return nil, trace.BadParameter("could not check access to resource type %s", resource)
	}
}

type scopedResourceChecker struct {
	ctx           context.Context
	scopedContext authz.ScopedContext
}

func (c *scopedResourceChecker) CanAccess(resource types.ResourceWithLabels) error {
	switch res := resource.(type) {
	case types.AppServer:
		_, err := c.scopedContext.CheckerContext.Decision(c.ctx, res.GetScope(),
			func(checker *services.ScopedAccessChecker) error {
				if res.GetSubKind() == types.KindIdentityCenterAccount {
					return trace.AccessDenied("identity center account apps are not supported for scoped identities")
				}

				// MFA is not required for operations on app resources but
				// will be enforced at the connection time.
				state := services.AccessState{MFAVerified: true}
				return checker.App().CheckAccessToApp(res.GetApp(), state)
			})
		return trace.Wrap(err)

	case types.KubeServer:
		_, err := c.scopedContext.CheckerContext.Decision(c.ctx, res.GetScope(),
			func(checker *services.ScopedAccessChecker) error {
				return checker.Kube().CanAccessCluster(res.GetCluster())
			})
		return trace.Wrap(err)

	case *types.ServerV2:
		_, err := c.scopedContext.CheckerContext.Decision(c.ctx, res.GetScope(),
			func(checker *services.ScopedAccessChecker) error {
				return checker.SSH().CanAccessSSHServer(res)
			})
		return trace.Wrap(err)

	default:
		return trace.BadParameter("could not check access to resource type %T", resource)
	}
}

func (c *scopedResourceChecker) GetAllowedLoginsForResource(
	resource services.AccessCheckable,
) ([]string, error) {
	switch res := resource.(type) {
	case *types.ServerV2:
		serverScope := cmp.Or(res.Scope, apiscopes.Root)

		var logins []string
		for checker, err := range c.scopedContext.CheckerContext.CheckersForResourceScope(c.ctx, serverScope) {
			if err != nil {
				return nil, trace.Wrap(err)
			}
			serverLogins, err := checker.SSH().GetAllowedLoginsForServer(res)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			logins = append(logins, serverLogins...)
		}

		return logins, nil

	case types.Application:
		// The allowed logins for apps are the AWS IAM role ARNs the identity may assume.
		// if the application isn't an aws console, return early with no role arns
		if !res.IsAWSConsole() {
			return nil, nil
		}
		appScope := cmp.Or(res.GetScope(), apiscopes.Root)

		var roleARNs []string
		for checker, err := range c.scopedContext.CheckerContext.CheckersForResourceScope(c.ctx, appScope) {
			if err != nil {
				return nil, trace.Wrap(err)
			}
			arns, err := checker.App().GetAWSRoleARNs(res)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			roleARNs = append(roleARNs, arns...)
		}

		return roleARNs, nil

	default:
		logger.WarnContext(c.ctx, "Logins for scoped resource not yet supported.",
			"resource_name", resource.GetName(),
			"resource_kind", resource.GetKind(),
		)
		return nil, trace.AccessDenied("scoped resource checker only supports servers and applications")
	}
}

func (a *ScopedServerWithRoles) enrichAppServerWithLogins(ctx context.Context, resource types.ResourceWithLabels) types.ResourceWithLabels {
	appServer, ok := resource.(types.AppServer)
	if !ok {
		return resource
	}

	var logins []string
	var err error
	checker := &scopedResourceChecker{ctx: ctx, scopedContext: *a.scopedContext}
	// we only collect the allowed logins when the app is an aws console

	logins, err = checker.GetAllowedLoginsForResource(appServer.GetApp())
	if err != nil {
		a.authServer.logger.WarnContext(ctx, "Unable to determine logins for resource",
			"error", err,
			"resource", appServer.GetName(),
			"scope", appServer.GetScope(),
		)
	}

	enriched := &types.EnrichedResource{
		ResourceWithLabels: resource,
		Logins:             logins,
	}
	if app := appServer.GetApp(); app.IsMCP() {
		tools, err := a.scopedMCPTools(ctx, app)
		if err != nil {
			a.authServer.logger.WarnContext(ctx, "Unable to determine MCP tools for resource",
				"error", err,
				"resource", appServer.GetName(),
				"scope", appServer.GetScope(),
			)
		} else {
			enriched.MCPTools = tools
		}
	}
	return enriched
}

// scopedMCPTools returns the MCP tools of app the scoped identity may call.
func (a *ScopedServerWithRoles) scopedMCPTools(ctx context.Context, app types.Application) (*types.MCPToolPermissions, error) {
	var allowedTools []string
	for checker, err := range a.scopedContext.CheckerContext.CheckersForResourceScope(ctx, cmp.Or(app.GetScope(), apiscopes.Root)) {
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if err := checker.App().CanAccessApp(app); err != nil {
			continue
		}
		tools := checker.App().EnumerateMCPTools(app)
		// scoped roles have no denied tools.
		allowed, _ := tools.ToEntities()
		allowedTools = append(allowedTools, allowed...)
	}
	allowedTools = apiutils.Deduplicate(allowedTools)

	return &types.MCPToolPermissions{Allowed: allowedTools}, nil
}

// createOktaRequestableResourceChecker creates [oktaRequestableResoruceChecker].
func createOktaRequestableResourceChecker(ctx context.Context, plugins services.Plugins, underlying resourceCheckerI) (*oktaRequestableResoruceChecker, error) {
	bidirectionalSync, err := okta.BidirectionalSyncEnabled(ctx, plugins)
	if err != nil {
		return nil, trace.Wrap(err, "checking if Okta bidirectional sync is enabled")
	}
	return &oktaRequestableResoruceChecker{
		underlying: underlying,
		readOnly:   !bidirectionalSync,
	}, nil
}

// oktaRequestableResoruceChecker is a wrapper for [resourceCheckerI] checking if Okta-originated
// resource should not be allowed due to bidirectional sync being disabled.  It exists to support
// the Okta Access Request flow, where creating an Access Request can trigger changes in the
// upstream Okta provider. In read-only mode, we want to prevent such changes.
type oktaRequestableResoruceChecker struct {
	underlying resourceCheckerI
	readOnly   bool
}

func (c *oktaRequestableResoruceChecker) CanAccess(resource types.ResourceWithLabels) error {
	if c.readOnly && resource.Origin() == types.OriginOkta {
		return trace.AccessDenied("resource not requestable due to disabled Okta bidirectional sync")
	}
	return trace.Wrap(c.underlying.CanAccess(resource))
}

func (c *oktaRequestableResoruceChecker) GetAllowedLoginsForResource(resource services.AccessCheckable) ([]string, error) {
	logins, err := c.underlying.GetAllowedLoginsForResource(resource)
	return logins, trace.Wrap(err)
}

// listResourcesWithSort retrieves all resources of a certain resource type with rbac applied
// then afterwards applies request sorting and filtering.
func (a *ServerWithRoles) listResourcesWithSort(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	if err := req.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	var resources []types.ResourceWithLabels
	switch req.ResourceType {
	case types.KindNode:
		nodes, err := a.GetNodes(ctx, req.Namespace)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		servers := types.Servers(nodes)
		if err := servers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = servers.AsResources()

	case types.KindAppServer:
		appservers, err := a.ScopedServerWithRoles().GetApplicationServers(ctx, req.Namespace)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		servers := types.AppServers(appservers)
		if err := servers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = servers.AsResources()

	case types.KindSAMLIdPServiceProvider:
		// Only add SAMLIdPServiceProviders to the list if the caller has an enterprise license.
		if a.authServer.modules.BuildType() == modules.BuildEnterprise {
			// Only attempt to list SAMLIdPServiceProviders if the caller has the permission to.
			if err := a.authorizeAction(types.KindSAMLIdPServiceProvider, types.VerbList); err == nil {
				var serviceProviders []types.SAMLIdPServiceProvider
				var startKey string
				for {
					sps, nextKey, err := a.ListSAMLIdPServiceProviders(ctx, int(req.Limit), startKey)
					if err != nil {
						return nil, trace.Wrap(err)
					}
					serviceProviders = append(serviceProviders, sps...)
					if nextKey == "" {
						break
					}
					startKey = nextKey
				}
				sps := types.SAMLIdPServiceProviders(serviceProviders)
				if err := sps.SortByCustom(req.SortBy); err != nil {
					return nil, trace.Wrap(err)
				}
				resources = sps.AsResources()
			}
		}

	case types.KindDatabaseServer:
		dbservers, err := a.GetDatabaseServers(ctx, req.Namespace)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		servers := types.DatabaseServers(dbservers)
		if err := servers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = servers.AsResources()

	case types.KindKubernetesCluster:
		kubeServers, err := a.GetKubernetesServers(ctx)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		// Extract kube clusters into its own list.
		var clusters []types.KubeCluster
		for _, svc := range kubeServers {
			clusters = append(clusters, svc.GetCluster())
		}

		sortedClusters := types.KubeClusters(clusters)
		if err := sortedClusters.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = sortedClusters.AsResources()
	case types.KindKubeServer:
		kubeServers, err := a.GetKubernetesServers(ctx)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		sortedServers := types.KubeServers(kubeServers)
		if err := sortedServers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = sortedServers.AsResources()
	case types.KindWindowsDesktop:
		windowsdesktops, err := a.GetWindowsDesktops(ctx, req.GetWindowsDesktopFilter())
		if err != nil {
			return nil, trace.Wrap(err)
		}

		desktops := types.WindowsDesktops(windowsdesktops)
		if err := desktops.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = desktops.AsResources()
	case types.KindUserGroup:
		var allUserGroups types.UserGroups
		userGroups, nextKey, err := a.ListUserGroups(ctx, int(req.Limit), "")
		for {
			if err != nil {
				return nil, trace.Wrap(err)
			}

			for _, ug := range userGroups {
				allUserGroups = append(allUserGroups, ug)
			}

			if nextKey == "" {
				break
			}

			userGroups, nextKey, err = a.ListUserGroups(ctx, int(req.Limit), nextKey)
		}

		if err := allUserGroups.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = allUserGroups.AsResources()

	default:
		return nil, trace.NotImplemented("resource type %q is not supported for listResourcesWithSort", req.ResourceType)
	}

	params := local.FakePaginateParams{
		ResourceType:   req.ResourceType,
		Limit:          req.Limit,
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
		StartKey:       req.StartKey,
		EnrichResourceFn: func(r types.ResourceWithLabels) (types.ResourceWithLabels, error) {
			if !req.IncludeLogins && (r.GetKind() != types.KindNode || r.GetKind() != types.KindWindowsDesktop || r.GetKind() != types.KindAppServer) {
				return r, nil
			}

			resourceChecker, err := newResourceAccessChecker(a.context, req.ResourceType)
			if err != nil {
				return nil, trace.Wrap(err)
			}

			var checkableResource services.AccessCheckable = r
			var mcpTools *types.MCPToolPermissions
			if appServer, ok := r.(types.AppServer); ok {
				checkableResource = appServer.GetApp()
				if appServer.GetApp().IsMCP() {
					res := resourceChecker.EnumerateMCPTools(appServer.GetApp())
					allowed, denied := res.ToEntities()
					mcpTools = &types.MCPToolPermissions{Allowed: allowed, Denied: denied}
				}
			}

			logins, err := resourceChecker.GetAllowedLoginsForResource(checkableResource)
			if err != nil {
				a.authServer.logger.WarnContext(ctx, "Unable to determine logins for resource",
					"error", err,
					"resource", r.GetName(),
				)
			}

			return &types.EnrichedResource{ResourceWithLabels: r, Logins: logins, MCPTools: mcpTools}, nil
		},
	}

	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		params.PredicateExpression = expression
	}

	// Apply request filters and get pagination info.
	resp, err := local.FakePaginate(resources, params)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return resp, nil
}

// listResourcesWithSort is the scoped equivalent of [ServerWithRoles.listResourcesWithSort].
// It only supports listing apps servers (not apps) and kube clusters (not kube servers)
// at this point and will need to be updated to reach feature parity with the Unscoped version.
// This function only supports listing with fake pagination.
func (a *ScopedServerWithRoles) listResourcesWithSort(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	if err := req.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	var resources []types.ResourceWithLabels
	switch req.ResourceType {
	case types.KindKubernetesCluster:
		kubeServers, err := a.GetKubernetesServers(ctx)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		var clusters []types.KubeCluster
		for _, svc := range kubeServers {
			clusters = append(clusters, svc.GetCluster())
		}
		sortedClusters := types.KubeClusters(clusters)
		if err := sortedClusters.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = sortedClusters.AsResources()
	case types.KindAppServer:
		appServers, err := a.GetApplicationServers(ctx, req.Namespace)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		sortedServers := types.AppServers(appServers)
		if err := sortedServers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = sortedServers.AsResources()
	case types.KindNode:
		nodes, err := a.GetNodes(ctx, req.Namespace)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		sorted := types.Servers(nodes)
		if err := sorted.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = sorted.AsResources()
	default:
		// We explicitly disallow other kinds to avoid any potential for calling
		// FakePaginate with a kind that does not properly support scoped access.
		return nil, trace.BadParameter("scoped resource kind %q does not support fake pagination", req.ResourceType)
	}

	params := local.FakePaginateParams{
		ResourceType:   req.ResourceType,
		Limit:          req.Limit,
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
		StartKey:       req.StartKey,
	}
	if req.IncludeLogins {
		params.EnrichResourceFn = func(r types.ResourceWithLabels) (types.ResourceWithLabels, error) {
			return a.enrichAppServerWithLogins(ctx, r), nil
		}
	}
	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		params.PredicateExpression = expression
	}
	return local.FakePaginate(resources, params)
}

// Deprecated: Prefer paginated variant [ListAuthServers].
//
// TODO(kiosion) DELETE IN 21.0.0
func (a *ServerWithRoles) GetAuthServers() ([]types.Server, error) {
	// Retained to support the deprecated APIServer.getAuthServers HTTP handler (apiserver.go).
	return a.ScopedServerWithRoles().GetAuthServers()
}

// Deprecated: Prefer paginated variant [ScopedServerWithRoles.ListAuthServers].
//
// TODO(kiosion) DELETE IN 21.0.0
func (a *ScopedServerWithRoles) GetAuthServers() ([]types.Server, error) {
	// For auth server reads we do not enforce scope pinning. This ensures that auths are readable for
	// all scoped identities regardless of their current scope pinning. This pattern should not
	// be used for any checks save essential global configuration reads that are necessary for basic
	// teleport functionality.
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(a.CloseContext(), services.UnpinnedReadAuthServers, &ruleCtx); err != nil {
		return nil, trace.Wrap(err)
	}

	out, err := stream.Collect(clientutils.Resources(context.TODO(), a.authServer.ListAuthServers))
	return out, trace.Wrap(err)
}

// ListAuthServers reads a page of auth servers.
func (a *ScopedServerWithRoles) ListAuthServers(ctx context.Context, pageSize int, pageToken string) ([]types.Server, string, error) {
	// For auth server reads we do not enforce scope pinning. This ensures that auths are readable for
	// all scoped identities regardless of their current scope pinning. This pattern should not
	// be used for any checks save essential global configuration reads that are necessary for basic
	// teleport functionality.
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadAuthServers, &ruleCtx); err != nil {
		return nil, "", trace.Wrap(err)
	}

	return a.authServer.ListAuthServers(ctx, pageSize, pageToken)
}

// DeleteAuthServer deletes auth server by name
func (a *ServerWithRoles) DeleteAuthServer(name string) error {
	if err := a.authorizeAction(types.KindAuthServer, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteAuthServer(name)
}

// UpsertProxyServer registers proxy server presence.
func (a *ServerWithRoles) UpsertProxyServer(ctx context.Context, s types.Server) (types.Server, error) {
	if err := a.authorizeAction(types.KindProxy, types.VerbCreate, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.UpsertProxyServer(ctx, s)
}

// Deprecated: Prefer paginated variant [ListProxyServers].
//
// TODO(kiosion) DELETE IN 21.0.0
func (a *ServerWithRoles) GetProxies() ([]types.Server, error) {
	// Retained to support the deprecated APIServer.getProxies HTTP handler (apiserver.go).
	return a.ScopedServerWithRoles().GetProxies()
}

// Deprecated: Prefer paginated variant [ScopedServerWithRoles.ListProxyServers].
//
// TODO(kiosion) DELETE IN 21.0.0
func (a *ScopedServerWithRoles) GetProxies() ([]types.Server, error) {
	// For proxy reads we do not enforce scope pinning. This ensures that proxies are readable for
	// all scoped identities regardless of their current scope pinning. This pattern should not
	// be used for any checks save essential global configuration reads that are necessary for basic
	// teleport functionality.
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(a.CloseContext(), services.UnpinnedReadProxies, &ruleCtx); err != nil {
		return nil, trace.Wrap(err)
	}

	out, err := stream.Collect(clientutils.Resources(context.TODO(), a.authServer.ListProxyServers))
	return out, trace.Wrap(err)
}

func (a *ServerWithRoles) ListProxyServers(ctx context.Context, pageSize int, pageToken string) ([]types.Server, string, error) {
	// Retained to satisfy the [services.ProxyGetter] interface on *ServerWithRoles/*grpcContext.
	return a.ScopedServerWithRoles().ListProxyServers(ctx, pageSize, pageToken)
}

// ListProxyServers reads a page of proxy servers.
func (a *ScopedServerWithRoles) ListProxyServers(ctx context.Context, pageSize int, pageToken string) ([]types.Server, string, error) {
	// For proxy reads we do not enforce scope pinning. This ensures that proxies are readable for
	// all scoped identities regardless of their current scope pinning. This pattern should not
	// be used for any checks save essential global configuration reads that are necessary for basic
	// teleport functionality.
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadProxies, &ruleCtx); err != nil {
		return nil, "", trace.Wrap(err)
	}

	return a.authServer.ListProxyServers(ctx, pageSize, pageToken)
}

// DeleteProxyServer deletes proxy by name
//
// Deprecated: Use PresenceService.DeleteProxyServer instead.
//
// TODO(noah): DELETE IN v20.0.0
func (a *ServerWithRoles) DeleteProxyServer(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindProxy, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteProxyServer(ctx, name)
}

func (a *ServerWithRoles) DeleteToken(ctx context.Context, token string) error {
	if err := a.authorizeAction(types.KindToken, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteToken(ctx, token)
}

// GetTokens retrieves all tokens.
// Deprecated: Use [ListProvisionTokens], [GetStaticTokens], and [ListResetPasswordTokens] instead.
// TODO(hugoShaka): DELETE IN 21.0.0
func (a *ServerWithRoles) GetTokens(ctx context.Context) ([]types.ProvisionToken, error) {
	if err := a.authorizeAction(types.KindToken, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetTokens(ctx)
}

func (a *ServerWithRoles) GetStaticTokens(ctx context.Context) (types.StaticTokens, error) {
	if err := a.authorizeAction(types.KindToken, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetStaticTokens(ctx)
}

func (a *ServerWithRoles) ListProvisionTokens(ctx context.Context, pageSize int, pageToken string, anyRoles types.SystemRoles, botName string) ([]types.ProvisionToken, string, error) {
	if err := a.authorizeAction(types.KindToken, types.VerbList, types.VerbRead); err != nil {
		return nil, "", trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, "", trace.Wrap(err)
	}

	return a.authServer.Cache.ListProvisionTokens(ctx, pageSize, pageToken, anyRoles, botName)
}

func (a *ServerWithRoles) GetToken(ctx context.Context, token string) (types.ProvisionToken, error) {
	// The Proxy has permission to look up tokens by name in order to validate
	// attempts to use the node join script.
	if isProxy := a.hasBuiltinRole(types.RoleProxy); !isProxy {
		if err := a.authorizeAction(types.KindToken, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetToken(ctx, token)
}

func enforceEnterpriseJoinMethodCreation(buildType string, token types.ProvisionToken) error {
	if buildType == modules.BuildEnterprise {
		return nil
	}

	v, ok := token.(*types.ProvisionTokenV2)
	if !ok {
		return trace.BadParameter("unexpected token type %T", token)
	}

	switch v.Spec.JoinMethod {
	case types.JoinMethodGitHub:
		if v.Spec.GitHub != nil && v.Spec.GitHub.EnterpriseServerHost != "" {
			return trace.Wrap(
				ErrRequiresEnterprise,
				"github enterprise server joining",
			)
		}
	case types.JoinMethodSpacelift:
		return trace.Wrap(
			ErrRequiresEnterprise,
			"spacelift joining",
		)
	case types.JoinMethodTPM:
		return trace.Wrap(
			ErrRequiresEnterprise,
			"tpm joining",
		)
	}

	return nil
}

// emitTokenEvent is called by Create/Upsert Token in order to emit any relevant
// events.
func emitTokenEvent(ctx context.Context, e apievents.Emitter, token types.ProvisionToken,
) {
	userMetadata := authz.ClientUserMetadata(ctx)
	if err := e.EmitAuditEvent(ctx, &apievents.ProvisionTokenCreate{
		Metadata: apievents.Metadata{
			Type: events.ProvisionTokenCreateEvent,
			Code: events.ProvisionTokenCreateCode,
		},
		ResourceMetadata: apievents.ResourceMetadata{
			Name:      token.GetSafeName(),
			Expires:   token.Expiry(),
			UpdatedBy: userMetadata.GetUser(),
		},
		UserMetadata: userMetadata,
		Roles:        token.GetRoles(),
		JoinMethod:   token.GetJoinMethod(),
	}); err != nil {
		logger.WarnContext(ctx, "Failed to emit join token create event", "error", err)
	}
}

func (a *ServerWithRoles) UpsertToken(ctx context.Context, token types.ProvisionToken) error {
	if err := a.authorizeAction(types.KindToken, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	if err := enforceEnterpriseJoinMethodCreation(a.authServer.modules.BuildType(), token); err != nil {
		return trace.Wrap(err)
	}

	// bound_keypair tokens have special creation/update logic and are handled
	// separately
	if token.GetJoinMethod() == types.JoinMethodBoundKeypair {
		return trace.Wrap(a.authServer.UpsertBoundKeypairToken(ctx, token))
	}

	if err := a.authServer.UpsertToken(ctx, token); err != nil {
		return trace.Wrap(err)
	}

	emitTokenEvent(ctx, a.authServer.emitter, token)
	return nil
}

func (a *ServerWithRoles) CreateToken(ctx context.Context, token types.ProvisionToken) error {
	if err := a.authorizeAction(types.KindToken, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	if err := enforceEnterpriseJoinMethodCreation(a.authServer.modules.BuildType(), token); err != nil {
		return trace.Wrap(err)
	}

	// bound_keypair tokens have special creation/update logic and are handled
	// separately
	if token.GetJoinMethod() == types.JoinMethodBoundKeypair {
		return trace.Wrap(a.authServer.CreateBoundKeypairToken(ctx, token))
	}

	if err := a.authServer.CreateToken(ctx, token); err != nil {
		return trace.Wrap(err)
	}

	emitTokenEvent(ctx, a.authServer.emitter, token)
	return nil
}

// ChangePassword updates users password based on the old password.
func (a *ServerWithRoles) ChangePassword(
	ctx context.Context,
	req *proto.ChangePasswordRequest,
) error {
	if err := a.currentUserAction(req.User); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.ChangePassword(ctx, req)
}

// ExtendWebSession creates a new web session for a user based on a valid previous session.
// Additional roles are appended to initial roles if there is an approved access request.
// The new session expiration time will not exceed the expiration time of the old session.
func (a *ServerWithRoles) ExtendWebSession(ctx context.Context, req authclient.WebSessionReq) (types.WebSession, error) {
	s, err := a.ScopedServerWithRoles().ExtendWebSession(ctx, req)
	return s, trace.Wrap(err)
}

// ExtendWebSession creates a new web session for a user based on a valid previous session.
// Additional roles are appended to initial roles if there is an approved access request.
// The new session expiration time will not exceed the expiration time of the old session.
func (a *ScopedServerWithRoles) ExtendWebSession(ctx context.Context, req authclient.WebSessionReq) (types.WebSession, error) {
	if err := a.scopedCurrentUserAction(req.User); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.ExtendWebSession(ctx, req, a.scopedContext.Identity.GetIdentity())
}

// WebSessions returns the web session manager.
// Implements services.WebSessionsGetter.
func (a *ServerWithRoles) WebSessions() types.WebSessionInterface {
	return &webSessionsWithRoles{c: a, ws: a.authServer.WebSessions()}
}

// Get returns the web session specified with req.
func (r *webSessionsWithRoles) Get(ctx context.Context, req types.GetWebSessionRequest) (types.WebSession, error) {
	if err := r.c.authorizeAction(types.KindWebSession, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	return r.ws.Get(ctx, req)
}

// List returns the list of all web sessions.
func (r *webSessionsWithRoles) List(ctx context.Context) ([]types.WebSession, error) {
	if err := r.c.authorizeAction(types.KindWebSession, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}
	if err := r.c.authorizeAction(types.KindWebSession, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	return r.ws.List(ctx)
}

// notImplementedMessage is the message to return for endpoints that are not
// implemented. This is due to how service interfaces are used with Teleport.
const notImplementedMessage = "not implemented: can only be called by auth locally"

// Upsert creates a new or updates the existing web session from the specified session.
// TODO(dmitri): this is currently only implemented for local invocations. This needs to be
// moved into a more appropriate API
func (*webSessionsWithRoles) Upsert(ctx context.Context, session types.WebSession) error {
	return trace.NotImplemented(notImplementedMessage)
}

// Delete removes the web session specified with req.
func (r *webSessionsWithRoles) Delete(ctx context.Context, req types.DeleteWebSessionRequest) error {
	if err := r.c.canDeleteWebSession(req.User); err != nil {
		return trace.Wrap(err)
	}
	return r.ws.Delete(ctx, req)
}

// DeleteAll removes all web sessions.
func (r *webSessionsWithRoles) DeleteAll(ctx context.Context) error {
	if err := r.c.authorizeAction(types.KindWebSession, types.VerbList); err != nil {
		return trace.Wrap(err)
	}
	if err := r.c.authorizeAction(types.KindWebSession, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return r.ws.DeleteAll(ctx)
}

type webSessionsWithRoles struct {
	c  accessChecker
	ws types.WebSessionInterface
}

// GetWebToken returns the web token specified with req.
func (a *ServerWithRoles) GetWebToken(ctx context.Context, req types.GetWebTokenRequest) (types.WebToken, error) {
	if err := a.currentUserAction(req.User); err != nil {
		if err := a.authorizeAction(types.KindWebToken, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	token, err := a.authServer.GetWebToken(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return token, nil
}

// GetWebTokens returns the list of all web tokens.
func (a *ServerWithRoles) GetWebTokens(ctx context.Context) ([]types.WebToken, error) {
	if err := a.authorizeAction(types.KindWebToken, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}

	tokens, err := a.authServer.GetWebTokens(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return tokens, nil
}

// ListWebTokens returns a page of web tokens
func (a *ServerWithRoles) ListWebTokens(ctx context.Context, limit int, start string) ([]types.WebToken, string, error) {
	if err := a.authorizeAction(types.KindWebToken, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}

	tokens, next, err := a.authServer.ListWebTokens(ctx, limit, start)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}

	return tokens, next, nil
}

// DeleteWebToken removes the web token specified with req.
func (a *ServerWithRoles) DeleteWebToken(ctx context.Context, req types.DeleteWebTokenRequest) error {
	if err := a.currentUserAction(req.User); err != nil {
		if err := a.authorizeAction(types.KindWebToken, types.VerbDelete); err != nil {
			return trace.Wrap(err)
		}
	}
	return a.authServer.DeleteWebToken(ctx, req)
}

// DeleteAllWebTokens removes all web tokens.
func (a *ServerWithRoles) DeleteAllWebTokens(ctx context.Context) error {
	if err := a.authorizeAction(types.KindWebToken, types.VerbList); err != nil {
		return trace.Wrap(err)
	}

	if err := a.authorizeAction(types.KindWebToken, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteAllWebTokens(ctx)
}

type accessChecker interface {
	authorizeAction(resource string, verb string, extraVerbs ...string) error
	currentUserAction(user string) error
	canDeleteWebSession(username string) error
}

func (a *ServerWithRoles) GetAccessRequests(ctx context.Context, filter types.AccessRequestFilter) ([]types.AccessRequest, error) {
	// delegate all access-control logic to ListAccessRequests to reduce duplicate maintenance.
	req := proto.ListAccessRequestsRequest{
		Filter: &filter,
	}
	var requests []types.AccessRequest
	for {
		rsp, err := a.ListAccessRequests(ctx, &req)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		for _, r := range rsp.AccessRequests {
			requests = append(requests, r)
		}

		req.StartKey = rsp.NextKey
		if req.StartKey == "" {
			break
		}
	}

	return requests, nil
}

// ListAccessRequests is an access request getter with pagination and sorting options.
func (a *ServerWithRoles) ListAccessRequests(ctx context.Context, req *proto.ListAccessRequestsRequest) (*proto.ListAccessRequestsResponse, error) {
	// ensure filter is non-nil
	if req.Filter == nil {
		req.Filter = &types.AccessRequestFilter{}
	}
	// set the requesting user to be used in the filter match. This is only meant to be set here
	// and will be overwritten if set elsewhere
	req.Filter.Requester = a.context.User.GetName()

	if err := a.authorizeAction(types.KindAccessRequest, types.VerbList, types.VerbRead); err != nil {
		// Users are allowed to read + list their own access requests and
		// requests they are allowed to review, unless access was *explicitly*
		// denied. This means deny rules block the action but allow rules are
		// not required.
		if services.IsAccessExplicitlyDenied(err) {
			return nil, trace.Wrap(err)
		}
	} else {
		// nil err means the user has explicit read + list permissions and can
		// get all requests.
		return a.authServer.ListAccessRequests(ctx, req)
	}

	// users can always view their own access requests unless the read or list
	// verbs are explicitly denied
	if req.Filter.User != "" && a.currentUserAction(req.Filter.User) == nil {
		return a.authServer.ListAccessRequests(ctx, req)
	}

	// user does not have read/list permissions and is not specifically requesting only
	// their own requests.  we therefore subselect the filter results to show only those requests
	// that the user *is* allowed to see (specifically, their own requests + requests that they
	// are allowed to review).
	identity := a.context.Identity.GetIdentity()
	checker, err := services.NewReviewPermissionChecker(
		ctx,
		a.authServer,
		a.context.User.GetName(),
		&identity,
	)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// unless the user has allow directives for reviewing, they will never be able to
	// see any requests other than their own.
	if !checker.HasAllowDirectives() && !checker.CanBeDelegator() {
		if req.Filter.User != "" {
			// filter specifies a user, but it wasn't caught by the preceding exception,
			// so just return nothing.
			return &proto.ListAccessRequestsResponse{}, nil
		}
		req.Filter.User = a.context.User.GetName()
		return a.authServer.ListAccessRequests(ctx, req)
	}

	// aggregate all requests that the caller owns and/or is able to review. Note that we perform all filtering via the
	// passed-in matcher since the pagination key format varies by sort index and is an internal implementation detail
	// of the access request cache.
	return a.authServer.ListMatchingAccessRequests(ctx, req, func(accessRequest *types.AccessRequestV3) (matches bool) {
		if accessRequest.GetUser() == a.context.User.GetName() {
			return true
		}

		canReview, _, err := checker.CanReviewRequest(ctx, accessRequest)
		if err != nil {
			a.authServer.logger.WarnContext(ctx, "Failed to evaluate review permissions for user against access request",
				"user", a.context.User.GetName(),
				"access_request", accessRequest.GetName(),
				"error", err,
			)
			return false
		}

		return canReview
	})
}

func (a *ServerWithRoles) CreateAccessRequestV2(ctx context.Context, req types.AccessRequest) (types.AccessRequest, error) {
	// AccessRequests are an internal resource, they should not be owned by the user.
	// However, we did not split cleanly between user-owned and system-owned resources in the past.
	// The same type is currently used both by the user to request access, the access request service to track the
	// review progress, and the cert-issuance logic to grant rights.
	// This leads to a class of bugs where users can see and set internal values and potentially set them.
	// For backward compatibility reasons we must support the old RPC.
	//
	// We can differentiate between a user requesting access, and an admin/test performing operations by looking at the
	// permissions.
	// * If they are using their `access_request.create` right, they are an admin or a system caller.
	//   They should be allowed to set arbitrary values.
	// * If they are creating a pending request for themselves, this is a regular unprivileged user access flow.
	//   They should be restricted to a smaller API and be unable to set other fields.
	//
	// The long-term fix is to split the RPC in two:
	// * CreateAccessRequestV3() implementing a proper CRUD for the internal resource
	// * RequestAccess() used by users to request access, not exposing the internal access request type to the caller.

	if err := a.authorizeAction(types.KindAccessRequest, types.VerbCreate); err != nil {
		// User does not have rights to create arbitrary access requests, but they can still request for themselves
		// under specific conditions.

		if services.IsAccessExplicitlyDenied(err) {
			return nil, trace.Wrap(err, "a rule explicitly denies creating access_requests")
		}
		if a.currentUserAction(req.GetUser()) != nil {
			return nil, trace.Wrap(err, "unprivileged user cannot create requests on the behalf of others")
		}

		return a.createAccessRequestUser(ctx, req)
	}

	// We try to detect if the admin is creating a request for itself or for someone else.
	// If they are requesting for themselves, we go through a usual user-request flow.
	if authz.IsCurrentUser(a.context, req.GetUser()) {
		// This check is not strictly required as a.createAccessRequestUser will force state to Pending
		// but we were throwing an error before, so this is backward compatible.
		if !req.GetState().IsPending() {
			return nil, trace.AccessDenied("cannot create access request for self in non-pending state")
		}

		return a.createAccessRequestUser(ctx, req)
	}

	// This is an admin operation, entering the admin-specific flow.
	resp, err := a.createAccessRequestAdmin(ctx, req)
	return resp, trace.Wrap(err)
}

// createAccessRequestAdmin is used for admin operations on the access_request resource.
// This is used for:
// - local auth, and admin with tctl to create access requests for someone else
// - test fixture creation in unit or integration tests
// This flow is inherently high privilege and should be avoided when possible.
func (a *ServerWithRoles) createAccessRequestAdmin(ctx context.Context, req types.AccessRequest) (types.AccessRequest, error) {
	if !req.GetState().IsPending() {
		if len(a.context.Identity.GetIdentity().ActiveRequests) != 0 {
			return nil, trace.AccessDenied("cannot create access requests in non-pending state while using an access request")
		}

		a.authServer.logger.WarnContext(ctx, "Use of resource-level access request 'create' permission by user to create non-pending access request for user. Creation of non-pending requests will be deprecated in future version of teleport. Consider migrating to a workflow with a separate approval step.",
			"user", a.context.User.GetName(),
			"request_user", req.GetUser(),
		)
	}

	// This request was authorized by allow rules and not ownership, require MFA.
	if err := a.context.AuthorizeAdminAction(); err != nil {
		return nil, trace.Wrap(err)
	}

	// ensure request ID is set server-side
	req.SetName(uuid.Must(uuid.NewV7()).String())

	// Delegation is server-controlled and must not be provided by the caller.
	req.SetDelegation(nil)

	resp, err := a.authServer.CreateAccessRequestV2(ctx, req, a.context.Identity.GetIdentity())
	return resp, trace.Wrap(err)
}

// createAccessRequestUser covers the case when a user is requesting access for themselves.
// They only have access to a limited set of access requests fields.
// The function builds a minimal version of the request, using only fields that the user should set.
// This means internal fields are silently dropped, but this is better than manually checking every field,
// as we would risk introducing a new one and forget to check.
// The long term fix is to introduce a new proto message only containing what the user wants.
func (a *ServerWithRoles) createAccessRequestUser(ctx context.Context, req types.AccessRequest) (types.AccessRequest, error) {
	// Request creation from delegated idenitities is rate limited. Dry-run
	// requests (which are not persisted) do not contribute to the limit.
	if !req.GetDryRun() {
		if err := a.authServer.delegatedAccessRequestLimiter.check(a.context.Identity.GetIdentity()); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	// There's a niche use-case where a user with `user:create` permissions can send access requests as other users.
	// It's unclear if this is ever used, but in this case we want to run MFA checks.
	// We'll potentially want to remove this later.
	if !authz.IsCurrentUser(a.context, req.GetUser()) {
		if err := a.context.AuthorizeAdminAction(); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	cleanedReq := &types.AccessRequestV3{
		Kind:    req.GetKind(),
		SubKind: req.GetSubKind(),
		Version: req.GetVersion(),
		// TODO: remove metadata?
		Metadata: types.Metadata{
			Name: uuid.Must(uuid.NewV7()).String(),
			// Description and Labels should not be used by any official client,
			// but users might have built their own.
			Description: req.GetMetadata().Description,
			Labels:      req.GetMetadata().Labels,
		},
		Spec: types.AccessRequestSpecV3{
			User:  req.GetUser(),
			Roles: req.GetRoles(),
			State: types.RequestState_PENDING,
			// Expires is when the client want their access to expire, this can be lowered server-side.
			// This must not be confused with `Metadata.Expiry`, nor `ResourceExpiry`.
			Expires:                    req.GetAccessExpiry(),
			RequestReason:              req.GetRequestReason(),
			SuggestedReviewers:         req.GetSuggestedReviewers(),
			RequestedResourceIDs:       req.GetRequestedResourceIDs(),
			RequestedResourceAccessIDs: req.GetRequestedResourceAccessIDs(),
			LoginHint:                  req.GetLoginHint(),
			DryRun:                     req.GetDryRun(),
			// MaxDuration is requested by the user but might be lowered later based on the role.
			MaxDuration:     req.GetMaxDuration(),
			AssumeStartTime: req.GetAssumeStartTime(),
			Timing:          req.GetTiming(),
			// For an unknown reason, access requests overload expiry methods and store it in spec.
			// This can be passed by the user in some cases, so it's propagated.
			ResourceExpiry: new(req.Expiry()),
			RequestKind:    req.GetRequestKind(),
		},
	}

	resp, err := a.authServer.CreateAccessRequestV2(ctx, cleanedReq, a.context.Identity.GetIdentity())
	return resp, trace.Wrap(err)
}

func (a *ServerWithRoles) SetAccessRequestState(ctx context.Context, params types.AccessRequestUpdate) error {
	if err := a.authorizeAction(types.KindAccessRequest, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	if len(a.context.Identity.GetIdentity().ActiveRequests) != 0 {
		return trace.AccessDenied("cannot directly update the state of an access request while using an access request")
	}

	if err := a.context.AuthorizeAdminAction(); err != nil {
		return trace.Wrap(err)
	}

	if params.State.IsPromoted() {
		return trace.BadParameter("state promoted can be only set when promoting to access list")
	}

	// load the request to verify additional access-control limits
	reqs, err := a.GetAccessRequests(ctx, types.AccessRequestFilter{
		ID: params.RequestID,
	})
	if err != nil {
		return trace.Wrap(err)
	}

	if len(reqs) < 1 {
		return trace.NotFound("cannot set state of access request %q (not found)", params.RequestID)
	}

	if authz.IsCurrentUser(a.context, reqs[0].GetUser()) {
		return trace.AccessDenied("directly updating the state of your own access requests is not permitted")
	}

	return a.authServer.SetAccessRequestState(ctx, params)
}

// AuthorizeAccessReviewRequest checks if the current user is allowed to submit the given access review request.
func AuthorizeAccessReviewRequest(context authz.Context, params types.AccessReviewSubmission) error {
	// review author must match calling user, except in the case of the builtin admin role. we make this
	// exception in order to allow for convenient testing with local tctl connections.
	if !authz.HasBuiltinRole(context, string(types.RoleAdmin)) {
		if params.Review.Author != context.User.GetName() {
			return trace.AccessDenied("user %q cannot submit reviews on behalf of %q", context.User.GetName(), params.Review.Author)
		}

		// MaybeCanReviewRequests returns false positives, but it will tell us
		// if the user definitely can't review requests, which saves a lot of work.
		if !context.Checker.MaybeCanReviewRequests() && !context.Checker.CanBeDelegator() {
			return trace.AccessDenied("user %q cannot submit reviews", context.User.GetName())
		}
	}

	return nil
}

// AuthorizeAccessReviewRequestSubmittedForUser validates that the calling user (eg. teleport access plugin)
// has sufficient permissions to submit review for the actual author.
func (a *ServerWithRoles) AuthorizeAccessReviewRequestSubmittedForUser(ctx context.Context, params types.AccessReviewSubmission) error {
	if params.Review.SubmittedBy != a.context.User.GetName() {
		return trace.AccessDenied("user %q cannot submit reviews on behalf of %q", a.context.User.GetName(), params.Review.SubmittedBy)
	}

	// Calling user should have the ability to read/list users.
	// We must check that the `Author` user exists, and this check
	// prevents disclosing more information than what the caller should already know.
	if err := a.authorizeAction(types.KindUser, types.VerbRead); err != nil {
		return trace.Wrap(err)
	}

	user, err := a.authServer.GetUser(ctx, params.Review.Author, false)
	if err != nil {
		a.authServer.logger.ErrorContext(ctx, "Could not submit review for another user, the user could not be fetched from local store",
			"submitter", a.context.User.GetName(),
			"submitted_for_user", params.Review.Author,
			"error", err,
		)
		return trace.AccessDenied("user %q cannot submit reviews for %q, user could not be fetched from local store",
			a.context.User.GetName(),
			params.Review.Author,
		)
	}

	if err := a.context.Checker.CheckSubmitForUser(a.context.User, user); err != nil {
		a.authServer.logger.ErrorContext(ctx, "Could not submit review for another user, invalid permissions",
			"submitter", a.context.User.GetName(),
			"submitted_for_user", params.Review.Author,
			"error", err,
		)
		return trace.AccessDenied("user %q cannot submit reviews for %q", a.context.User.GetName(), params.Review.Author)
	}
	return nil
}

func (a *ServerWithRoles) SubmitAccessReview(ctx context.Context, submission types.AccessReviewSubmission) (types.AccessRequest, error) {
	// Prevent users from submitting access reviews with the "promoted" state.
	// Promotion is only allowed by AccessRequestPromote API in the Enterprise module.
	if submission.Review.ProposedState.IsPromoted() {
		return nil, trace.BadParameter("state promoted can be only set when promoting to access list")
	}

	// review author defaults to username of caller.
	if submission.Review.Author == "" {
		submission.Review.Author = a.context.User.GetName()
	}

	// If the review is submitted on behalf of the author (eg. plugin submitting for a human user),
	// we must check the caller has proper permissions to submit for other users.
	if submission.Review.SubmittedOnBehalfOfAuthor {
		// submitter defaults to username of caller.
		if submission.Review.SubmittedBy == "" {
			submission.Review.SubmittedBy = a.context.User.GetName()
		}

		if submission.Review.GrantedTraits != nil {
			return nil, trace.AccessDenied("granted_traits is not allowed when submitting on behalf of another user")
		}

		if err := a.AuthorizeAccessReviewRequestSubmittedForUser(ctx, submission); err != nil {
			return nil, trace.Wrap(err)
		}
	} else {
		submission.Review.SubmittedBy = ""

		if err := AuthorizeAccessReviewRequest(a.context, submission); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	if err := a.context.AuthorizeAdminAction(); err != nil {
		return nil, trace.Wrap(err)
	}

	// note that we haven't actually enforced any access-control other than requiring
	// the author field to match the calling user.  fine-grained permissions are evaluated
	// under optimistic locking at the level of the backend service.  the correctness of the
	// author field is all that needs to be enforced at this level.
	//
	// If the calling user (eg. plugin) is submitting for another user,
	// the author field will not match the calling user.
	// Instead, we enforce that the caller has proper `submit_for_users` permissions.
	// Since the calling identity does not match the author for this case, we pass in a nil identity
	// to prevent incorrect identity correlation.
	if submission.Review.SubmittedBy != "" {
		return a.authServer.submitAccessReview(ctx, submission, nil)
	}

	identity := a.context.Identity.GetIdentity()
	return a.authServer.submitAccessReview(ctx, submission, &identity)
}

func (a *ScopedServerWithRoles) GetAccessCapabilities(ctx context.Context, req types.AccessCapabilitiesRequest) (*types.AccessCapabilities, error) {
	if unscoped, ok := a.UnscopedServerWithRoles(); ok {
		return unscoped.GetAccessCapabilities(ctx, req)
	}

	if a.scopedContext.User == nil {
		return nil, trace.AccessDenied(
			"access capabilities can only be retrieved by scoped identities if they are users",
		)
	}

	// default to checking the capabilities of the caller
	if req.User == "" {
		req.User = a.scopedContext.User.GetName()
	}

	// Scoped identities can only check their own capabilities
	if err := a.scopedCurrentUserAction(req.User); err != nil {
		return nil, trace.Wrap(err)
	}

	// TODO(bl-nero): Implement once it's supported by the backend. Currently,
	// there's no concept of scoped access requests.
	return &types.AccessCapabilities{}, nil
}

func (a *ServerWithRoles) GetAccessCapabilities(ctx context.Context, req types.AccessCapabilitiesRequest) (*types.AccessCapabilities, error) {
	// default to checking the capabilities of the caller
	if req.User == "" {
		req.User = a.context.User.GetName()
	}

	// all users can check their own capabilities
	if a.currentUserAction(req.User) != nil {
		if err := a.authorizeAction(types.KindUser, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
		if err := a.authorizeAction(types.KindRole, types.VerbList, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	return a.authServer.GetAccessCapabilities(ctx, req)
}

// GetRemoteAccessCapabilities computes and returns what remote roles the user
// needs to assume in order access resources in this cluster. In order to do so,
// the method will:
//   - maps the supplied remote search_as roles into local roles,
//   - computes which subset of the local search_as roles are required to access
//     the target resources, and finally
//   - maps the required local roles *back* onto a subset of the supplied remote
//     roles
func (a *ServerWithRoles) GetRemoteAccessCapabilities(ctx context.Context, req types.RemoteAccessCapabilitiesRequest) (*types.RemoteAccessCapabilities, error) {
	if !authz.IsRemoteUser(a.context) {
		return nil, trace.AccessDenied("only remote users can invoke GetRemoteAccessCapabilities")
	}

	localIdentity := a.context.Identity.GetIdentity()
	remoteIdentity := a.context.UnmappedIdentity.GetIdentity()

	if req.User == "" {
		req.User = remoteIdentity.Username
	}
	if req.User != remoteIdentity.Username {
		return nil, trace.AccessDenied("users may only query their own access")
	}

	remoteCluster, err := a.authServer.GetCertAuthority(ctx, types.CertAuthID{
		Type:        types.UserCA,
		ClusterName: localIdentity.RouteToCluster,
	}, false /* do not load keys */)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	localSearchAsRoles, err := services.MapRoles(remoteCluster.GetRoleMap(), req.SearchAsRoles)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if len(localSearchAsRoles) == 0 {
		return &types.RemoteAccessCapabilities{ApplicableRolesForResources: []string{}}, nil
	}

	a.authServer.logger.DebugContext(ctx, "Mapped search_as roles",
		"remote_roles", req.SearchAsRoles,
		"local_roles", localSearchAsRoles)

	localAccessRoles, err := services.PruneMappedSearchAsRoles(ctx, a.authServer.clock, a.authServer, a.context.User, localSearchAsRoles, types.CombineAsResourceAccessIDs(req.ResourceIDs, req.ResourceAccessIds), "")
	if err != nil {
		return nil, trace.Wrap(err)
	}

	a.authServer.logger.DebugContext(ctx, "Pruned search_as roles",
		"remote_roles", req.SearchAsRoles,
		"local_roles", localSearchAsRoles,
		"local_access_roles", localAccessRoles)

	remoteAccessRoles, err := services.UnmapRoles(remoteCluster.GetRoleMap(), req.SearchAsRoles, localAccessRoles)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	a.authServer.logger.DebugContext(ctx, "Mapped local access roles to remote access roles",
		"local_access_roles", localAccessRoles,
		"remote_access_roles", remoteAccessRoles)

	caps := &types.RemoteAccessCapabilities{
		ApplicableRolesForResources: remoteAccessRoles,
	}
	return caps, nil
}

// GetPluginData loads all plugin data matching the supplied filter.
func (a *ServerWithRoles) GetPluginData(ctx context.Context, filter types.PluginDataFilter) ([]types.PluginData, error) {
	switch filter.Kind {
	case types.KindAccessRequest, types.KindAccessList:
		// for backwards compatibility, we allow list/read against kinds to also grant list/read for
		// access request related plugin data.
		if a.authorizeAction(filter.Kind, types.VerbList) != nil {
			if err := a.authorizeAction(types.KindAccessPluginData, types.VerbList); err != nil {
				return nil, trace.Wrap(err)
			}
		}
		if a.authorizeAction(filter.Kind, types.VerbRead) != nil {
			if err := a.authorizeAction(types.KindAccessPluginData, types.VerbRead); err != nil {
				return nil, trace.Wrap(err)
			}
		}
		return a.authServer.GetPluginData(ctx, filter)
	default:
		return nil, trace.BadParameter("unsupported resource kind %q", filter.Kind)
	}
}

// UpdatePluginData updates a per-resource PluginData entry.
func (a *ServerWithRoles) UpdatePluginData(ctx context.Context, params types.PluginDataUpdateParams) error {
	switch params.Kind {
	case types.KindAccessRequest, types.KindAccessList:
		// for backwards compatibility, we allow update against access requests to also grant update for
		// access request related plugin data.
		if a.authorizeAction(params.Kind, types.VerbUpdate) != nil {
			if err := a.authorizeAction(types.KindAccessPluginData, types.VerbUpdate); err != nil {
				return trace.Wrap(err)
			}
		}
		return a.authServer.UpdatePluginData(ctx, params)
	default:
		return trace.BadParameter("unsupported resource kind %q", params.Kind)
	}
}

// Ping gets basic info about the auth server.
func (a *ServerWithRoles) Ping(ctx context.Context) (proto.PingResponse, error) {
	return a.ScopedServerWithRoles().Ping(ctx)
}

// Ping gets basic info about the auth server.
func (a *ScopedServerWithRoles) Ping(ctx context.Context) (proto.PingResponse, error) {
	// The Ping method does not require special permissions since it only returns
	// basic status information.  This is an intentional design choice.  Alternative
	// methods should be used for relaying any sensitive information.
	return a.authServer.Ping(ctx)
}

func (a *ServerWithRoles) DeleteAccessRequest(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindAccessRequest, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteAccessRequest(ctx, name)
}

// GetCurrentUserRoles returns current user's roles.
func (a *ServerWithRoles) GetCurrentUserRoles(ctx context.Context) ([]types.Role, error) {
	roleNames := a.context.User.GetRoles()
	roles := make([]types.Role, 0, len(roleNames))
	for _, roleName := range roleNames {
		role, err := a.GetRole(ctx, roleName)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		roles = append(roles, role)
	}
	return roles, nil
}

// desiredAccessInfo inspects the current request to determine which access
// information (roles, traits, and allowed resource IDs) the requesting user
// wants to be present on the resulting certificate. This does not attempt to
// determine if the user is allowed to assume the returned roles. Will set
// `req.AccessRequests` and potentially shorten `req.Expires` based on the
// access request expirations.
func (a *ScopedServerWithRoles) desiredAccessInfo(ctx context.Context, req *proto.UserCertsRequest, user services.UserState) (*services.AccessInfo, error) {
	if req.Username != a.scopedContext.User.GetName() {
		if isRoleImpersonation(*req) {
			a.authServer.logger.WarnContext(ctx, "User tried to issue a cert for another user while adding role requests",
				"user", a.scopedContext.User.GetName(),
				"requested_user", req.Username,
			)
			return nil, trace.AccessDenied("User %v tried to issue a cert for %v and added role requests. This is not supported.", a.scopedContext.User.GetName(), req.Username)
		}
		if len(req.AccessRequests) > 0 {
			a.authServer.logger.WarnContext(ctx, "User tried to issue a cert for another user while adding access requests",
				"user", a.scopedContext.User.GetName(),
				"requested_user", req.Username,
			)
			return nil, trace.AccessDenied("User %v tried to issue a cert for %v and added access requests. This is not supported.", a.scopedContext.User.GetName(), req.Username)
		}
		return a.desiredAccessInfoForImpersonation(user)
	}
	if isRoleImpersonation(*req) {
		if len(req.AccessRequests) > 0 {
			a.authServer.logger.WarnContext(ctx, "User tried to issue a cert with both role and access requests", "user", a.scopedContext.User.GetName())
			return nil, trace.AccessDenied("User %v tried to issue a cert with both role and access requests. This is not supported.", a.scopedContext.User.GetName())
		}
		return a.desiredAccessInfoForRoleRequest(req, user)
	}
	return a.desiredAccessInfoForUser(ctx, req, user)
}

// desiredAccessInfoForImpersonation returns the desired AccessInfo for an
// impersonation request.
func (a *ScopedServerWithRoles) desiredAccessInfoForImpersonation(user services.UserState) (*services.AccessInfo, error) {
	return &services.AccessInfo{
		Username:   user.GetName(),
		Roles:      user.GetRoles(),
		Traits:     user.GetTraits(),
		Delegation: user.GetDelegation(),
	}, nil
}

// desiredAccessInfoForRoleRequest returns the desired roles for a role request.
func (a *ScopedServerWithRoles) desiredAccessInfoForRoleRequest(req *proto.UserCertsRequest, user services.UserState) (*services.AccessInfo, error) {
	// If UseRoleRequests is set, make sure we don't return unusable certs: an
	// identity without roles can't be parsed.
	if len(req.RoleRequests) == 0 {
		return nil, trace.BadParameter("at least one role request is required")
	}

	// If role requests are provided, attempt to satisfy them instead of
	// pulling them directly from the logged in identity. Role requests
	// are intended to reduce allowed permissions so we'll accept them
	// as-is for now (and ensure the user is allowed to assume them
	// later).
	//
	// Traits are copied across from the impersonating user so that role
	// variables within the impersonated role behave as expected.
	return &services.AccessInfo{
		Username:   user.GetName(),
		Roles:      req.RoleRequests,
		Traits:     user.GetTraits(),
		Delegation: user.GetDelegation(),
	}, nil
}

// desiredAccessInfoForUser returns the desired AccessInfo
// cert request which may contain access requests.
func (a *ScopedServerWithRoles) desiredAccessInfoForUser(ctx context.Context, req *proto.UserCertsRequest, user services.UserState) (*services.AccessInfo, error) {
	currentIdentity := a.scopedContext.Identity.GetIdentity()

	// Start with the base AccessInfo for current logged-in identity, before
	// considering new or dropped access requests. This will include roles from
	// currently assumed role access requests, and allowed resources from
	// currently assumed resource access requests.
	accessInfo, err := services.AccessInfoFromLocalTLSIdentity(currentIdentity)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if dropAnyRequests := len(req.DropAccessRequests) > 0; dropAnyRequests {
		// When dropping access requests, reset to the base roles and traits
		// from a freshly regenerated user login state, which extends user object
		// by roles and traits granted through access lists. The login state is
		// regenerated rather than read from the backend because the user may
		// have been modified since it was last computed, leaving the stored
		// user_login_state stale. Using the raw user object here instead
		// would strip access list grants from the reissued certificate.
		userState, err := a.authServer.regenerateUserLoginState(ctx, user.GetName())
		if err != nil {
			return nil, trace.Wrap(err)
		}
		accessInfo = services.AccessInfoFromUserState(userState)

		// Check for ["*"] as special case to drop all requests.
		if len(req.DropAccessRequests) == 1 && req.DropAccessRequests[0] == "*" {
			// Removing all access requests from cert, return early with base roles
			// for the user. Make sure to clear req.AccessRequests, or these will be
			// encoded in the cert.
			req.AccessRequests = nil
			return accessInfo, nil
		}
	}

	// Build a list of access request IDs which we need to fetch and apply to
	// the new cert request.
	var finalRequestIDs []string
	for _, requestList := range [][]string{currentIdentity.ActiveRequests, req.AccessRequests} {
		for _, reqID := range requestList {
			if !slices.Contains(req.DropAccessRequests, reqID) {
				finalRequestIDs = append(finalRequestIDs, reqID)
			}
		}
	}
	finalRequestIDs = apiutils.Deduplicate(finalRequestIDs)

	// Replace req.AccessRequests with final filtered values, these will be
	// encoded into the cert.
	req.AccessRequests = finalRequestIDs

	// Reset the resource restrictions, we are going to iterate all access
	// requests below, if there are any resource requests this will be set.
	accessInfo.AllowedResourceAccessIDs = nil

	reviewTraits := make([][]*types.GrantedTrait, len(finalRequestIDs))

	for i, reqID := range finalRequestIDs {
		// Fetch and validate the access request for this user.
		accessRequest, err := a.authServer.getValidatedAccessRequest(ctx, currentIdentity, req.Username, reqID)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		// Legacy requests retain the SessionTTL set at creation, which is already capped by
		// the requesting identity's expiration, so they do not need this additional check.
		// Scheduled access requests however need to recompute SessionTTL when assumed, so reject
		// expired identities and cap the requested certificate's expiration at the current
		// identity's expiration.
		if accessRequest.GetTiming().GetScheduled() != nil {
			now := a.authServer.clock.Now().UTC()
			if !currentIdentity.Expires.After(now) {
				return nil, trace.Wrap(client.ErrClientCredentialsHaveExpired)
			}
			if currentIdentity.Expires.Before(req.Expires) {
				req.Expires = currentIdentity.Expires
			}
		}

		// Cannot generate a cert that would outlive the access request.
		if accessRequest.GetAccessExpiry().Before(req.Expires) {
			req.Expires = accessRequest.GetAccessExpiry()
		}

		// Merge requested roles from all access requests.
		accessInfo.Roles = append(accessInfo.Roles, accessRequest.GetRoles()...)

		// Make sure only 1 access request includes resource restrictions. There
		// is not a logical way to merge resource access requests, e.g. if a
		// user requested "node1" with role "user" and "node2" with role "admin".
		if requestedResourceIDs := accessRequest.GetAllRequestedResourceIDs(); len(requestedResourceIDs) > 0 {
			if len(accessInfo.AllowedResourceAccessIDs) > 0 {
				return nil, trace.BadParameter("cannot generate certificate with multiple resource access requests")
			}
			accessInfo.AllowedResourceAccessIDs = requestedResourceIDs
		}

		if a.authServer.unstableFeatures.ReviewTraits {
			reviewTraits[i] = grantedTraits(accessRequest)
		}
	}
	accessInfo.Roles = apiutils.Deduplicate(accessInfo.Roles)

	if a.authServer.unstableFeatures.ReviewTraits {
		// request-granted traits are the intersection of traits granted for every role
		requestGrantedTraits := unionGrantedTraits(reviewTraits...)
		// cert traits are the union of the standing user traits, and the request-granted ones
		accessInfo.Traits = unionTraits(accessInfo.Traits, wrappers.Traits(grantedTraitsToMap(requestGrantedTraits)))
	}

	return accessInfo, nil
}

func grantedTraits(ar types.AccessRequest) []*types.GrantedTrait {
	reviews := ar.GetReviews()
	reviewTraits := make([][]*types.GrantedTrait, 0, len(reviews))
	for _, review := range ar.GetReviews() {
		// Only approved reviews grant traits.
		// Other reviews should be rejected by the auth but we double-check.
		if review.ProposedState == types.RequestState_APPROVED {
			reviewTraits = append(reviewTraits, review.GrantedTraits)
		}
	}

	return intersectGrantedTraits(reviewTraits...)
}

// grantedTraitsToMap deduplicates and indexes granted traits by name.
func grantedTraitsToMap(traits []*types.GrantedTrait) map[string][]string {
	m := make(map[string][]string, len(traits))
	for _, trait := range traits {
		if trait == nil {
			continue
		}
		m[trait.Name] = apiutils.Deduplicate(append(m[trait.Name], trait.Values...))
	}
	return m
}

// intersectGrantedTraits computes the intersection of all traits: a trait
// name is kept only if present in every supplied set, and its values are
// the intersection of the values for that name across all sets. Ordering of
// the result is not guaranteed.
func intersectGrantedTraits(allRoleTraits ...[]*types.GrantedTrait) []*types.GrantedTrait {
	if len(allRoleTraits) == 0 {
		return nil
	}

	// fast path: nothing to intersect against, avoid rebuilding the slice.
	if len(allRoleTraits) == 1 {
		return allRoleTraits[0]
	}

	intersected := grantedTraitsToMap(allRoleTraits[0])
	for _, roleTraits := range allRoleTraits[1:] {
		roleValues := grantedTraitsToMap(roleTraits)

		maps.DeleteFunc(intersected, func(name string, values []string) bool {
			common := slices.DeleteFunc(values, func(v string) bool {
				return !slices.Contains(roleValues[name], v)
			})
			intersected[name] = common
			return len(common) == 0
		})
	}

	result := make([]*types.GrantedTrait, 0, len(intersected))
	for name, values := range intersected {
		result = append(result, &types.GrantedTrait{Name: name, Values: values})
	}

	return result
}

// unionGrantedTraits computes the union of all granted traits.
func unionGrantedTraits(allTraits ...[]*types.GrantedTrait) []*types.GrantedTrait {
	var order []string
	valuesByName := make(map[string][]string)

	for _, traits := range allTraits {
		for _, trait := range traits {
			if trait == nil {
				continue
			}
			if _, ok := valuesByName[trait.Name]; !ok {
				order = append(order, trait.Name)
			}
			valuesByName[trait.Name] = apiutils.Deduplicate(append(valuesByName[trait.Name], trait.Values...))
		}
	}

	result := make([]*types.GrantedTrait, 0, len(order))
	for _, name := range order {
		result = append(result, &types.GrantedTrait{Name: name, Values: valuesByName[name]})
	}
	return result
}

// unionTraits computes the union of all traits.
func unionTraits(allTraits ...wrappers.Traits) wrappers.Traits {
	unionedTraits := make(wrappers.Traits)

	for _, traits := range allTraits {
		for key, values := range traits {
			unionedTraits[key] = apiutils.Deduplicate(append(unionedTraits[key], values...))
		}
	}

	return unionedTraits
}

// GenerateUserCerts generates users certificates
func (a *ServerWithRoles) GenerateUserCerts(ctx context.Context, req proto.UserCertsRequest) (*proto.Certs, error) {
	// Delegate to ScopedServerWithRoles, which holds the source of truth for generateUserCerts.
	return a.ScopedServerWithRoles().GenerateUserCerts(ctx, req)
}

// GenerateUserCerts generates users certificates. Scoped identities are currently limited to
// generating kubernetes and app certificates.
func (a *ScopedServerWithRoles) GenerateUserCerts(ctx context.Context, req proto.UserCertsRequest) (*proto.Certs, error) {
	identity := a.scopedContext.Identity.GetIdentity()
	return a.generateUserCerts(ctx, req, certRequestDeviceExtensions(identity.DeviceExtensions))
}

func isRoleImpersonation(req proto.UserCertsRequest) bool {
	// For now, either req.UseRoleRequests or len(req.RoleRequests) > 0
	// indicates that role impersonation is being used.
	// In Teleport 14.0.0, make using len(req.RoleRequests) > 0 without
	// req.UseRoleRequests an error. This will simplify logic throughout
	// by having a clear indicator of whether role impersonation is in use
	// and make this helper redundant.
	return req.UseRoleRequests || len(req.RoleRequests) > 0
}

// getBotName returns the name of the bot embedded in the user metadata, if any.
// For non-bot users, returns "".
func getBotName(user services.UserState) string {
	name, ok := user.GetLabel(types.BotLabel)
	if ok {
		return name
	}

	return ""
}

// getBotScope returns the scope of the bot embedded in the user metadata, if
// any. For unscoped bots and non-bot users, returns "".
func getBotScope(user services.UserState) string {
	scope, ok := user.GetLabel(types.BotScopeLabel)
	if ok {
		return scope
	}

	return ""
}

func (a *ScopedServerWithRoles) generateUserCerts(ctx context.Context, req proto.UserCertsRequest, opts ...certRequestOption) (*proto.Certs, error) {
	// Device trust: authorize device before issuing certificates.
	readOnlyAuthPref, err := a.authServer.GetReadOnlyAuthPreference(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if err := verifyUserDeviceForCertIssuance(ctx, a.scopedContext.Identity.GetIdentity(), req.Usage, readOnlyAuthPref.GetDeviceTrust()); err != nil {
		return nil, trace.Wrap(err)
	}

	var verifiedMFADeviceID string
	if req.MFAResponse != nil {
		requiredExt := &mfav1.ChallengeExtensions{
			AllowReuse: mfav1.ChallengeAllowReuse_CHALLENGE_ALLOW_REUSE_NO,
		}
		if req.AllowsMFAReuse() {
			requiredExt.AllowReuse = mfav1.ChallengeAllowReuse_CHALLENGE_ALLOW_REUSE_YES
		}
		switch req.RequesterName {
		case proto.UserCertsRequest_TSH_KUBE_LOCAL_PROXY_MULTI:
			requiredExt.Scope = mfav1.ChallengeScope_CHALLENGE_SCOPE_KUBE_LOCAL_PROXY_MULTI
		case proto.UserCertsRequest_TSH_APP_LOCAL_PROXY_MULTI:
			requiredExt.Scope = mfav1.ChallengeScope_CHALLENGE_SCOPE_APP_LOCAL_PROXY_MULTI
		default:
			requiredExt.Scope = mfav1.ChallengeScope_CHALLENGE_SCOPE_USER_SESSION
		}
		mfaData, err := a.authServer.ValidateMFAAuthResponse(ctx, req.GetMFAResponse(), req.Username, requiredExt)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		verifiedMFADeviceID = mfaData.Device.Id
	}

	var unscopedCtx *authz.Context
	isScoped := true
	var unscopedSWR *ServerWithRoles
	if uc, ok := a.scopedContext.UnscopedContext(); ok {
		unscopedCtx = uc
		isScoped = false
		unscopedSWR, _ = a.UnscopedServerWithRoles()
	}

	if isScoped {
		isKubeCert := req.Usage == proto.UserCertsRequest_Kubernetes && req.KubernetesCluster != ""
		isAppCert := req.Usage == proto.UserCertsRequest_App
		if !isKubeCert && !isAppCert {
			// TODO (eriktate/scopes): Remove this restriction once we have more thorough support for scopes with other usages.
			// For now this is out of an abundance of caution to prevent scoped identities from generating user certs for
			// usages that have not been fully thought through or tested yet.
			return nil, trace.Wrap(services.ErrScopedIdentity, "generating scoped user cert for unsupported usage %q", req.Usage)
		}
	}

	hasAdminRole := !isScoped && authz.HasBuiltinRole(*unscopedCtx, string(types.RoleAdmin))
	// only unscoped identities can impersonate
	canImpersonate := !isScoped && (hasAdminRole || unscopedCtx.Checker.CanImpersonateSomeone())

	// this prevents clients who have no chance at getting a cert and impersonating anyone
	// from enumerating local users and hitting database
	if !canImpersonate && req.Username != a.scopedContext.User.GetName() {
		return nil, trace.AccessDenied("access denied: impersonation is not allowed")
	}

	if a.scopedContext.Identity.GetIdentity().DisallowReissue {
		return nil, trace.AccessDenied("access denied: identity is not allowed to reissue certificates")
	}

	// Prohibit recursive impersonation behavior:
	//
	// Alice can impersonate Bob
	// Bob can impersonate Grace <- this code block prohibits the escape
	//
	// Allow cases:
	//
	// Alice can impersonate Bob
	//
	// Bob (impersonated by Alice) can renew the cert with route to cluster
	//
	// Similarly, for role requests, Alice is allowed to request roles `access`
	// and `ci`, however these impersonated identities, Alice(access) and
	// Alice(ci), should not be able to issue any new certificates.
	//
	if a.scopedContext.Identity.GetIdentity().Impersonator != "" {
		if len(req.AccessRequests) > 0 {
			return nil, trace.AccessDenied("access denied: impersonated user can not request new roles")
		}
		if isRoleImpersonation(req) {
			// Disallow role impersonated certs from performing further role
			// impersonation, to reduce the risk of privilege escalation.
			return nil, trace.AccessDenied("access denied: impersonated roles can not request other roles")
		}
		if req.Username != a.scopedContext.User.GetName() {
			return nil, trace.AccessDenied("access denied: impersonated user can not impersonate anyone else")
		}
	}

	// Extract the user and role set for whom the certificate will be generated.
	// This should be safe since this is typically done against a local user.
	//
	// This call bypasses RBAC check for users read on purpose.
	// Users who are allowed to impersonate other users might not have
	// permissions to read user data.
	user, err := a.authServer.GetUser(ctx, req.Username, false)
	if err != nil {
		a.authServer.logger.DebugContext(ctx, "Could not impersonate user, the user could not be fetched from local store",
			"error", err,
			"user", req.Username,
		)
		return nil, trace.AccessDenied("access denied")
	}

	// Note that user and their login states can be out of sync in the backend.
	// For example, GitHub identities obtained from GitHub proxy OAuth flow are
	// preserved in user login state, where local users may get updated roles
	// from ConnectMyComputer setup. So here we retrieve additional fields from
	// user login state. Ideally we should solve this some other way.
	if githubIdentities := user.GetGithubIdentities(); len(githubIdentities) == 0 {
		uls, err := a.authServer.Services.GetUserLoginState(ctx, user.GetName())
		if trace.IsNotFound(err) {
			// Nothing to do.
		} else if err != nil {
			return nil, trace.Wrap(err, "updating GitHub identities")
		} else if githubIdentities := uls.GetGithubIdentities(); len(githubIdentities) > 0 {
			user.SetGithubIdentities(githubIdentities)
		}
	}

	// Do not allow SSO users to be impersonated.
	if req.Username != a.scopedContext.User.GetName() && user.GetUserType() == types.UserTypeSSO {
		a.authServer.logger.WarnContext(ctx, "User tried to issue a cert for externally managed user",
			"user", a.scopedContext.User.GetName(),
			"external_user", req.Username,
		)
		return nil, trace.AccessDenied("access denied")
	}

	// The encryption key belongs to the caller's session, so only certificates
	// of the caller carry it.
	var encryptionKeyID string
	// For users renewing certificates limit the TTL to the duration of the session, to prevent
	// users renewing certificates forever.
	if req.Username == a.scopedContext.User.GetName() {
		identity := a.scopedContext.Identity.GetIdentity()
		encryptionKeyID = identity.EncryptionKeyID
		sessionExpires := identity.Expires
		if sessionExpires.IsZero() {
			a.authServer.logger.WarnContext(ctx, "Denied cert issuance for identity with no expiry",
				"identity", identity.Username,
			)
			return nil, trace.AccessDenied("access denied")
		}
		if req.Expires.Before(a.authServer.GetClock().Now()) {
			return nil, trace.Wrap(client.ErrClientCredentialsHaveExpired)
		}

		if identity.Renewable || isRoleImpersonation(req) {
			// Bot self-renewal or role impersonation can request certs with an
			// expiry up to the global maximum allowed value.
			if maxTime := a.authServer.GetClock().Now().Add(defaults.MaxRenewableCertTTL); req.Expires.After(maxTime) {
				req.Expires = maxTime
			}
		} else if !isCertWrittenToDiskFlow(&req) {
			// scoped identities will use the cluster default session TTL since we can't know which scoped role
			// will ultimately be used to permit access
			sessionTTL := readOnlyAuthPref.GetDefaultSessionTTL().Duration()
			if !isScoped {
				// If requested certificate is for a flow that does not involve writing the certificate to disk
				// (e.g. tsh proxy of DB, Kube, App, and AWS App Access using credential process)
				// it is limited by max session ttl or mfa_verification_interval or req.Expires.

				// Calculate the expiration time.
				roleSet, err := services.FetchRolesForUser(user, unscopedSWR)
				if err != nil {
					return nil, trace.Wrap(err)
				}
				// [roleSet.AdjustMFAVerificationInterval] will reduce the adjusted sessionTTL if any of the roles requires
				// MFA tap and `mfa_verification_interval` is set and lower than [roleSet.AdjustSessionTTL].
				sessionTTL = roleSet.AdjustMFAVerificationInterval(
					roleSet.AdjustSessionTTL(sessionTTL),
					readOnlyAuthPref.GetRequireMFAType().IsSessionMFARequired())
			}
			adjustedSessionExpires := a.authServer.GetClock().Now().UTC().Add(sessionTTL)
			if req.Expires.After(adjustedSessionExpires) {
				req.Expires = adjustedSessionExpires
			}
		} else if req.Expires.After(sessionExpires) {
			// Standard user impersonation has an expiry limited to the expiry
			// of the current session. This prevents a user renewing their
			// own certificates indefinitely to avoid re-authenticating.
			req.Expires = sessionExpires
		}
	}

	// If the user is not a user cert renewal (impersonation, etc.), this is an
	// admin action and requires MFA. We would have returned already if this was
	// a scoped identity, so we can assume unscopedCtx.
	if req.Username != a.scopedContext.User.GetName() {
		// Admin action MFA is not used to create mfa verified certs.
		if err := unscopedCtx.AuthorizeAdminAction(); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	// we're going to extend the roles list based on the access requests, so we
	// ensure that all the current requests are added to the new certificate
	// (and are checked again)
	req.AccessRequests = append(req.AccessRequests, a.scopedContext.Identity.GetIdentity().ActiveRequests...)
	if isScoped && len(req.AccessRequests) > 0 {
		return nil, trace.Wrap(services.ErrScopedIdentity, "requesting access requests")
	}
	if req.Username != a.scopedContext.User.GetName() && len(req.AccessRequests) > 0 {
		return nil, trace.AccessDenied("user %q requested cert for %q and included access requests, this is not supported.", a.scopedContext.User.GetName(), req.Username)
	}

	accessInfo, err := a.desiredAccessInfo(ctx, &req, user)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	parsedRoles, err := services.FetchRoleListWithContext(accessInfo.Roles, a.authServer, services.RoleTemplateContext{
		Username: accessInfo.Username,
		Traits:   accessInfo.Traits,
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	// add implicit roles to the set and build a checker
	roleSet := services.NewRoleSet(parsedRoles...)
	clusterName, err := a.authServer.GetClusterName(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	checker := services.NewAccessCheckerWithRoleSet(accessInfo, clusterName.GetClusterName(), roleSet)

	switch {
	case !isScoped && authz.HasBuiltinRole(*unscopedCtx, string(types.RoleAdmin)):
		// builtin admins can impersonate anyone
		// this is required for local tctl commands to work
	case req.Username == a.scopedContext.User.GetName():
		// users can impersonate themselves, but role impersonation requests
		// must be checked.
		if isRoleImpersonation(req) {
			if isScoped {
				return nil, trace.Wrap(services.ErrScopedIdentity, "impersonation not permitted")
			}
			// Note: CheckImpersonateRoles() checks against the _stored_
			// impersonate roles for the user rather than the set available
			// to the current identity. If not explicitly denied (as above),
			// this could allow a role-impersonated certificate to request new
			// certificates with alternate RoleRequests.
			err = unscopedCtx.Checker.CheckImpersonateRoles(a.scopedContext.User, parsedRoles)
			if err != nil {
				a.authServer.logger.WarnContext(ctx, "user request for role impersonation denied",
					"user", a.scopedContext.User.GetName(),
					"error", err,
				)
				err := trace.AccessDenied("user %q has requested role impersonation for %q", a.scopedContext.User.GetName(), accessInfo.Roles)
				if err := a.authServer.emitter.EmitAuditEvent(a.CloseContext(), &apievents.UserLogin{
					Metadata: apievents.Metadata{
						Type: events.UserLoginEvent,
						Code: events.UserLocalLoginFailureCode,
					},
					Method: events.LoginMethodClientCert,
					Status: apievents.Status{
						Success:     false,
						Error:       trace.Unwrap(err).Error(),
						UserMessage: err.Error(),
					},
				}); err != nil {
					a.authServer.logger.WarnContext(ctx, "Failed to emit local login failure event", "error", err)
				}
				return nil, trace.Wrap(err)
			}
		}
	default:
		if isScoped {
			return nil, trace.Wrap(services.ErrScopedIdentity, "impersonation not permitted")
		}
		// check if this user is allowed to impersonate other users
		err = unscopedCtx.Checker.CheckImpersonate(a.scopedContext.User, user, parsedRoles)
		// adjust session TTL based on the impersonated role set limit
		ttl := req.Expires.Sub(a.authServer.GetClock().Now())
		ttl = checker.AdjustSessionTTL(ttl)
		req.Expires = a.authServer.GetClock().Now().Add(ttl)
		if err != nil {
			a.authServer.logger.WarnContext(ctx, "user request for user impersonation denied",
				"user", a.scopedContext.User.GetName(),
				"error", err,
			)
			err := trace.AccessDenied("user %q has requested to generate certs for %q.", a.scopedContext.User.GetName(), accessInfo.Roles)
			if err := a.authServer.emitter.EmitAuditEvent(a.CloseContext(), &apievents.UserLogin{
				Metadata: apievents.Metadata{
					Type: events.UserLoginEvent,
					Code: events.UserLocalLoginFailureCode,
				},
				Method: events.LoginMethodClientCert,
				Status: apievents.Status{
					Success:     false,
					Error:       trace.Unwrap(err).Error(),
					UserMessage: err.Error(),
				},
			}); err != nil {
				a.authServer.logger.WarnContext(ctx, "Failed to emit local login failure event", "error", err)
			}
			return nil, trace.Wrap(err)
		}
	}

	if req.Usage == proto.UserCertsRequest_AccessGraphAPI {
		if !a.authServer.modules.Features().GetEntitlement(entitlements.AccessGraph).Enabled {
			return nil, trace.AccessDenied("access graph requires a Teleport Access Graph license")
		}
		if isScoped {
			return nil, trace.Wrap(services.ErrScopedIdentity, "access graph is not permitted")
		}
		user, err := types.NewUser(req.Username)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		user.SetRoles(accessInfo.Roles)
		user.SetTraits(accessInfo.Traits)
		if err := checker.CheckAccessToRule(
			&services.Context{
				User: user,
			}, apidefaults.Namespace, types.KindAccessGraph, types.VerbRead,
		); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	// Read delegation and beam attribution from the unmapped identity. For a
	// remote (trusted-cluster) caller the role remapping rebuilds a fresh
	// identity that drops these attribution fields, so the original certificate
	// values survive only on the unmapped identity. For local/scoped callers the
	// unmapped identity is identical to the mapped one.
	attributionIdentity := a.scopedContext.Identity.GetIdentity()
	if unscoped, ok := a.scopedContext.UnscopedContext(); ok {
		attributionIdentity = unscoped.UnmappedIdentity.GetIdentity()
	}

	var gitSessionID string
	if req.RouteToGit.Name != "" {
		if req.Usage != proto.UserCertsRequest_Git {
			return nil, trace.BadParameter("RouteToGit requires Usage to be Git")
		}
		// TODO(greedy52) do not allow RouteToGit cert from a web session.

		// Generate a session ID for audit correlation across git operations.
		gitSessionID = uuid.NewString()
	}

	var appSessionID string
	var webSessionID string
	if req.RouteToApp.Name != "" {
		// Create a new app session using the same cert request. The user certs
		// generated below will be linked to this session by the session ID.
		ws, err := a.authServer.CreateAppSessionFromReq(ctx, sessionreq.NewAppSessionRequest{
			NewWebSessionRequest: sessionreq.NewWebSessionRequest{
				User:           req.Username,
				LoginIP:        a.scopedContext.Identity.GetIdentity().LoginIP,
				SessionTTL:     req.Expires.Sub(a.authServer.GetClock().Now()),
				Traits:         accessInfo.Traits,
				Roles:          accessInfo.Roles,
				AccessRequests: req.AccessRequests,
				// Propagate AllowedResourceAccessIDs so the app session cert
				// carries resource-level restrictions from the caller's identity.
				// Without this, checkAllowedResources() at the app service sees an
				// empty list and falls back to role-based checks alone.
				RequestedResourceAccessIDs: accessInfo.AllowedResourceAccessIDs,
				// App sessions created through generateUserCerts are securely contained
				// to the Proxy and Auth roles, and thus should pass hardware key requirements
				// through the "web_session" attestation. User's will be required to provide
				// MFA instead.
				AttestWebSession: true,
				// Propagate delegation and beam attribution from the caller's
				// identity so the app-session cert remains linked to the same
				// delegation session and beam.
				DelegationSessionID: attributionIdentity.DelegationSessionID,
				BeamID:              attributionIdentity.BeamID,
			},
			PublicAddr:        req.RouteToApp.PublicAddr,
			ClusterName:       req.RouteToApp.ClusterName,
			AWSRoleARN:        req.RouteToApp.AWSRoleARN,
			AzureIdentity:     req.RouteToApp.AzureIdentity,
			GCPServiceAccount: req.RouteToApp.GCPServiceAccount,
			MFAVerified:       verifiedMFADeviceID,
			DeviceExtensions:  a.scopedContext.Identity.GetIdentity().DeviceExtensions,
			AppName:           req.RouteToApp.Name,
			TargetScope:       req.RouteToApp.Scope,
			AppURI:            req.RouteToApp.URI,
			AppTargetPort:     int(req.RouteToApp.TargetPort),
			// Propagate the caller's identity so CreateAppSessionFromReq can build a scoped
			// access checker context when the caller is scope-pinned.
			Identity: a.scopedContext.Identity.GetIdentity(),

			BotName:  getBotName(user),
			BotScope: getBotScope(user),
			// Pass through the bot instance ID from the current identity.
			BotInstanceID: a.scopedContext.Identity.GetIdentity().BotInstanceID,
		})
		if err != nil {
			return nil, trace.Wrap(err)
		}
		appSessionID = ws.GetName()
	} else if req.Usage == proto.UserCertsRequest_AccessGraphAPI {
		// If usage is AccessGraphAPI, we need to create a web session
		// so that the proxy can create a client to auth to report usage metrics.
		// The user won't have the cookie so he could not use it.
		wsSession, err := a.authServer.CreateWebSessionFromReq(ctx, NewWebSessionRequest{
			User:             req.Username,
			SessionTTL:       req.Expires.Sub(a.authServer.GetClock().Now()),
			LoginIP:          a.scopedContext.Identity.GetIdentity().LoginIP,
			Roles:            accessInfo.Roles,
			Traits:           accessInfo.Traits,
			LoginTime:        a.authServer.clock.Now().UTC(),
			AccessRequests:   req.AccessRequests,
			AttestWebSession: true,
			Usage:            types.WebSessionUsage_WEB_SESSION_USAGE_ACCESS_GRAPH_API,
		})
		if err != nil {
			return nil, trace.Wrap(err)
		}
		webSessionID = wsSession.GetName()
	}

	var checkerCtx *services.ScopedAccessCheckerContext
	if !isScoped {
		checkerCtx = services.NewScopedAccessCheckerContextFromUnscoped(checker)
	} else {
		checkerCtx = a.scopedContext.CheckerContext
	}
	// Generate certificate, note that the roles TTL will be ignored because
	// the request is coming from "tctl auth sign" itself.
	certReq := cert.Request{
		MFAVerified:                      verifiedMFADeviceID,
		User:                             user,
		TTL:                              req.Expires.Sub(a.authServer.GetClock().Now()),
		Compatibility:                    req.Format,
		SSHPublicKey:                     req.SSHPublicKey,
		TLSPublicKey:                     req.TLSPublicKey,
		SSHPublicKeyAttestationStatement: hardwarekey.AttestationStatementFromProto(req.SSHPublicKeyAttestationStatement),
		TLSPublicKeyAttestationStatement: hardwarekey.AttestationStatementFromProto(req.TLSPublicKeyAttestationStatement),
		OverrideRoleTTL:                  hasAdminRole,
		RouteToCluster:                   req.RouteToCluster,
		RequesterName:                    req.RequesterName,
		KubernetesCluster:                req.KubernetesCluster,
		DBService:                        req.RouteToDatabase.ServiceName,
		DBProtocol:                       req.RouteToDatabase.Protocol,
		DBUser:                           req.RouteToDatabase.Username,
		DBName:                           req.RouteToDatabase.Database,
		DBRoles:                          req.RouteToDatabase.Roles,
		AppSessionID:                     appSessionID,
		AppName:                          req.RouteToApp.Name,
		AppPublicAddr:                    req.RouteToApp.PublicAddr,
		AppURI:                           req.RouteToApp.URI,
		AppTargetPort:                    int(req.RouteToApp.TargetPort),
		AppClusterName:                   req.RouteToApp.ClusterName,
		AWSRoleARN:                       req.RouteToApp.AWSRoleARN,
		AzureIdentity:                    req.RouteToApp.AzureIdentity,
		GCPServiceAccount:                req.RouteToApp.GCPServiceAccount,
		CheckerContext:                   checkerCtx,
		// Copy IP from current identity to the generated certificate, if present,
		// to avoid generateUserCerts() being used to drop IP pinning in the new certificates.
		LoginIP:                a.scopedContext.Identity.GetIdentity().LoginIP,
		Traits:                 accessInfo.Traits,
		ActiveRequests:         req.AccessRequests,
		ConnectionDiagnosticID: req.ConnectionDiagnosticID,
		BotName:                getBotName(user),
		BotScope:               getBotScope(user),

		// Pass through the bot instance ID from the current identity.
		BotInstanceID: a.scopedContext.Identity.GetIdentity().BotInstanceID,
		JoinToken:     a.scopedContext.Identity.GetIdentity().JoinToken,
		// Propagate any join attributes from the current identity to the new
		// identity.
		JoinAttributes: a.scopedContext.Identity.GetIdentity().JoinAttributes,
		WebSessionID:   webSessionID,
		// Propagate delegation and beam attribution from the current identity so
		// reissued certificates remain attributed to the same delegation session
		// and beam.
		DelegationSessionID: attributionIdentity.DelegationSessionID,
		BeamID:              attributionIdentity.BeamID,
		GitServerName:       req.RouteToGit.Name,
		GitSessionID:        gitSessionID,
		EncryptionKeyID:     encryptionKeyID,
	}

	if user.GetName() != a.scopedContext.User.GetName() {
		certReq.Impersonator = a.scopedContext.User.GetName()
	} else if isRoleImpersonation(req) {
		// Role impersonation uses the user's own name as the impersonator value.
		certReq.Impersonator = a.scopedContext.User.GetName()

		// By default, deny reissuing certs to prevent privilege re-escalation.
		// (E.g a cert generated intended for use for Kubernetes Access against
		// a specific cluster could be reissued with a different cluster name.)
		// This can be overridden by the user if they acknowledge the risk and
		// require a certificate which can be reissued (e.g dynamic app access
		// use-case).
		certReq.DisallowReissue = true
		if req.ReissuableRoleImpersonation {
			certReq.DisallowReissue = false
		}
	} else if a.scopedContext.Identity.GetIdentity().Impersonator != "" {
		// impersonating users can receive new certs
		certReq.Impersonator = a.scopedContext.Identity.GetIdentity().Impersonator
	}
	switch req.Usage {
	case proto.UserCertsRequest_Database:
		certReq.Usage = []string{teleport.UsageDatabaseOnly}
	case proto.UserCertsRequest_App:
		certReq.Usage = []string{teleport.UsageAppsOnly}
		certReq.TargetScope = req.RouteToApp.Scope
	case proto.UserCertsRequest_Kubernetes:
		certReq.Usage = []string{teleport.UsageKubeOnly}
	case proto.UserCertsRequest_AccessGraphAPI:
		certReq.Usage = []string{teleport.UsageAccessGraphAPIOnly}
	case proto.UserCertsRequest_SSH:
		// SSH certs are ssh-only by definition, certReq.usage only applies to
		// TLS certs.
	case proto.UserCertsRequest_All:
		// Unrestricted usage.
	case proto.UserCertsRequest_WindowsDesktop:
		// Desktop certs.
		certReq.Usage = []string{teleport.UsageWindowsDesktopOnly}
	case proto.UserCertsRequest_LinuxDesktop:
		// Desktop certs.
		certReq.Usage = []string{teleport.UsageLinuxDesktopOnly}
	case proto.UserCertsRequest_Git:
		certReq.Usage = []string{teleport.UsageGitOnly}
	default:
		return nil, trace.BadParameter("unsupported cert usage %q", req.Usage)
	}
	for _, o := range opts {
		o(&certReq)
	}

	// If the user is renewing a renewable cert, make sure the renewable flag
	// remains for subsequent requests of the primary certificate. The
	// renewable flag should never be carried over for impersonation, role
	// requests, or when the disallow-reissue flag has already been set.
	if a.scopedContext.Identity.GetIdentity().Renewable &&
		req.Username == a.scopedContext.User.GetName() &&
		!isRoleImpersonation(req) &&
		!certReq.DisallowReissue {
		certReq.Renewable = true

		// We've established this is an internal cert renewal, so pass through
		// the BotInternal flag if set.
		if a.scopedContext.Identity.GetIdentity().BotInternal {
			certReq.BotInternal = true
		}
	}

	// If the cert is renewable, process any bot instance updates (generation
	// counter, auth records, etc). `updateBotInstance()` may modify certain
	// `certReq` attributes (generation, botInstanceID).
	var commitFn func() error
	if certReq.Renewable {
		currentIdentityGeneration := a.scopedContext.Identity.GetIdentity().Generation

		// If we're handling a renewal for a bot, we want to return the
		// Host CAs as well as the User CAs.
		if certReq.BotName != "" {
			certReq.IncludeHostCA = true
		}

		// Update the bot instance based on this authentication.
		commitFn, err = a.authServer.updateBotInstance(ctx, &certReq, nil, int32(currentIdentityGeneration))
		if err != nil {
			return nil, trace.Wrap(err)
		}
	}

	certs, err := a.authServer.GenerateUserCerts(ctx, certReq)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if commitFn != nil {
		if err := commitFn(); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	return certs, nil
}

// GetAccessRequestAllowedPromotions returns a list of roles that the user can
// promote to, based on the given access requests.
func (a *ServerWithRoles) GetAccessRequestAllowedPromotions(ctx context.Context, req types.AccessRequest) (*types.AccessRequestAllowedPromotions, error) {
	promotions, err := a.authServer.GetAccessRequestAllowedPromotions(ctx, req)
	return promotions, trace.Wrap(err)
}

// verifyUserDeviceForCertIssuance verifies if the user device is a trusted
// device, in accordance to the certificate usage and the cluster's DeviceTrust
// settings. It's meant to be called before issuing new user certificates.
// Each Node (or access server) verifies the device independently, so this check
// is not paramount to the access system itself, but it stops bad attempts from
// progressing further and provides better feedback than other protocol-specific
// failures.
func verifyUserDeviceForCertIssuance(ctx context.Context, identity tlsca.Identity, usage proto.UserCertsRequest_CertUsage, dt *types.DeviceTrust) error {
	// Ignore App, WindowsDesktop, and LinuxDesktop requests, they do not support device trust.
	if usage == proto.UserCertsRequest_App || usage == proto.UserCertsRequest_WindowsDesktop || usage == proto.UserCertsRequest_LinuxDesktop {
		return nil
	}
	return trace.Wrap(dtauthz.VerifyTLSUser(ctx, dt, identity))
}

func (a *ServerWithRoles) CreateResetPasswordToken(ctx context.Context, req authclient.CreateUserTokenRequest) (types.UserToken, error) {
	if err := a.authorizeAction(types.KindUser, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}

	if a.hasBuiltinRole(types.RoleOkta) {
		return nil, trace.AccessDenied("access denied")
	}

	// Allow reused MFA responses to allow creating a reset token after creating a user.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.CreateResetPasswordToken(ctx, req)
}

func (a *ServerWithRoles) GetResetPasswordToken(ctx context.Context, tokenID string) (types.UserToken, error) {
	// tokens are their own authz mechanism, no need to double check
	return a.authServer.getResetPasswordToken(ctx, tokenID)
}

func (a *ServerWithRoles) ListResetPasswordTokens(ctx context.Context, pageSize int, pageToken string) ([]types.UserToken, string, error) {
	if err := a.authorizeAction(types.KindToken, types.VerbList, types.VerbRead); err != nil {
		return nil, "", trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, "", trace.Wrap(err)
	}

	return a.authServer.ListUserTokens(ctx, pageSize, pageToken)
}

// ChangeUserAuthentication is implemented by AuthService.ChangeUserAuthentication.
func (a *ServerWithRoles) ChangeUserAuthentication(ctx context.Context, req *proto.ChangeUserAuthenticationRequest) (*proto.ChangeUserAuthenticationResponse, error) {
	// Token is its own authentication, no need to double check.
	resp, err := a.authServer.ChangeUserAuthentication(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// We use the presence of a WebAuthn response, along with the absence of a
	// password, as a proxy to determine that a passwordless registration took
	// place, as it is not possible to infer that just from the WebAuthn response.
	isPasswordless := req.NewMFARegisterResponse != nil && len(req.NewPassword) == 0
	if isPasswordless && a.authServer.modules.Features().Cloud {
		if err := a.trySettingConnectorNameToPasswordless(ctx); err != nil {
			a.authServer.logger.ErrorContext(ctx, "Failed to set passwordless as connector name", "error", err)
		}
	}

	return resp, nil
}

// trySettingConnectorNameToPasswordless sets cluster_auth_preference connectorName to `passwordless` when the first cloud user chooses passwordless as the authentication method.
// This simplifies UX for cloud users, as they will not need to select a passwordless connector when logging in.
func (a *ServerWithRoles) trySettingConnectorNameToPasswordless(ctx context.Context) error {
	users, err := a.authServer.GetUsers(ctx, false)
	if err != nil {
		return trace.Wrap(err)
	}

	// Only set the connector name on the first user registration.
	if !hasOneNonPresetUser(a.authServer.modules.BuildType(), users) {
		return nil
	}

	authPreference, err := a.authServer.GetAuthPreference(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	// Don't overwrite an existing connector name.
	if connector := authPreference.GetConnectorName(); connector != "" && connector != constants.LocalConnector {
		return nil
	}

	authPreference.SetConnectorName(constants.PasswordlessConnector)
	_, err = a.authServer.UpdateAuthPreference(ctx, authPreference)
	return trace.Wrap(err)
}

// hasOneNonPresetUser returns true only if there is exactly one non-preset user in the provided list of users.
// This method always compare with the original preset users, and take into account that some preset users may
// have been removed.
func hasOneNonPresetUser(buildType string, users []types.User) bool {
	presets := getPresetUsers(buildType)

	// Exit early if the number of users is greater than the number of presets + 1.
	if len(users) > len(presets)+1 {
		return false
	}

	// We can't simply compare the number of existing users to presets because presets may have been deleted.
	// Hence, we need to check each user to determine if they are a preset user.
	presetMap := make(map[string]struct{}, len(presets))
	for _, preset := range presets {
		presetMap[preset.GetName()] = struct{}{}
	}

	qtyNonPreset := 0
	for _, user := range users {
		if _, isPreset := presetMap[user.GetName()]; !isPreset {
			qtyNonPreset++
		}
		if qtyNonPreset > 1 {
			return false
		}
	}

	return qtyNonPreset == 1
}

// UpsertOIDCConnector creates or updates an OIDC connector.
func (a *ServerWithRoles) UpsertOIDCConnector(ctx context.Context, connector types.OIDCConnector) (types.OIDCConnector, error) {
	if err := a.authConnectorAction(types.KindOIDC, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}
	if err := a.authConnectorAction(types.KindOIDC, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}
	if !a.authServer.modules.Features().GetEntitlement(entitlements.OIDC).Enabled {
		// TODO(zmb3): ideally we would wrap ErrRequiresEnterprise here, but
		// we can't currently propagate wrapped errors across the gRPC boundary,
		// and we want tctl to display a clean user-facing message in this case
		return nil, trace.AccessDenied("OIDC is only available in Teleport Enterprise")
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	upserted, err := a.authServer.UpsertOIDCConnector(ctx, connector)
	return upserted, trace.Wrap(err)
}

// UpdateOIDCConnector updates an existing OIDC connector.
func (a *ServerWithRoles) UpdateOIDCConnector(ctx context.Context, connector types.OIDCConnector) (types.OIDCConnector, error) {
	if err := a.authConnectorAction(types.KindOIDC, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}
	if !a.authServer.modules.Features().GetEntitlement(entitlements.OIDC).Enabled {
		// TODO(zmb3): ideally we would wrap ErrRequiresEnterprise here, but
		// we can't currently propagate wrapped errors across the gRPC boundary,
		// and we want tctl to display a clean user-facing message in this case
		return nil, trace.AccessDenied("OIDC is only available in Teleport Enterprise")
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	updated, err := a.authServer.UpdateOIDCConnector(ctx, connector)
	return updated, trace.Wrap(err)
}

// CreateOIDCConnector creates a new OIDC connector.
func (a *ServerWithRoles) CreateOIDCConnector(ctx context.Context, connector types.OIDCConnector) (types.OIDCConnector, error) {
	if err := a.authConnectorAction(types.KindOIDC, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}
	if !a.authServer.modules.Features().GetEntitlement(entitlements.OIDC).Enabled {
		// TODO(zmb3): ideally we would wrap ErrRequiresEnterprise here, but
		// we can't currently propagate wrapped errors across the gRPC boundary,
		// and we want tctl to display a clean user-facing message in this case
		return nil, trace.AccessDenied("OIDC is only available in Teleport Enterprise")
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	creted, err := a.authServer.CreateOIDCConnector(ctx, connector)
	return creted, trace.Wrap(err)
}

func (a *ServerWithRoles) GetOIDCConnector(ctx context.Context, id string, withSecrets bool) (types.OIDCConnector, error) {
	if err := a.authConnectorAction(types.KindOIDC, types.VerbReadNoSecrets); err != nil {
		return nil, trace.Wrap(err)
	}
	if withSecrets {
		if err := a.authConnectorAction(types.KindOIDC, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.GetOIDCConnector(ctx, id, withSecrets)
}

func (a *ServerWithRoles) GetOIDCConnectors(ctx context.Context, withSecrets bool) ([]types.OIDCConnector, error) {
	if err := a.authConnectorAction(types.KindOIDC, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}
	if err := a.authConnectorAction(types.KindOIDC, types.VerbReadNoSecrets); err != nil {
		return nil, trace.Wrap(err)
	}
	if withSecrets {
		if err := a.authConnectorAction(types.KindOIDC, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.GetOIDCConnectors(ctx, withSecrets)
}

// ListOIDCConnectors returns a page of valid registered connectors.
// withSecrets adds or removes client secret from return results.
func (a *ServerWithRoles) ListOIDCConnectors(ctx context.Context, limit int, start string, withSecrets bool) ([]types.OIDCConnector, string, error) {
	if err := a.authConnectorAction(types.KindOIDC, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}
	if err := a.authConnectorAction(types.KindOIDC, types.VerbReadNoSecrets); err != nil {
		return nil, "", trace.Wrap(err)
	}
	if withSecrets {
		if err := a.authConnectorAction(types.KindOIDC, types.VerbRead); err != nil {
			return nil, "", trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, "", trace.Wrap(err)
		}
	}

	return a.authServer.ListOIDCConnectors(ctx, limit, start, withSecrets)
}

func (a *ServerWithRoles) CreateOIDCAuthRequest(ctx context.Context, req types.OIDCAuthRequest) (*types.OIDCAuthRequest, error) {
	if !a.authServer.modules.Features().GetEntitlement(entitlements.OIDC).Enabled {
		// TODO(zmb3): ideally we would wrap ErrRequiresEnterprise here, but
		// we can't currently propagate wrapped errors across the gRPC boundary,
		// and we want tctl to display a clean user-facing message in this case
		return nil, trace.AccessDenied("OIDC is only available in Teleport Enterprise")
	}

	if err := a.authorizeAction(types.KindOIDCRequest, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminAction(); err != nil {
		return nil, trace.Wrap(err)
	}

	// require additional permissions for executing SSO test flow.
	if req.SSOTestFlow {
		if err := a.authConnectorAction(types.KindOIDC, types.VerbCreate); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	// Only the Proxy service can create web sessions via OIDC connector.
	if req.CreateWebSession && !a.hasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}

	oidcReq, err := a.authServer.CreateOIDCAuthRequest(ctx, req)
	if err != nil {
		if trace.IsNotFound(err) {
			// This flow is triggered via an unauthenticated endpoint, so it's not unusual to see
			// attempts to hit this API with an invalid connector ID. These are not legitimate SSO
			// attempts, so avoid cluttering the audit log with them.
			a.authServer.logger.InfoContext(ctx, "rejecting invalid OIDC auth request", "connector", req.ConnectorID)
		} else {
			emitSSOLoginFailureEvent(a.CloseContext(), a.authServer.emitter, events.LoginMethodOIDC, err, req.SSOTestFlow)
		}
		return nil, trace.Wrap(err)
	}

	return oidcReq, nil
}

// GetOIDCAuthRequest returns OIDC auth request if found.
func (a *ServerWithRoles) GetOIDCAuthRequest(ctx context.Context, id string) (*types.OIDCAuthRequest, error) {
	if err := a.authorizeAction(types.KindOIDCRequest, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetOIDCAuthRequest(ctx, id)
}

func (a *ServerWithRoles) ValidateOIDCAuthCallback(ctx context.Context, q url.Values) (*authclient.OIDCAuthResponse, error) {
	// auth callback is its own authz, no need to check extra permissions
	resp, err := a.authServer.ValidateOIDCAuthCallback(ctx, q)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Only the Proxy service can create web sessions via OIDC connector.
	if resp.Session != nil && !a.hasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}

	return resp, nil
}

func (a *ServerWithRoles) DeleteOIDCConnector(ctx context.Context, connectorID string) error {
	if err := a.authConnectorAction(types.KindOIDC, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteOIDCConnector(ctx, connectorID)
}

// UpsertSAMLConnector creates or updates a SAML connector.
func (a *ServerWithRoles) UpsertSAMLConnector(ctx context.Context, connector types.SAMLConnector) (types.SAMLConnector, error) {
	if !a.authServer.modules.Features().GetEntitlement(entitlements.SAML).Enabled {
		return nil, trace.Wrap(ErrSAMLRequiresEnterprise)
	}

	if err := a.authConnectorAction(types.KindSAML, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.authConnectorAction(types.KindSAML, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	upserted, err := a.authServer.UpsertSAMLConnector(ctx, connector)
	return upserted, trace.Wrap(err)
}

// CreateSAMLConnector creates a new SAML connector.
func (a *ServerWithRoles) CreateSAMLConnector(ctx context.Context, connector types.SAMLConnector) (types.SAMLConnector, error) {
	if !a.authServer.modules.Features().GetEntitlement(entitlements.SAML).Enabled {
		return nil, trace.Wrap(ErrSAMLRequiresEnterprise)
	}

	if err := a.authConnectorAction(types.KindSAML, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	created, err := a.authServer.CreateSAMLConnector(ctx, connector)
	return created, trace.Wrap(err)
}

// UpdateSAMLConnector updates an existing SAML connector
func (a *ServerWithRoles) UpdateSAMLConnector(ctx context.Context, connector types.SAMLConnector) (types.SAMLConnector, error) {
	if !a.authServer.modules.Features().GetEntitlement(entitlements.SAML).Enabled {
		return nil, trace.Wrap(ErrSAMLRequiresEnterprise)
	}

	if err := a.authConnectorAction(types.KindSAML, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	updated, err := a.authServer.UpdateSAMLConnector(ctx, connector)
	return updated, trace.Wrap(err)
}

func (a *ServerWithRoles) GetSAMLConnector(ctx context.Context, id string, withSecrets bool, opts ...types.SAMLConnectorValidationOption) (types.SAMLConnector, error) {
	if err := a.authConnectorAction(types.KindSAML, types.VerbReadNoSecrets); err != nil {
		return nil, trace.Wrap(err)
	}

	if withSecrets {
		if err := a.authConnectorAction(types.KindSAML, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.GetSAMLConnectorWithValidationOptions(ctx, id, withSecrets, opts...)
}

func (a *ServerWithRoles) GetSAMLConnectors(ctx context.Context, withSecrets bool, opts ...types.SAMLConnectorValidationOption) ([]types.SAMLConnector, error) {
	if err := a.authConnectorAction(types.KindSAML, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}
	if err := a.authConnectorAction(types.KindSAML, types.VerbReadNoSecrets); err != nil {
		return nil, trace.Wrap(err)
	}
	if withSecrets {
		if err := a.authConnectorAction(types.KindSAML, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.GetSAMLConnectorsWithValidationOptions(ctx, withSecrets, opts...)
}

// ListSAMLConnectorsWithOptions returns a page of valid registered connectors.
// withSecrets adds or removes client secret from return results.
func (a *ServerWithRoles) ListSAMLConnectorsWithOptions(ctx context.Context, limit int, start string, withSecrets bool, opts ...types.SAMLConnectorValidationOption) ([]types.SAMLConnector, string, error) {
	if err := a.authConnectorAction(types.KindSAML, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}
	if err := a.authConnectorAction(types.KindSAML, types.VerbReadNoSecrets); err != nil {
		return nil, "", trace.Wrap(err)
	}
	if withSecrets {
		if err := a.authConnectorAction(types.KindSAML, types.VerbRead); err != nil {
			return nil, "", trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, "", trace.Wrap(err)
		}
	}

	return a.authServer.ListSAMLConnectorsWithOptions(ctx, limit, start, withSecrets, opts...)
}

func (a *ServerWithRoles) CreateSAMLAuthRequest(ctx context.Context, req types.SAMLAuthRequest) (*types.SAMLAuthRequest, error) {
	if !a.authServer.modules.Features().GetEntitlement(entitlements.SAML).Enabled {
		return nil, trace.Wrap(ErrSAMLRequiresEnterprise)
	}

	if err := a.authorizeAction(types.KindSAMLRequest, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminAction(); err != nil {
		return nil, trace.Wrap(err)
	}

	// require additional permissions for executing SSO test flow.
	if req.SSOTestFlow {
		if err := a.authConnectorAction(types.KindSAML, types.VerbCreate); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	// Only the Proxy service can create web sessions via SAML connector.
	if req.CreateWebSession && !a.hasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}

	samlReq, err := a.authServer.CreateSAMLAuthRequest(ctx, req)
	if err != nil {
		if trace.IsNotFound(err) {
			// This flow is triggered via an unauthenticated endpoint, so it's not unusual to see
			// attempts to hit this API with an invalid connector ID. These are not legitimate SSO
			// attempts, so avoid cluttering the audit log with them.
			a.authServer.logger.InfoContext(ctx, "rejecting invalid SAML auth request", "connector", req.ConnectorID)
		} else {
			emitSSOLoginFailureEvent(a.CloseContext(), a.authServer.emitter, events.LoginMethodSAML, err, req.SSOTestFlow)
		}
		return nil, trace.Wrap(err)
	}

	return samlReq, nil
}

// ValidateSAMLResponse validates SAML auth response. The connectorID is only required for
// IdP-initiated flow. SP-initiated flows use the connector ID from the stored SAML auth request.
func (a *ServerWithRoles) ValidateSAMLResponse(ctx context.Context, samlResponse, connectorID, clientIP string) (*authclient.SAMLAuthResponse, error) {
	isProxy := a.hasBuiltinRole(types.RoleProxy)
	if !isProxy {
		clientIP = "" // We only trust IP information coming from the Proxy.
	}

	// auth callback is its own authz, no need to check extra permissions
	resp, err := a.authServer.ValidateSAMLResponse(ctx, samlResponse, connectorID, clientIP)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Only the Proxy service can create web sessions via SAML connector.
	if resp.Session != nil && !isProxy {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}

	return resp, nil
}

// GetSAMLAuthRequest returns SAML auth request if found.
func (a *ServerWithRoles) GetSAMLAuthRequest(ctx context.Context, id string) (*types.SAMLAuthRequest, error) {
	if err := a.authorizeAction(types.KindSAMLRequest, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetSAMLAuthRequest(ctx, id)
}

// GetSSODiagnosticInfo returns SSO diagnostic info records.
func (a *ServerWithRoles) GetSSODiagnosticInfo(ctx context.Context, authKind string, authRequestID string) (*types.SSODiagnosticInfo, error) {
	var resource string

	switch authKind {
	case types.KindSAML:
		resource = types.KindSAMLRequest
	case types.KindGithub:
		resource = types.KindGithubRequest
	case types.KindOIDC:
		resource = types.KindOIDCRequest
	default:
		return nil, trace.BadParameter("unsupported authKind %q", authKind)
	}

	if err := a.authorizeAction(resource, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetSSODiagnosticInfo(ctx, authKind, authRequestID)
}

// DeleteSAMLConnector deletes a SAML connector by name.
func (a *ServerWithRoles) DeleteSAMLConnector(ctx context.Context, connectorID string) error {
	if err := a.authConnectorAction(types.KindSAML, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteSAMLConnector(ctx, connectorID)
}

func (a *ServerWithRoles) checkGithubConnector(connector types.GithubConnector) error {
	if len(connector.GetName()) > constants.MaxAuthConnectorNameLength {
		return trace.BadParameter("connector name %s exceeds maximum length of %d bytes", trimStr(connector.GetName(), 24), constants.MaxAuthConnectorNameLength)
	}

	mapping := connector.GetTeamsToLogins()
	for _, team := range mapping {
		if len(team.KubeUsers) != 0 || len(team.KubeGroups) != 0 {
			return trace.BadParameter("use teams_to_logins to reference a role instead of local kubernetes_users and kubernetes_groups")
		}
		for _, localRole := range team.Logins {
			_, err := a.GetRole(context.TODO(), localRole)
			if err != nil {
				if trace.IsNotFound(err) {
					return trace.BadParameter("role %q referenced in mapping for organization %q is not found", localRole, team.Organization)
				}
				return trace.Wrap(err)
			}
		}
	}
	return nil
}

// UpsertGithubConnector creates or updates a Github connector.
func (a *ServerWithRoles) UpsertGithubConnector(ctx context.Context, connector types.GithubConnector) (types.GithubConnector, error) {
	if err := a.authConnectorAction(types.KindGithub, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.authConnectorAction(types.KindGithub, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.checkGithubConnector(connector); err != nil {
		return nil, trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	upserted, err := a.authServer.upsertGithubConnector(ctx, connector)
	return upserted, trace.Wrap(err)
}

// CreateGithubConnector creates a new Github connector.
func (a *ServerWithRoles) CreateGithubConnector(ctx context.Context, connector types.GithubConnector) (types.GithubConnector, error) {
	if err := a.authConnectorAction(types.KindGithub, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.checkGithubConnector(connector); err != nil {
		return nil, trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	created, err := a.authServer.createGithubConnector(ctx, connector)
	return created, trace.Wrap(err)
}

// UpdateGithubConnector updates an existing Github connector.
func (a *ServerWithRoles) UpdateGithubConnector(ctx context.Context, connector types.GithubConnector) (types.GithubConnector, error) {
	if err := a.authConnectorAction(types.KindGithub, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.checkGithubConnector(connector); err != nil {
		return nil, trace.Wrap(err)
	}

	updated, err := a.authServer.updateGithubConnector(ctx, connector)
	return updated, trace.Wrap(err)
}

func (a *ServerWithRoles) GetGithubConnector(ctx context.Context, id string, withSecrets bool) (types.GithubConnector, error) {
	if err := a.authConnectorAction(types.KindGithub, types.VerbReadNoSecrets); err != nil {
		return nil, trace.Wrap(err)
	}
	if withSecrets {
		if err := a.authConnectorAction(types.KindGithub, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.GetGithubConnector(ctx, id, withSecrets)
}

func (a *ServerWithRoles) GetGithubConnectors(ctx context.Context, withSecrets bool) ([]types.GithubConnector, error) {
	if err := a.authConnectorAction(types.KindGithub, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}
	if err := a.authConnectorAction(types.KindGithub, types.VerbReadNoSecrets); err != nil {
		return nil, trace.Wrap(err)
	}
	if withSecrets {
		if err := a.authConnectorAction(types.KindGithub, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.GetGithubConnectors(ctx, withSecrets)
}

// ListGithubConnectors returns a page of valid registered Github connectors.
// withSecrets adds or removes client secret from return results.
func (a *ServerWithRoles) ListGithubConnectors(ctx context.Context, limit int, start string, withSecrets bool) ([]types.GithubConnector, string, error) {
	if err := a.authConnectorAction(types.KindGithub, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}
	if err := a.authConnectorAction(types.KindGithub, types.VerbReadNoSecrets); err != nil {
		return nil, "", trace.Wrap(err)
	}
	if withSecrets {
		if err := a.authConnectorAction(types.KindGithub, types.VerbRead); err != nil {
			return nil, "", trace.Wrap(err)
		}
		// Reading secrets requires admin action MFA
		if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
			return nil, "", trace.Wrap(err)
		}
	}

	return a.authServer.ListGithubConnectors(ctx, limit, start, withSecrets)
}

// DeleteGithubConnector deletes a Github connector by name.
func (a *ServerWithRoles) DeleteGithubConnector(ctx context.Context, connectorID string) error {
	if err := a.authConnectorAction(types.KindGithub, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.deleteGithubConnector(ctx, connectorID)
}

func (a *ServerWithRoles) CreateGithubAuthRequest(ctx context.Context, req types.GithubAuthRequest) (*types.GithubAuthRequest, error) {
	if err := a.authorizeAction(types.KindGithubRequest, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminAction(); err != nil {
		return nil, trace.Wrap(err)
	}

	// require additional permissions for executing SSO test flow.
	if req.SSOTestFlow {
		if err := a.authConnectorAction(types.KindGithub, types.VerbCreate); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	// Only the Proxy service can create web sessions via Github connector.
	if req.CreateWebSession && !a.hasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}

	// AuthenticatedUser is set internally by the git server service, not by
	// external callers.
	if req.AuthenticatedUser != "" {
		return nil, trace.BadParameter("AuthenticatedUser must not be set by external callers")
	}

	githubReq, err := a.authServer.CreateGithubAuthRequest(ctx, req)
	if err != nil {
		if trace.IsNotFound(err) {
			// This flow is triggered via an unauthenticated endpoint, so it's not unusual to see
			// attempts to hit this API with an invalid connector ID. These are not legitimate SSO
			// attempts, so avoid cluttering the audit log with them.
			a.authServer.logger.InfoContext(ctx, "rejecting invalid GitHub auth request", "connector", req.ConnectorID)
		} else {
			emitSSOLoginFailureEvent(a.authServer.closeCtx, a.authServer.emitter, events.LoginMethodGithub, err, req.SSOTestFlow)
		}
		return nil, trace.Wrap(err)
	}

	return githubReq, nil
}

// GetGithubAuthRequest returns Github auth request if found.
func (a *ServerWithRoles) GetGithubAuthRequest(ctx context.Context, stateToken string) (*types.GithubAuthRequest, error) {
	if err := a.authorizeAction(types.KindGithubRequest, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetGithubAuthRequest(ctx, stateToken)
}

func (a *ServerWithRoles) ValidateGithubAuthCallback(ctx context.Context, q url.Values) (*authclient.GithubAuthResponse, error) {
	// auth callback is its own authz, no need to check extra permissions
	resp, err := a.authServer.ValidateGithubAuthCallback(ctx, q)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Only the Proxy service can create web sessions via Github connector.
	if resp.Session != nil && !a.hasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("this request can be only executed by a proxy")
	}

	return resp, nil
}

// EmitAuditEvent emits a single audit event
func (a *ScopedServerWithRoles) EmitAuditEvent(ctx context.Context, event apievents.AuditEvent) error {
	return a.EmitAuditEvents(ctx, []apievents.AuditEvent{event})
}

// EmitAuditEvents emits a batch of audit events.
func (a *ScopedServerWithRoles) EmitAuditEvents(ctx context.Context, batch []apievents.AuditEvent) error {
	ctx = context.WithoutCancel(ctx)
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedEmitEvent(ctx, &ruleCtx); err != nil {
		return trace.Wrap(err)
	}
	serverID, isServer := getLocalServerID(a.scopedContext.Identity)
	if !isServer {
		return trace.AccessDenied("this request can be only executed by a teleport built-in server")
	}
	for _, event := range batch {
		if err := events.ValidateServerMetadata(event, serverID, a.scopedContext.HasBuiltinRole(types.RoleProxy)); err != nil {
			// TODO: this should be a proper audit event
			// notifying about access violation
			const msg = "Rejecting audit event, the client is attempting to " +
				"submit events for an identity other than the one on its x509 certificate."
			a.authServer.logger.WarnContext(ctx, msg,
				"event_type", event.GetType(),
				"event_id", event.GetID(),
				"server_id", serverID,
				"error", err)
			// this message is sparse on purpose to avoid conveying extra data to an attacker
			return trace.AccessDenied("failed to validate event metadata")
		}
	}
	return trace.Wrap(events.EmitAuditEvents(ctx, a.authServer.emitter, batch))
}

// CreateAuditStream creates audit event stream
func (a *ScopedServerWithRoles) CreateAuditStream(ctx context.Context, sid session.ID) (apievents.Stream, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedWriteEvent(ctx, &ruleCtx); err != nil {
		return nil, trace.Wrap(err)
	}
	serverID, isServer := getLocalServerID(a.scopedContext.Identity)
	if !isServer {
		return nil, trace.AccessDenied("this request can be only executed by a Teleport server")
	}
	stream, err := a.authServer.CreateAuditStream(ctx, sid)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return &streamWithRoles{
		stream:   stream,
		a:        a,
		serverID: serverID,
	}, nil
}

// ResumeAuditStream resumes the stream that has been created
func (a *ScopedServerWithRoles) ResumeAuditStream(ctx context.Context, sid session.ID, uploadID string) (apievents.Stream, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedWriteEvent(ctx, &ruleCtx); err != nil {
		return nil, trace.Wrap(err)
	}
	serverID, isServer := getLocalServerID(a.scopedContext.Identity)
	if !isServer {
		return nil, trace.AccessDenied("this request can be only executed by a Teleport server")
	}
	stream, err := a.authServer.ResumeAuditStream(ctx, sid, uploadID)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return &streamWithRoles{
		stream:   stream,
		a:        a,
		serverID: serverID,
	}, nil
}

type streamWithRoles struct {
	a        *ScopedServerWithRoles
	serverID string
	stream   apievents.Stream
}

// Status returns channel receiving updates about stream status
// last event index that was uploaded and upload ID
func (s *streamWithRoles) Status() <-chan apievents.StreamStatus {
	return s.stream.Status()
}

// Done returns channel closed when streamer is closed
// should be used to detect sending errors
func (s *streamWithRoles) Done() <-chan struct{} {
	return s.stream.Done()
}

// Complete closes the stream and marks it finalized
func (s *streamWithRoles) Complete(ctx context.Context) error {
	return s.stream.Complete(ctx)
}

// Close flushes non-uploaded flight stream data without marking
// the stream completed and closes the stream instance
func (s *streamWithRoles) Close(ctx context.Context) error {
	return s.stream.Close(ctx)
}

func (s *streamWithRoles) RecordEvent(ctx context.Context, pe apievents.PreparedSessionEvent) error {
	event := pe.GetAuditEvent()
	err := events.ValidateServerMetadata(event, s.serverID, s.a.scopedContext.HasBuiltinRole(types.RoleProxy))
	if err != nil {
		// TODO: this should be a proper audit event
		// notifying about access violation
		const msg = "Rejecting audit event, a node is attempting to " +
			"submit events for an identity other than the one on its x509 certificate."
		s.a.authServer.logger.WarnContext(ctx, msg,
			"event_id", event.GetID(),
			"event_type", event.GetType(),
			"server_id", s.serverID,
			"error", err,
		)
		// this message is sparse on purpose to avoid conveying extra data to an attacker
		return trace.AccessDenied("failed to validate event metadata")
	}
	return s.stream.RecordEvent(ctx, pe)
}

func (a *ServerWithRoles) findSessionEndEvent(ctx context.Context, sid session.ID) (apievents.AuditEvent, error) {
	sessionEvents, _, err := a.alog.SearchSessionEvents(ctx, events.SearchSessionEventsRequest{
		From:  time.Time{},
		To:    a.authServer.clock.Now().UTC(),
		Limit: defaults.EventsIterationLimit,
		Order: types.EventOrderAscending,
		Cond: &utils.ToFieldsConditionConfig{
			Expr: &types.WhereExpr{Equals: types.WhereExpr2{
				L: &types.WhereExpr{Field: events.SessionEventID},
				R: &types.WhereExpr{Literal: sid.String()},
			}},
		},
		SessionID: sid.String(),
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if len(sessionEvents) == 1 {
		return sessionEvents[0], nil
	}
	if ev, ok := sameBeamDestroyed(sessionEvents); ok {
		return ev, nil
	}

	return nil, trace.NotFound("session end event not found for session ID %q", sid)
}

// sameBeamDestroyed returns the first of events when they are all copies of one beam.destroyed event.
//
// A beam's summary scheduler emits the synthetic beam.destroyed end event and then records that it did. If the
// record fails, or auth exits in between, the next scan emits the event again, and audit backends do not deduplicate
// it. Every field of the event is derived from the summary job, so a repeat differs from the original only in its
// audit event ID and index; it describes the same session and must not make its recording unreadable. Events that
// disagree in anything else are still ambiguous and resolve to no end event.
func sameBeamDestroyed(events []apievents.AuditEvent) (apievents.AuditEvent, bool) {
	if len(events) < 2 {
		return nil, false
	}
	first, ok := events[0].(*apievents.BeamDestroyed)
	if !ok {
		return nil, false
	}
	for _, ev := range events[1:] {
		other, ok := ev.(*apievents.BeamDestroyed)
		if !ok ||
			other.Metadata.Type != first.Metadata.Type ||
			other.Metadata.Code != first.Metadata.Code ||
			other.Metadata.ClusterName != first.Metadata.ClusterName ||
			!other.Metadata.Time.Equal(first.Metadata.Time) ||
			other.UserMetadata.User != first.UserMetadata.User ||
			other.SessionMetadata.SessionID != first.SessionMetadata.SessionID ||
			other.BeamId != first.BeamId ||
			other.BeamAlias != first.BeamAlias ||
			!other.StartTime.Equal(first.StartTime) ||
			!other.EndTime.Equal(first.EndTime) {
			return nil, false
		}
	}
	return first, true
}

// GetRoles returns a list of roles
func (a *ServerWithRoles) GetRoles(ctx context.Context) ([]types.Role, error) {
	// delegate all access-control logic to ListRoles, which will eventually
	// supplant GetRoles everywhere.
	var roles []types.Role
	var req proto.ListRolesRequest
	for {
		rsp, err := a.ListRoles(ctx, &req)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		for _, r := range rsp.Roles {
			roles = append(roles, r)
		}
		req.StartKey = rsp.NextKey
		if req.StartKey == "" {
			break
		}
	}

	return roles, nil
}

func (a *ServerWithRoles) authorizeListRoles() error {
	return a.authorizeAction(types.KindRole, types.VerbList, types.VerbRead)
}

func (a *ServerWithRoles) ListRolesForProto(ctx context.Context, req *proto.ListRolesRequest) (_ []forproto.Role, nextPageToken string, _ error) {
	authErr := a.authorizeListRoles()
	if authErr == nil {
		return a.authServer.ListRolesForProto(ctx, req)
	}

	return forproto.FromListRoles(a.listRoles(ctx, req, authErr))
}

// ListRoles is a paginated role getter.
func (a *ServerWithRoles) ListRoles(ctx context.Context, req *proto.ListRolesRequest) (*proto.ListRolesResponse, error) {
	authErr := a.authorizeListRoles()
	if authErr == nil {
		rsp, err := a.authServer.ListRoles(ctx, req)
		return rsp, trace.Wrap(err)
	}

	return a.listRoles(ctx, req, authErr)
}

func (a *ServerWithRoles) listRoles(ctx context.Context, req *proto.ListRolesRequest, authErr error) (*proto.ListRolesResponse, error) {
	if authErr == nil {
		return nil, trace.Errorf("nil authErr in listRoles (this is a bug)")
	}

	firstPage := req.StartKey == ""

	// most users are at least allowed to view *some* roles, so fallback to per-role access checks.
	roles, nextKey, err := a.authServer.IterateRoles(ctx, req, func(role *types.RoleV6) (bool, error) {
		return a.actionForResource(role, types.KindRole, types.VerbList, types.VerbRead) == nil, nil
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// If we found no roles, let's return the previous auth error.
	if firstPage && len(roles) == 0 {
		return nil, trace.Wrap(authErr)
	}

	return &proto.ListRolesResponse{
		Roles:   roles,
		NextKey: nextKey,
	}, nil
}

// ListRequestableRoles is a paginated requestable role getter. Unlike ListRoles, this only returns a list of roles that the user can request in an access request.
// This does not use the resource verbs for RBAC, and all users are allowed to call this endpoint. The requestable roles returned here are only the ones that the user
// has been granted permission to request. If a user has not been granted permission to request any roles, this will return an empty list.
func (a *ServerWithRoles) ListRequestableRoles(ctx context.Context, req *proto.ListRequestableRolesRequest) (*proto.ListRequestableRolesResponse, error) {
	if req.GetPageSize() == 0 || req.GetPageSize() > apidefaults.DefaultChunkSize {
		req.SetPageSize(apidefaults.DefaultChunkSize)
	}

	requestValidator, err := services.NewRequestValidator(ctx, a.authServer.clock, a.authServer, a.context.GetUserMetadata().User)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Convert ListRequestableRolesRequest to ListRolesRequest for compatibility with `IterateRoles`
	listReq := &proto.ListRolesRequest{
		Limit:    req.GetPageSize(),
		StartKey: req.GetPageToken(),
	}

	var roleFilter *types.RoleFilter
	if req.HasFilter() {
		roleFilter = &types.RoleFilter{
			SearchKeywords:  req.GetFilter().GetSearchKeywords(),
			SkipSystemRoles: true,
		}
	}
	// matchFunc is the function that will be run on each retrieved role to verify that it is requestable and matches the provided filters (if any).
	matchFunc := func(role *types.RoleV6) (bool, error) {
		roleName := role.GetName()

		// Users can't request their own roles
		if slices.Contains(a.context.User.GetRoles(), roleName) {
			return false, nil
		}

		// Apply any RoleFilters if defined.
		if req.HasFilter() && !roleFilter.Match(role) {
			return false, nil
		}

		if requestValidator.CanRequestRole(roleName) {
			return true, nil
		}

		return false, nil
	}

	out, nextKey, err := a.authServer.IterateRoles(ctx, listReq, matchFunc)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return proto.ListRequestableRolesResponse_builder{
		Roles:         convertRolesToRequestableRoles(out),
		NextPageToken: nextKey,
	}.Build(), nil
}

// convertRolesToRequestableRoles turns a slice of Roles into RequestableRoles, stripping all data except the name and description.
func convertRolesToRequestableRoles(roles []*types.RoleV6) []*proto.ListRequestableRolesResponse_RequestableRole {
	items := make([]*proto.ListRequestableRolesResponse_RequestableRole, 0, len(roles))
	for _, role := range roles {
		item := proto.ListRequestableRolesResponse_RequestableRole_builder{
			Name:        role.GetName(),
			Description: role.GetMetadata().Description,
		}.Build()
		items = append(items, item)
	}

	return items
}

func (a *ServerWithRoles) validateRole(role types.Role) error {
	if downgradeReason := role.GetMetadata().Labels[types.TeleportDowngradedLabel]; downgradeReason != "" {
		return trace.BadParameter("refusing to upsert role because %s label is set with reason %q",
			types.TeleportDowngradedLabel, downgradeReason)
	}

	// Some options are only available with enterprise subscription
	if err := checkRoleFeatureSupport(a.authServer.modules, a.authServer.unstableFeatures, role); err != nil {
		return trace.Wrap(err)
	}

	if err := services.ValidateRole(role); err != nil {
		return trace.Wrap(err)
	}

	// check that the given RequireMFAType is supported in this build.
	if role.GetPrivateKeyPolicy().IsHardwareKeyPolicy() {
		if a.authServer.modules.BuildType() != modules.BuildEnterprise {
			return trace.AccessDenied("Hardware Key support is only available with an enterprise license")
		}
	}

	if role.GetRequestReasonMode(types.Deny) != "" {
		return trace.BadParameter("request reason mode can be provided only for allow rules")
	}
	if role.GetRequestReasonMode(types.Allow) != "" {
		err := role.GetRequestReasonMode(types.Allow).Check()
		if err != nil {
			return trace.Wrap(err)
		}
	}

	if role.GetOptions().IDP != nil && !types.IsLegacySAMLRBAC(role.GetVersion()) {
		return trace.BadParameter("idp option is only supported in role version 7 and below")
	}

	return nil
}

// CreateRole creates a new role.
func (a *ServerWithRoles) CreateRole(ctx context.Context, role types.Role) (types.Role, error) {
	if err := a.actionForResource(role, types.KindRole, types.VerbCreate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.validateRole(role); err != nil {
		return nil, trace.Wrap(err)
	}

	created, err := a.authServer.CreateRole(ctx, role)
	return created, trace.Wrap(err)
}

// UpdateRole updates an existing role.
func (a *ServerWithRoles) UpdateRole(ctx context.Context, role types.Role) (types.Role, error) {
	oldRole, getErr := a.authServer.GetRole(ctx, role.GetName())
	oldRoleIsNotFound := trace.IsNotFound(getErr)
	if getErr != nil && !oldRoleIsNotFound {
		return nil, trace.Wrap(getErr)
	}

	// If oldRole is nil, this whole call will fail. However, we'll continue so that the rest of
	// the call can return an appropriate error.
	if oldRole != nil {
		if err := a.actionForResource(oldRole, types.KindRole, types.VerbUpdate); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	if err := a.actionForResource(role, types.KindRole, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.validateRole(role); err != nil {
		return nil, trace.Wrap(err)
	}

	updated, err := a.authServer.UpdateRole(ctx, role)
	return updated, trace.Wrap(err)
}

// UpsertRole creates or updates role.
func (a *ServerWithRoles) UpsertRole(ctx context.Context, role types.Role) (types.Role, error) {
	oldRole, err := a.authServer.GetRole(ctx, role.GetName())
	if err != nil && !trace.IsNotFound(err) {
		return nil, trace.Wrap(err)
	}

	switch {
	case oldRole != nil:
		// if the role already exists, then require update permission
		// on both the current state of the role and the new state of the role
		if err := a.actionForResource(oldRole, types.KindRole, types.VerbUpdate); err != nil {
			return nil, trace.Wrap(err)
		}
		if err := a.actionForResource(role, types.KindRole, types.VerbUpdate); err != nil {
			return nil, trace.Wrap(err)
		}
	default:
		if err := a.actionForResource(role, types.KindRole, types.VerbCreate); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.validateRole(role); err != nil {
		return nil, trace.Wrap(err)
	}

	upserted, err := a.authServer.UpsertRole(ctx, role)
	return upserted, trace.Wrap(err)
}

func checkRoleFeatureSupport(mod modules.Modules, unstableFeatures UnstableFeatures, role types.Role) error {
	features := mod.Features()
	options := role.GetOptions()
	allowReq, allowRev := role.GetAccessRequestConditions(types.Allow), role.GetAccessReviewConditions(types.Allow)

	// source IP pinning doesn't have a dedicated feature flag,
	// it is available to all enterprise users
	if mod.BuildType() != modules.BuildEnterprise && role.GetOptions().PinSourceIP {
		return trace.AccessDenied("role option pin_source_ip is only available in enterprise subscriptions")
	}

	switch {
	case !features.AccessControls && options.MaxSessions > 0:
		return trace.AccessDenied(
			"role option max_sessions is only available in enterprise subscriptions")
	case !features.AdvancedAccessWorkflows &&
		(options.RequestAccess == types.RequestStrategyReason || options.RequestAccess == types.RequestStrategyAlways):
		return trace.AccessDenied(
			"role option request_access: %v is only available in enterprise subscriptions", options.RequestAccess)
	case !features.AdvancedAccessWorkflows && len(allowReq.Thresholds) != 0:
		return trace.AccessDenied(
			"role field allow.request.thresholds is only available in enterprise subscriptions")
	case !features.AdvancedAccessWorkflows && !allowRev.IsZero():
		return trace.AccessDenied(
			"role field allow.review_requests is only available in enterprise subscriptions")
	case mod.BuildType() != modules.BuildEnterprise && len(allowReq.SearchAsRoles) != 0:
		return trace.AccessDenied(
			"role field allow.search_as_roles is only available in enterprise subscriptions")
	case !unstableFeatures.ReviewTraits && len(allowRev.GrantableTraits) != 0:
		return trace.AccessDenied(
			"review traits unstable feature is disabled")
	default:
		return nil
	}
}

// GetRole returns a role by name, supporting both scoped and unscoped callers.
func (a *ScopedServerWithRoles) GetRole(ctx context.Context, name string) (types.Role, error) {
	if unscoped, ok := a.UnscopedServerWithRoles(); ok {
		return unscoped.GetRole(ctx, name)
	}

	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadRole, &ruleCtx); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GetRole(ctx, name)
}

// GetRole returns role by name
func (a *ServerWithRoles) GetRole(ctx context.Context, name string) (types.Role, error) {
	// Current-user exception: we always allow users to read roles
	// that they hold.  This requirement is checked first to avoid
	// misleading denial messages in the logs.
	if slices.Contains(a.context.User.GetRoles(), name) {
		return a.authServer.GetRole(ctx, name)
	}

	authErr := a.authorizeAction(types.KindRole, types.VerbRead)
	if authErr == nil {
		return a.authServer.GetRole(ctx, name)
	}

	// See if the user has access to this individual role.
	role, err := a.authServer.GetRole(ctx, name)
	if err != nil {
		return nil, trace.Wrap(authErr)
	}

	if err := a.actionForResource(role, types.KindRole, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	return role, nil
}

// DeleteRole deletes role by name
func (a *ServerWithRoles) DeleteRole(ctx context.Context, name string) error {
	// See if the user has access to this individual role. If this get fails,
	// the delete will fail, but we'll leave it to the later call to send the appropriate
	// error.
	role, err := a.authServer.GetRole(ctx, name)
	if err != nil && !trace.IsNotFound(err) {
		return trace.Wrap(err)
	}

	if err := a.actionForResource(role, types.KindRole, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteRole(ctx, name)
}

func (a *ServerWithRoles) GetUIConfig(ctx context.Context) (types.UIConfig, error) {
	if err := a.authorizeAction(types.KindUIConfig, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	cfg, err := a.authServer.GetUIConfig(ctx)
	return cfg, trace.Wrap(err)
}

func (a *ServerWithRoles) SetUIConfig(ctx context.Context, uic types.UIConfig) error {
	if err := a.authorizeAction(types.KindUIConfig, types.VerbUpdate, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.SetUIConfig(ctx, uic))
}

func (a *ServerWithRoles) DeleteUIConfig(ctx context.Context) error {
	if err := a.authorizeAction(types.KindUIConfig, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.DeleteUIConfig(ctx))
}

// GetInstaller retrieves an installer script resource
func (a *ServerWithRoles) GetInstaller(ctx context.Context, name string) (types.Installer, error) {
	if err := a.authorizeAction(types.KindInstaller, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GetInstaller(ctx, name)
}

// GetInstallers gets all the installer resources.
func (a *ServerWithRoles) GetInstallers(ctx context.Context) ([]types.Installer, error) {
	if err := a.authorizeAction(types.KindInstaller, types.VerbRead, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GetInstallers(ctx)
}

// ListInstallers returns a page of installer script resources.
func (a *ServerWithRoles) ListInstallers(ctx context.Context, limit int, start string) ([]types.Installer, string, error) {
	if err := a.authorizeAction(types.KindInstaller, types.VerbRead, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}
	return a.authServer.ListInstallers(ctx, limit, start)
}

// RangeInstallers returns installer script resources within the range [start, end).
func (a *ServerWithRoles) RangeInstallers(ctx context.Context, start, end string) iter.Seq2[types.Installer, error] {
	if err := a.authorizeAction(types.KindInstaller, types.VerbRead, types.VerbList); err != nil {
		return stream.Fail[types.Installer](trace.Wrap(err))
	}
	return a.authServer.RangeInstallers(ctx, start, end)
}

// SetInstaller sets an Installer script resource
func (a *ServerWithRoles) SetInstaller(ctx context.Context, inst types.Installer) error {
	if err := a.authorizeAction(types.KindInstaller, types.VerbUpdate, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.SetInstaller(ctx, inst))
}

// DeleteInstaller removes an installer script resource
func (a *ServerWithRoles) DeleteInstaller(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindInstaller, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.DeleteInstaller(ctx, name))
}

// DeleteAllInstallers removes all installer script resources
func (a *ServerWithRoles) DeleteAllInstallers(ctx context.Context) error {
	if err := a.authorizeAction(types.KindInstaller, types.VerbDelete, types.VerbList); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.DeleteAllInstallers(ctx))
}

// GetClusterAuditConfig gets cluster audit configuration.
func (a *ScopedServerWithRoles) GetClusterAuditConfig(ctx context.Context) (types.ClusterAuditConfig, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadClusterAuditConfig, &ruleCtx); err != nil {
		unscopedCtx, isUnscoped := a.scopedContext.UnscopedContext()
		if !isUnscoped {
			return nil, trace.Wrap(err)
		}
		if err2 := unscopedCtx.CheckAccessToKind(types.KindClusterConfig, types.VerbRead); err2 != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.GetClusterAuditConfig(ctx)
}

// GetClusterNetworkingConfig gets cluster networking configuration.
func (a *ScopedServerWithRoles) GetClusterNetworkingConfig(ctx context.Context) (types.ClusterNetworkingConfig, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadClusterNetworkingConfig, &ruleCtx); err != nil {
		unscopedCtx, isUnscoped := a.scopedContext.UnscopedContext()
		if !isUnscoped {
			return nil, trace.Wrap(err)
		}
		if err2 := unscopedCtx.CheckAccessToKind(types.KindClusterConfig, types.VerbRead); err2 != nil {
			return nil, trace.Wrap(err)
		}
	}

	cfg, err := a.authServer.GetReadOnlyClusterNetworkingConfig(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return cfg.Clone(), nil
}

// SetClusterNetworkingConfig sets cluster networking configuration.
func (a *ServerWithRoles) SetClusterNetworkingConfig(ctx context.Context, newNetConfig types.ClusterNetworkingConfig) error {
	storedNetConfig, err := a.authServer.GetClusterNetworkingConfig(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	if err := a.authorizeActionWithOrigin(types.KindClusterNetworkingConfig, storedNetConfig.Origin()); err != nil {
		if err2 := a.authorizeActionWithOrigin(types.KindClusterConfig, storedNetConfig.Origin()); err2 != nil {
			return trace.Wrap(err)
		}

		return trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	tst, err := newNetConfig.GetTunnelStrategyType()
	if err != nil {
		return trace.Wrap(err)
	}
	if tst == types.ProxyPeering &&
		a.authServer.modules.BuildType() != modules.BuildEnterprise {
		return trace.AccessDenied("proxy peering is an enterprise-only feature")
	}

	oldNetConf, err := a.authServer.GetClusterNetworkingConfig(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	if err := clusterconfigv1.ValidateCloudNetworkConfigUpdate(a.context, a.authServer.modules, newNetConfig, oldNetConf); err != nil {
		return trace.Wrap(err)
	}

	_, err = a.authServer.UpsertClusterNetworkingConfig(ctx, newNetConfig)
	var msg string
	if err != nil {
		msg = err.Error()
	}
	if auditErr := a.authServer.emitter.EmitAuditEvent(ctx, &apievents.ClusterNetworkingConfigUpdate{
		Metadata: apievents.Metadata{
			Type: events.ClusterNetworkingConfigUpdateEvent,
			Code: events.ClusterNetworkingConfigUpdateCode,
		},
		UserMetadata:       a.context.GetUserMetadata(),
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
		Status: apievents.Status{
			Success:     err == nil,
			Error:       msg,
			UserMessage: msg,
		},
	}); auditErr != nil {
		a.authServer.logger.WarnContext(ctx, "Failed to emit cluster networking config update event", "error", auditErr)
	}
	return trace.Wrap(err)
}

// ResetClusterNetworkingConfig resets cluster networking configuration to defaults.
func (a *ServerWithRoles) ResetClusterNetworkingConfig(ctx context.Context) error {
	storedNetConfig, err := a.authServer.GetClusterNetworkingConfig(ctx)
	if err != nil {
		return trace.Wrap(err)
	}
	if storedNetConfig.Origin() == types.OriginConfigFile {
		return trace.BadParameter("config-file configuration cannot be reset")
	}

	if err := a.authorizeAction(types.KindClusterNetworkingConfig, types.VerbUpdate); err != nil {
		if err2 := a.authorizeAction(types.KindClusterConfig, types.VerbUpdate); err2 != nil {
			return trace.Wrap(err)
		}
	}
	oldNetConf, err := a.authServer.GetClusterNetworkingConfig(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	if err := clusterconfigv1.ValidateCloudNetworkConfigUpdate(a.context, a.authServer.modules, types.DefaultClusterNetworkingConfig(), oldNetConf); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	_, err = a.authServer.UpsertClusterNetworkingConfig(ctx, types.DefaultClusterNetworkingConfig())

	var msg string
	if err != nil {
		msg = err.Error()
	}
	if auditErr := a.authServer.emitter.EmitAuditEvent(ctx, &apievents.ClusterNetworkingConfigUpdate{
		Metadata: apievents.Metadata{
			Type: events.ClusterNetworkingConfigUpdateEvent,
			Code: events.ClusterNetworkingConfigUpdateCode,
		},
		UserMetadata:       a.context.GetUserMetadata(),
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
		Status: apievents.Status{
			Success:     err == nil,
			Error:       msg,
			UserMessage: msg,
		},
	}); auditErr != nil {
		a.authServer.logger.WarnContext(ctx, "Failed to emit cluster networking config update event", "error", auditErr)
	}

	return trace.Wrap(err)
}

// GetSessionRecordingConfig gets session recording configuration.
func (a *ScopedServerWithRoles) GetSessionRecordingConfig(ctx context.Context) (types.SessionRecordingConfig, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadSessionRecordingConfig, &ruleCtx); err != nil {
		unscopedCtx, isUnscoped := a.scopedContext.UnscopedContext()
		if !isUnscoped {
			return nil, trace.Wrap(err)
		}
		if err2 := unscopedCtx.CheckAccessToKind(types.KindClusterConfig, types.VerbRead); err2 != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.GetSessionRecordingConfig(ctx)
}

// SetSessionRecordingConfig sets session recording configuration.
func (a *ServerWithRoles) SetSessionRecordingConfig(ctx context.Context, newRecConfig types.SessionRecordingConfig) error {
	storedRecConfig, err := a.authServer.GetSessionRecordingConfig(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	if err := a.authorizeActionWithOrigin(types.KindSessionRecordingConfig, storedRecConfig.Origin()); err != nil {
		if err2 := a.authorizeActionWithOrigin(types.KindClusterConfig, storedRecConfig.Origin()); err2 != nil {
			return trace.Wrap(err)
		}

		return trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	_, err = a.authServer.UpsertSessionRecordingConfig(ctx, newRecConfig)

	var msg string
	if err != nil {
		msg = err.Error()
	}
	if auditErr := a.authServer.emitter.EmitAuditEvent(ctx, &apievents.SessionRecordingConfigUpdate{
		Metadata: apievents.Metadata{
			Type: events.SessionRecordingConfigUpdateEvent,
			Code: events.SessionRecordingConfigUpdateCode,
		},
		UserMetadata:       a.context.GetUserMetadata(),
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
		Status: apievents.Status{
			Success:     err == nil,
			Error:       msg,
			UserMessage: msg,
		},
	}); auditErr != nil {
		a.authServer.logger.WarnContext(ctx, "Failed to emit session recording config update event", "error", auditErr)
	}

	return trace.Wrap(err)
}

// ResetSessionRecordingConfig resets session recording configuration to defaults.
func (a *ServerWithRoles) ResetSessionRecordingConfig(ctx context.Context) error {
	storedRecConfig, err := a.authServer.GetSessionRecordingConfig(ctx)
	if err != nil {
		return trace.Wrap(err)
	}
	if storedRecConfig.Origin() == types.OriginConfigFile {
		return trace.BadParameter("config-file configuration cannot be reset")
	}

	if err := a.authorizeAction(types.KindSessionRecordingConfig, types.VerbUpdate); err != nil {
		if err2 := a.authorizeAction(types.KindClusterConfig, types.VerbUpdate); err2 != nil {
			return trace.Wrap(err)
		}
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	_, err = a.authServer.UpsertSessionRecordingConfig(ctx, types.DefaultSessionRecordingConfig())

	var msg string
	if err != nil {
		msg = err.Error()
	}
	if auditErr := a.authServer.emitter.EmitAuditEvent(ctx, &apievents.SessionRecordingConfigUpdate{
		Metadata: apievents.Metadata{
			Type: events.SessionRecordingConfigUpdateEvent,
			Code: events.SessionRecordingConfigUpdateCode,
		},
		UserMetadata:       a.context.GetUserMetadata(),
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
		Status: apievents.Status{
			Success:     err == nil,
			Error:       msg,
			UserMessage: msg,
		},
	}); auditErr != nil {
		a.authServer.logger.WarnContext(ctx, "Failed to emit session recording config update event", "error", auditErr)
	}

	return trace.Wrap(err)
}

// GetServerInfos returns a stream of ServerInfos.
func (a *ServerWithRoles) GetServerInfos(ctx context.Context) iter.Seq2[types.ServerInfo, error] {
	if err := a.authorizeAction(types.KindServerInfo, types.VerbList, types.VerbRead); err != nil {
		return stream.Fail[types.ServerInfo](err)
	}

	return a.authServer.GetServerInfos(ctx)
}

// GetServerInfo returns a ServerInfo by name.
func (a *ServerWithRoles) GetServerInfo(ctx context.Context, name string) (types.ServerInfo, error) {
	if err := a.authorizeAction(types.KindServerInfo, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	info, err := a.authServer.GetServerInfo(ctx, name)
	return info, trace.Wrap(err)
}

// UpsertServerInfo upserts a ServerInfo.
func (a *ServerWithRoles) UpsertServerInfo(ctx context.Context, si types.ServerInfo) error {
	if err := a.authorizeAction(types.KindServerInfo, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	return trace.Wrap(a.authServer.UpsertServerInfo(ctx, si))
}

// DeleteServerInfo deletes a ServerInfo by name.
func (a *ServerWithRoles) DeleteServerInfo(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindServerInfo, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	return trace.Wrap(a.authServer.DeleteServerInfo(ctx, name))
}

// DeleteAllServerInfos deletes all ServerInfos.
func (a *ServerWithRoles) DeleteAllServerInfos(ctx context.Context) error {
	if err := a.authorizeAction(types.KindServerInfo, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	return trace.Wrap(a.authServer.DeleteAllServerInfos(ctx))
}

// Deprecated: Prefer paginated variant such as [teleport.trust.v1.ListTrustedClusters]
func (a *ServerWithRoles) GetTrustedClusters(ctx context.Context) ([]types.TrustedCluster, error) {
	if err := a.authorizeAction(types.KindTrustedCluster, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetTrustedClusters(ctx)
}

func (a *ServerWithRoles) GetTrustedCluster(ctx context.Context, name string) (types.TrustedCluster, error) {
	if err := a.authorizeAction(types.KindTrustedCluster, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetTrustedCluster(ctx, name)
}

// UpsertTrustedCluster creates or updates a trusted cluster.
func (a *ServerWithRoles) UpsertTrustedCluster(ctx context.Context, tc types.TrustedCluster) (types.TrustedCluster, error) {
	// Don't allow a Cloud tenant to be a leaf cluster.
	if a.authServer.modules.Features().Cloud {
		return nil, trace.NotImplemented("cloud tenants cannot be leaf clusters")
	}

	if err := a.authorizeAction(types.KindTrustedCluster, types.VerbCreate, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.UpsertTrustedCluster(ctx, tc)
}

func (a *ServerWithRoles) ValidateTrustedCluster(ctx context.Context, validateRequest *authclient.ValidateTrustedClusterRequest) (*authclient.ValidateTrustedClusterResponse, error) {
	// Don't allow a leaf cluster to be added to a Cloud tenant.
	if a.authServer.modules.Features().Cloud {
		return nil, trace.NotImplemented("leaf clusters cannot be added to cloud tenants")
	}

	// the token provides its own authorization and authentication
	return a.authServer.validateTrustedCluster(ctx, validateRequest)
}

// DeleteTrustedCluster deletes a trusted cluster by name.
func (a *ServerWithRoles) DeleteTrustedCluster(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindTrustedCluster, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteTrustedCluster(ctx, name)
}

// Deprecated: Prefer the [trustv1.Service.UpsertTunnelConnection] RPC.
//
// TODO(strideynet): DELETE IN v20.0.0
func (a *ServerWithRoles) UpsertTunnelConnection(ctx context.Context, conn types.TunnelConnection) error {
	if err := a.authorizeAction(types.KindTunnelConnection, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.UpsertTunnelConnection(ctx, conn)
}

// Deprecated: Prefer the [trustv1.Service.ListTunnelConnections] RPC.
//
// TODO(noah): DELETE IN v20.0.0
func (a *ServerWithRoles) GetTunnelConnections(ctx context.Context, clusterName string) ([]types.TunnelConnection, error) {
	if err := a.authorizeAction(types.KindTunnelConnection, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GetTunnelConnections(ctx, clusterName)
}

// Deprecated: Prefer the [trustv1.Service.ListTunnelConnections] RPC.
//
// TODO(noah): DELETE IN v20.0.0
func (a *ServerWithRoles) GetAllTunnelConnections(ctx context.Context) ([]types.TunnelConnection, error) {
	if err := a.authorizeAction(types.KindTunnelConnection, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GetAllTunnelConnections(ctx)
}

// Deprecated: Prefer the [trustv1.Service.DeleteTunnelConnection] RPC.
//
// TODO(strideynet): DELETE IN v20.0.0
func (a *ServerWithRoles) DeleteTunnelConnection(ctx context.Context, clusterName string, connName string) error {
	if err := a.authorizeAction(types.KindTunnelConnection, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteTunnelConnection(ctx, clusterName, connName)
}

// AcquireSemaphore acquires lease with requested resources from semaphore.
func (a *ServerWithRoles) AcquireSemaphore(ctx context.Context, params types.AcquireSemaphoreRequest) (*types.SemaphoreLease, error) {
	if err := a.authorizeAction(types.KindSemaphore, types.VerbCreate, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.AcquireSemaphore(ctx, params)
}

// KeepAliveSemaphoreLease updates semaphore lease.
func (a *ServerWithRoles) KeepAliveSemaphoreLease(ctx context.Context, lease types.SemaphoreLease) error {
	if err := a.authorizeAction(types.KindSemaphore, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.KeepAliveSemaphoreLease(ctx, lease)
}

// CancelSemaphoreLease cancels semaphore lease early.
func (a *ServerWithRoles) CancelSemaphoreLease(ctx context.Context, lease types.SemaphoreLease) error {
	if err := a.authorizeAction(types.KindSemaphore, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.CancelSemaphoreLease(ctx, lease)
}

// GetSemaphores returns a list of all semaphores matching the supplied filter.
func (a *ServerWithRoles) GetSemaphores(ctx context.Context, filter types.SemaphoreFilter) ([]types.Semaphore, error) {
	if err := a.authorizeAction(types.KindSemaphore, types.VerbReadNoSecrets, types.VerbList); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GetSemaphores(ctx, filter)
}

// ListSemaphores returns a page of semaphores matching supplied filter.
func (a *ServerWithRoles) ListSemaphores(ctx context.Context, limit int, start string, filter *types.SemaphoreFilter) ([]types.Semaphore, string, error) {
	if err := a.authorizeAction(types.KindSemaphore, types.VerbReadNoSecrets, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}
	return a.authServer.ListSemaphores(ctx, limit, start, filter)
}

// DeleteSemaphore deletes a semaphore matching the supplied filter.
func (a *ServerWithRoles) DeleteSemaphore(ctx context.Context, filter types.SemaphoreFilter) error {
	if err := a.authorizeAction(types.KindSemaphore, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteSemaphore(ctx, filter)
}

// GetDatabaseServers returns all registered database servers.
func (a *ServerWithRoles) GetDatabaseServers(ctx context.Context, namespace string, opts ...services.MarshalOption) ([]types.DatabaseServer, error) {
	if err := a.actionNamespace(namespace, types.KindDatabaseServer, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	servers, err := a.authServer.GetDatabaseServers(ctx, namespace, opts...)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	// Filter out databases the caller doesn't have access to.
	var filtered []types.DatabaseServer
	for _, server := range servers {
		err := a.checkAccessToDatabase(server.GetDatabase())
		if err != nil && !trace.IsAccessDenied(err) {
			return nil, trace.Wrap(err)
		} else if err == nil {
			filtered = append(filtered, server)
		}
	}
	return filtered, nil
}

// UpsertDatabaseServer creates or updates a new database proxy server.
func (a *ServerWithRoles) UpsertDatabaseServer(ctx context.Context, server types.DatabaseServer) (*types.KeepAlive, error) {
	// TODO(Joerger): DELETE IN v20.0.0 - remove the RoleDatabase agent-owned path.
	// Only v18 agents attempt to fallback to upsert.
	if err := a.ScopedServerWithRoles().scopedContext.AgentOwnedResourceAction("", server.GetHostID(), types.RoleDatabase); err != nil {
		if err := a.actionNamespace(server.GetNamespace(), types.KindDatabaseServer, types.VerbCreate, types.VerbUpdate); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	if server.GetScope() != "" {
		return nil, trace.BadParameter("scoped database server must register a control stream")
	}
	return a.authServer.UpsertDatabaseServer(ctx, server)
}

// DeleteDatabaseServer removes the specified database proxy server.
func (a *ServerWithRoles) DeleteDatabaseServer(ctx context.Context, namespace, hostID, name string) error {
	if err := a.ScopedServerWithRoles().scopedContext.AgentOwnedResourceAction("", hostID, types.RoleDatabase); err != nil {
		if err := a.actionNamespace(namespace, types.KindDatabaseServer, types.VerbDelete); err != nil {
			return trace.Wrap(err)
		}
	}
	return a.authServer.DeleteDatabaseServer(ctx, namespace, hostID, name)
}

// DeleteAllDatabaseServers removes all registered database proxy servers.
func (a *ServerWithRoles) DeleteAllDatabaseServers(ctx context.Context, namespace string) error {
	if err := a.actionNamespace(namespace, types.KindDatabaseServer, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteAllDatabaseServers(ctx, namespace)
}

// UpsertDatabaseService creates or updates a new DatabaseService resource.
func (a *ServerWithRoles) UpsertDatabaseService(ctx context.Context, service types.DatabaseService) (*types.KeepAlive, error) {
	if err := a.ScopedServerWithRoles().scopedContext.AgentOwnedResourceAction("", service.GetName(), types.RoleDatabase); err != nil {
		if err := a.actionNamespace(service.GetNamespace(), types.KindDatabaseService, types.VerbCreate, types.VerbUpdate); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.UpsertDatabaseService(ctx, service)
}

// DeleteAllDatabaseServices removes all DatabaseService resources.
func (a *ServerWithRoles) DeleteAllDatabaseServices(ctx context.Context) error {
	if err := a.authorizeAction(types.KindDatabaseService, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteAllDatabaseServices(ctx)
}

// DeleteDatabaseService removes a specific DatabaseService resource.
func (a *ServerWithRoles) DeleteDatabaseService(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindDatabaseService, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteDatabaseService(ctx, name)
}

// SignDatabaseCSR generates a client certificate used by proxy when talking
// to a remote database service.
func (a *ServerWithRoles) SignDatabaseCSR(ctx context.Context, req *proto.DatabaseCSRRequest) (*proto.DatabaseCSRResponse, error) {
	// Only proxy is allowed to request this certificate when proxying
	// database client connection to a remote database service.
	if !a.hasBuiltinRole(types.RoleProxy) {
		return nil, trace.AccessDenied("this request can only be executed by a proxy service")
	}
	return a.authServer.SignDatabaseCSR(ctx, req)
}

// GenerateDatabaseCert generates a client certificate used by a database
// service to authenticate with the database instance, or a server certificate
// for configuring a self-hosted database, depending on the requester_name.
//
// This certificate can be requested by:
//
//   - Cluster administrator using "tctl auth sign --format=db" command locally
//     on the auth server to produce a certificate for configuring a self-hosted
//     database.
//   - Remote user using "tctl auth sign --format=db" command or
//     /webapi/sites/:site/sign/db with a remote proxy (e.g. Teleport Cloud),
//     as long as they can impersonate system role Db.
//   - Database service when initiating connection to a database instance to
//     produce a client certificate.
func (a *ServerWithRoles) GenerateDatabaseCert(ctx context.Context, req *proto.DatabaseCertRequest) (*proto.DatabaseCertResponse, error) {
	err := a.checkAccessToGenerateDatabaseCert(types.KindDatabaseCertificate)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GenerateDatabaseCert(ctx, req)
}

// checkAccessToGenerateDatabaseCert is a helper for checking db cert gen authz.
// Requester must have at least one of:
// - create: database_certificate or database_client_certificate.
// - built-in Admin or DB role.
// - allowed to impersonate the built-in DB role.
func (a *ServerWithRoles) checkAccessToGenerateDatabaseCert(resourceKind string) error {
	const verb = types.VerbCreate
	// Check if the User can `create` Database Certificates
	err := a.authorizeAction(resourceKind, verb)
	if err != nil {
		if !trace.IsAccessDenied(err) {
			return trace.Wrap(err)
		}

		// Err is access denied, trying the old way

		// Check if this is a local cluster admin, or a database service, or a
		// user that is allowed to impersonate database service.
		if !a.hasBuiltinRole(types.RoleDatabase, types.RoleAdmin) {
			if err := a.canImpersonateBuiltinRole(types.RoleDatabase); err != nil {
				a.authServer.logger.WarnContext(a.CloseContext(), "User tried to generate database certificate but does not have permissions, nor is allowed to impersonate database system role",
					"user", a.context.User.GetName(),
					"verb", verb,
					"resource_kind", resourceKind,
					"error", err,
				)
				return trace.AccessDenied("access denied. User must have '%s' permission for '%s' kind to generate the certificate ",
					verb, resourceKind)
			}
		}
	}
	return nil
}

// GenerateSnowflakeJWT generates JWT in the Snowflake required format.
func (a *ServerWithRoles) GenerateSnowflakeJWT(ctx context.Context, req *proto.SnowflakeJWTRequest) (*proto.SnowflakeJWTResponse, error) {
	// Check if this is a local cluster admin, or a database service, or a
	// user that is allowed to impersonate database service.
	if !a.hasBuiltinRole(types.RoleDatabase, types.RoleAdmin) {
		if err := a.canImpersonateBuiltinRole(types.RoleDatabase); err != nil {
			a.authServer.logger.WarnContext(ctx, "User tried to generate database certificate but is not allowed to impersonate Database system role.",
				"user", a.context.User.GetName(),
				"error", err,
			)
			return nil, trace.AccessDenied(`access denied. The user must be able to impersonate the builtin role and user "Db" in order to generate database certificates, for more info see https://goteleport.com/docs/reference/agent-services/database-access-reference/cli/#tctl-auth-sign.`)
		}
	}
	return a.authServer.GenerateSnowflakeJWT(ctx, req)
}

// canImpersonateBuiltinRole checks if the current user can impersonate the
// provided system role.
func (a *ServerWithRoles) canImpersonateBuiltinRole(role types.SystemRole) error {
	roleCtx, err := authz.NewBuiltinRoleContext(role)
	if err != nil {
		return trace.Wrap(err)
	}
	roleSet := services.RoleSet(roleCtx.Checker.Roles())
	err = a.context.Checker.CheckImpersonate(a.context.User, roleCtx.User, roleSet.WithoutImplicit())
	if err != nil {
		return trace.Wrap(err)
	}
	return nil
}

func (a *ServerWithRoles) checkAccessToApp(app types.Application) error {
	return a.context.Checker.CheckAccess(
		app,
		// MFA is not required for operations on app resources but
		// will be enforced at the connection time.
		services.AccessState{MFAVerified: true})
}

// UpsertApplicationServer registers an application server.
func (a *ScopedServerWithRoles) UpsertApplicationServer(ctx context.Context, server types.AppServer) (*types.KeepAlive, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if _, err := a.scopedContext.CheckerContext.Decision(ctx, server.GetScope(), func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, types.KindAppServer, scopedaccess.Create, scopedaccess.Update)
	}); err != nil {
		return nil, trace.Wrap(err)
	}
	if server.GetScope() != "" {
		// Scoped app servers normally come from agents and must register through a control
		// stream so their scope is bound to the agent's join identity. The AWS console app
		// served through a scoped AWS integration does not follow this path. Allow only
		// scoped apps to be upserted through this endpoint when they are backed with an aws integration.
		if app := server.GetApp(); app == nil || app.GetIntegration() == "" || !app.IsAWSConsole() {
			return nil, trace.BadParameter("scoped app server must register a control stream")
		}
	}
	return a.authServer.UpsertApplicationServer(ctx, server)
}

// DeleteApplicationServer deletes an unscoped application server. It serves
// the legacy AuthService RPC for pre-scopes clients.
//
// Deprecated: Use DeleteAppServer from the presence service instead.
// TODO (williamo): Remove in v20
func (a *ServerWithRoles) DeleteApplicationServer(ctx context.Context, namespace, hostID, name string) error {
	if err := a.ScopedServerWithRoles().scopedContext.AgentOwnedResourceAction("", hostID, types.RoleApp); err != nil {
		if err := a.actionNamespace(namespace, types.KindAppServer, types.VerbDelete); err != nil {
			return trace.Wrap(err)
		}
	}
	return trace.Wrap(a.authServer.DeleteAppServer(ctx, presencev1.DeleteAppServerRequest_builder{
		HostId: hostID,
		Name:   name,
	}.Build()))
}

// DeleteAllApplicationServers deletes all registered application servers.
func (a *ServerWithRoles) DeleteAllApplicationServers(ctx context.Context, namespace string) error {
	if err := a.actionNamespace(namespace, types.KindAppServer, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteAllApplicationServers(ctx, namespace)
}

// GetAppSession gets an application web session.
func (a *ServerWithRoles) GetAppSession(ctx context.Context, req types.GetAppSessionRequest) (types.WebSession, error) {
	session, err := a.authServer.GetAppSession(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	authErr := a.authorizeAction(types.KindWebSession, types.VerbRead)
	if authErr == nil {
		return session, nil
	}

	// Users can fetch their own app sessions without secrets.
	if err := a.currentUserAction(session.GetUser()); err == nil {
		return session.WithoutSecrets(), nil
	}

	return nil, trace.Wrap(authErr)
}

// GetSnowflakeSession gets a Snowflake web session.
func (a *ServerWithRoles) GetSnowflakeSession(ctx context.Context, req types.GetSnowflakeSessionRequest) (types.WebSession, error) {
	session, err := a.authServer.GetSnowflakeSession(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if session.GetSubKind() != types.KindSnowflakeSession {
		return nil, trace.AccessDenied("GetSnowflakeSession only allows reading sessions with SubKind Snowflake")
	}
	// Check if this a database service.
	if !a.hasBuiltinRole(types.RoleDatabase) {
		// Users can only fetch their own web sessions.
		if err := a.currentUserAction(session.GetUser()); err != nil {
			if err := a.authorizeAction(types.KindWebSession, types.VerbRead); err != nil {
				return nil, trace.Wrap(err)
			}
		}
	}
	return session, nil
}

// ListAppSessions gets a paginated list of application web sessions.
func (a *ServerWithRoles) ListAppSessions(ctx context.Context, pageSize int, pageToken, user string) ([]types.WebSession, string, error) {
	if err := a.authorizeAction(types.KindWebSession, types.VerbList, types.VerbRead); err != nil {
		return nil, "", trace.Wrap(err)
	}

	sessions, nextKey, err := a.authServer.ListAppSessions(ctx, pageSize, pageToken, user)
	return sessions, nextKey, trace.Wrap(err)
}

// GetSnowflakeSessions gets all Snowflake web sessions.
// Deprecated: Prefer paginated variant such as [ListSnowflakeSessions]
func (a *ServerWithRoles) GetSnowflakeSessions(ctx context.Context) ([]types.WebSession, error) {
	// Check if this a database service.
	if !a.hasBuiltinRole(types.RoleDatabase) {
		if err := a.authorizeAction(types.KindWebSession, types.VerbList, types.VerbRead); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	out, err := stream.Collect(a.authServer.RangeSnowflakeSessions(ctx, "", ""))
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return out, nil
}

// ListSnowflakeSessions returns a page of Snowflake web sessions.
func (a *ServerWithRoles) ListSnowflakeSessions(ctx context.Context, limit int, start string) ([]types.WebSession, string, error) {
	if !a.hasBuiltinRole(types.RoleDatabase) {
		if err := a.authorizeAction(types.KindWebSession, types.VerbList, types.VerbRead); err != nil {
			return nil, "", trace.Wrap(err)
		}
	}

	return generic.CollectPageAndCursor(
		a.authServer.RangeSnowflakeSessions(ctx, start, ""),
		limit,
		types.WebSession.GetName,
	)
}

// CreateAppSession creates an application web session. Application web
// sessions represent a browser session the client holds.
func (a *ServerWithRoles) CreateAppSession(ctx context.Context, req *proto.CreateAppSessionRequest) (types.WebSession, error) {
	if err := a.currentUserAction(req.Username); err != nil {
		return nil, trace.Wrap(err)
	}

	session, err := a.authServer.CreateAppSession(ctx, req, a.context.Identity.GetIdentity(), a.context.UnmappedIdentity.GetIdentity(), a.context.Checker)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return session.WithoutSecrets(), nil
}

// CreateAppSession creates an application web session. Application web
// sessions represent a browser session the client holds.
func (a *ScopedServerWithRoles) CreateAppSession(
	ctx context.Context, req *proto.CreateAppSessionRequest,
) (types.WebSession, error) {
	if unscoped, ok := a.UnscopedServerWithRoles(); ok {
		s, err := unscoped.CreateAppSession(ctx, req)
		return s, trace.Wrap(err)
	}

	if err := a.scopedCurrentUserAction(req.Username); err != nil {
		return nil, trace.Wrap(err)
	}

	id := a.scopedContext.Identity.GetIdentity()
	session, err := a.authServer.CreateAppSession(
		ctx, req, id, id, a.scopedContext.CheckerContext.CertParams(),
	)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return session.WithoutSecrets(), nil
}

// CreateSnowflakeSession creates a Snowflake web session.
func (a *ServerWithRoles) CreateSnowflakeSession(ctx context.Context, req types.CreateSnowflakeSessionRequest) (types.WebSession, error) {
	// Check if this a database service.
	if !a.hasBuiltinRole(types.RoleDatabase) {
		if err := a.currentUserAction(req.Username); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	snowflakeSession, err := a.authServer.CreateSnowflakeSession(ctx, req, a.context.Identity.GetIdentity(), a.context.Checker)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return snowflakeSession, nil
}

// DeleteAppSession removes an application web session. Scoped users may only
// delete their own sessions. The unscoped path additionally allows users with
// web_session delete privileges to delete other users' sessions.
func (a *ScopedServerWithRoles) DeleteAppSession(ctx context.Context, req types.DeleteAppSessionRequest) error {
	session, err := a.authServer.GetAppSession(ctx, types.GetAppSessionRequest(req))
	if err != nil {
		return trace.Wrap(err)
	}

	if unscoped, ok := a.UnscopedServerWithRoles(); ok {
		if err := unscoped.canDeleteWebSession(session.GetUser()); err != nil {
			return trace.Wrap(err)
		}
	} else {
		if err := a.scopedCurrentUserAction(session.GetUser()); err != nil {
			return trace.Wrap(err)
		}
	}

	return trace.Wrap(a.authServer.DeleteAppSession(ctx, req))
}

// SetAppSessionDBSCPublicKey verifies a DBSC response for an application web session
// and stores the bound public key if the session has not already been bound.
func (a *ServerWithRoles) SetAppSessionDBSCPublicKey(ctx context.Context, sessionID string, responseJWT []byte) error {
	session, err := a.authorizeDBSCRequest(ctx, sessionID, "set DBSC public keys")
	if err != nil {
		return trace.Wrap(err)
	}

	publicKey, err := a.authServer.verifyDBSCResponse(ctx, string(responseJWT), sessionID)
	if err != nil {
		return trace.Wrap(err)
	}

	const iterationLimit = 3
	for range iterationLimit {
		// DBSC public key can only be set once to prevent rebinding to a different key.
		if existingKey := session.GetDBSCPublicKey(); len(existingKey) > 0 {
			// Allow idempotent retries with the same key.
			if bytes.Equal(existingKey, publicKey) {
				return nil
			}
			return trace.AccessDenied("DBSC public key already set for this session")
		}

		session.SetDBSCPublicKey(publicKey)
		if err := a.authServer.UpdateAppSession(ctx, session); err != nil {
			if !trace.IsCompareFailed(err) {
				return trace.Wrap(err)
			}
			// Reload after a compare-and-swap conflict and retry.
			session, err = a.authServer.GetAppSession(ctx, types.GetAppSessionRequest{SessionID: sessionID})
			if err != nil {
				return trace.Wrap(err)
			}
			continue
		}

		return nil
	}

	return trace.LimitExceeded("failed to update app session in %v iterations", iterationLimit)
}

// DeleteSnowflakeSession removes a Snowflake web session.
func (a *ServerWithRoles) DeleteSnowflakeSession(ctx context.Context, req types.DeleteSnowflakeSessionRequest) error {
	snowflakeSession, err := a.authServer.GetSnowflakeSession(ctx, types.GetSnowflakeSessionRequest(req))
	if err != nil {
		return trace.Wrap(err)
	}
	// Check if user can delete this web session.
	if !a.hasBuiltinRole(types.RoleDatabase) {
		if err := a.canDeleteWebSession(snowflakeSession.GetUser()); err != nil {
			return trace.Wrap(err)
		}
	}
	if err := a.authServer.DeleteSnowflakeSession(ctx, req); err != nil {
		return trace.Wrap(err)
	}
	return nil
}

// DeleteAllSnowflakeSessions removes all Snowflake web sessions.
func (a *ServerWithRoles) DeleteAllSnowflakeSessions(ctx context.Context) error {
	if !a.hasBuiltinRole(types.RoleDatabase) {
		if err := a.authorizeAction(types.KindWebSession, types.VerbList, types.VerbDelete); err != nil {
			return trace.Wrap(err)
		}
	}

	if err := a.authServer.DeleteAllSnowflakeSessions(ctx); err != nil {
		return trace.Wrap(err)
	}
	return nil
}

// DeleteAllAppSessions removes all application web sessions.
func (a *ServerWithRoles) DeleteAllAppSessions(ctx context.Context) error {
	if err := a.authorizeAction(types.KindWebSession, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.authServer.DeleteAllAppSessions(ctx); err != nil {
		return trace.Wrap(err)
	}
	return nil
}

// DeleteUserAppSessions deletes all user’s application sessions.
func (a *ServerWithRoles) DeleteUserAppSessions(ctx context.Context, req *proto.DeleteUserAppSessionsRequest) error {
	// First, check if the current user can delete the request user sessions.
	if err := a.canDeleteWebSession(req.Username); err != nil {
		return trace.Wrap(err)
	}

	if err := a.authServer.DeleteUserAppSessions(ctx, req); err != nil {
		return trace.Wrap(err)
	}

	return nil
}

// canDeleteWebSession checks if the current user can delete
// WebSessions from the provided `username`.
func (a *ServerWithRoles) canDeleteWebSession(username string) error {
	if err := a.currentUserAction(username); err != nil {
		if err := a.authorizeAction(types.KindWebSession, types.VerbList, types.VerbDelete); err != nil {
			return trace.Wrap(err)
		}
	}

	return nil
}

// GenerateAppToken creates a JWT token with application access.
func (a *ScopedServerWithRoles) GenerateAppToken(ctx context.Context, req types.GenerateAppTokenRequest) (string, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if _, err := a.scopedContext.CheckerContext.Decision(ctx, req.Scope, func(checker *services.ScopedAccessChecker) error {
		return checker.CheckAccessToRules(&ruleCtx, types.KindJWT, scopedaccess.Create)
	}); err != nil {
		return "", trace.Wrap(err)
	}

	if req.Scope != "" {
		if err := a.authorizeScopedAppToken(req); err != nil {
			return "", trace.Wrap(err)
		}
	}

	token, err := a.authServer.generateAppToken(ctx, req)
	if err != nil {
		return "", trace.Wrap(err)
	}
	return token, nil
}

// authorizeScopedAppToken ensures that the app token generated came from an agent that shares
// the same scope as the application.
func (a *ScopedServerWithRoles) authorizeScopedAppToken(req types.GenerateAppTokenRequest) error {
	if req.AppName == "" {
		return trace.BadParameter("scoped app token request is missing the app name")
	}
	if _, isAgent := a.scopedContext.LocalServerID(); !isAgent || !a.scopedContext.HasBuiltinRole(types.RoleApp) {
		return trace.AccessDenied("scoped app tokens can only be generated by an app agent")
	}
	if agentScope := a.scopedContext.Identity.GetIdentity().GetAgentScope(); !services.AppServerScopesEqual(agentScope, req.Scope) {
		return trace.AccessDenied("agent in scope %q cannot generate a token for an app in scope %q", agentScope, req.Scope)
	}
	return nil
}

// SignDBSCChallenge creates a signed challenge.
func (a *ServerWithRoles) SignDBSCChallenge(ctx context.Context, sessionID string) (string, error) {
	if _, err := a.authorizeDBSCRequest(ctx, sessionID, "sign DBSC challenges"); err != nil {
		return "", trace.Wrap(err)
	}

	challenge, err := a.authServer.signDBSCChallenge(ctx, sessionID)
	if err != nil {
		return "", trace.Wrap(err)
	}
	return challenge, nil
}

// authorizeDBSCRequest verifies that the caller is an allowed proxy for this DBSC session-scoped operation.
// It also loads and returns the target app session for callers that need it.
func (a *ServerWithRoles) authorizeDBSCRequest(ctx context.Context, sessionID string, action string) (types.WebSession, error) {
	isLocalProxy := a.hasBuiltinRole(types.RoleProxy)
	remoteRole, ok := a.context.Identity.(authz.RemoteBuiltinRole)
	if !isLocalProxy && (!a.hasRemoteBuiltinRole(string(types.RoleRemoteProxy)) || !ok) {
		return nil, trace.AccessDenied("only proxies can %s", action)
	}

	// Check to ensure the session exists before proceeding, and that remote proxies
	// only operate on sessions for their own cluster.
	session, err := a.authServer.GetAppSession(ctx, types.GetAppSessionRequest{SessionID: sessionID})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if !isLocalProxy {
		clusterName, err := getAppSessionRouteClusterName(session)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if remoteRole.ClusterName != clusterName {
			return nil, trace.AccessDenied("only the local proxy or a remote proxy of cluster %q can %s", clusterName, action)
		}
	}

	return session, nil
}

func getAppSessionRouteClusterName(session types.WebSession) (string, error) {
	cert, err := tlsca.ParseCertificatePEM(session.GetTLSCert())
	if err != nil {
		return "", trace.Wrap(err, "parsing app session TLS cert")
	}
	identity, err := tlsca.IdentityFromCert(cert)
	if err != nil {
		return "", trace.Wrap(err, "parsing app session identity")
	}
	if identity.RouteToApp.ClusterName == "" {
		return "", trace.BadParameter("app session missing route cluster name")
	}
	return identity.RouteToApp.ClusterName, nil
}

func (a *ServerWithRoles) Close() error {
	return a.authServer.Close()
}

func (a *ScopedServerWithRoles) Close() error {
	return a.authServer.Close()
}

func (a *ServerWithRoles) checkAccessToKubeCluster(cluster types.KubeCluster) error {
	return a.context.Checker.CheckAccess(
		cluster,
		// MFA is not required for operations on kube clusters resources but
		// will be enforced at the connection time.
		services.AccessState{MFAVerified: true})
}

func (a *ScopedServerWithRoles) checkAccessToKubeClusterWithVerbs(ctx context.Context, cluster types.KubeCluster, verbs ...scopedaccess.Verb) error {
	ruleCtx := a.scopedContext.RuleContext()
	_, err := a.scopedContext.CheckerContext.Decision(ctx, cmp.Or(cluster.GetScope(), apiscopes.Root), func(checker *services.ScopedAccessChecker) error {
		if err := checker.CheckAccessToRules(&ruleCtx, types.KindKubernetesCluster, verbs...); err != nil {
			return trace.Wrap(err)
		}

		return checker.Kube().CanAccessCluster(cluster)
	})
	return trace.Wrap(err)
}

// GetKubernetesServers returns all registered kubernetes servers.
func (a *ServerWithRoles) GetKubernetesServers(ctx context.Context) ([]types.KubeServer, error) {
	if err := a.authorizeAction(types.KindKubeServer, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)

	}

	servers, err := a.authServer.GetKubernetesServers(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	// Filter out kube servers the caller doesn't have access to.
	var filtered []types.KubeServer
	for _, server := range servers {
		err := a.checkAccessToKubeCluster(server.GetCluster())
		if err != nil && !trace.IsAccessDenied(err) {
			return nil, trace.Wrap(err)
		} else if err == nil {
			filtered = append(filtered, server)
		}
	}

	return filtered, nil
}

// GetKubernetesServers is the scoped equivalent of [ServerWithRoles.GetKubernetesServers], returning
// only servers the scoped identity has access to.
func (a *ScopedServerWithRoles) GetKubernetesServers(ctx context.Context) ([]types.KubeServer, error) {
	servers, err := a.authServer.GetKubernetesServers(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	var filtered []types.KubeServer
	for _, server := range servers {
		err := a.checkAccessToKubeClusterWithVerbs(ctx, server.GetCluster(), scopedaccess.List, scopedaccess.Read)
		if err != nil && !trace.IsAccessDenied(err) {
			return nil, trace.Wrap(err)
		} else if err == nil {
			filtered = append(filtered, server)
		}
	}

	return filtered, nil
}

// GetApplicationServers returns all registered application servers
// that the calling identity has permissions to view.
func (a *ScopedServerWithRoles) GetApplicationServers(ctx context.Context, namespace string) ([]types.AppServer, error) {
	servers, err := a.authServer.GetApplicationServers(ctx, namespace)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	ruleCtx := a.scopedContext.RuleContext()

	var filtered []types.AppServer
	for _, server := range servers {
		// Identity Center account apps are currently not supported for scoped applications.
		// TODO (williamo/scopes) - potentially look into adding account_assignments into scoped roles.
		if server.GetScope() != "" && server.GetApp().GetSubKind() == types.KindIdentityCenterAccount {
			continue
		}

		_, err := a.scopedContext.CheckerContext.Decision(ctx, server.GetScope(), func(checker *services.ScopedAccessChecker) error {
			if err := checker.CheckAccessToRules(&ruleCtx, types.KindAppServer, scopedaccess.Read, scopedaccess.List); err != nil {
				return trace.Wrap(err)
			}
			return checker.App().CanAccessApp(server.GetApp())
		})
		if err != nil && !trace.IsAccessDenied(err) {
			return nil, trace.Wrap(err)
		} else if err == nil {
			filtered = append(filtered, server)
		}
	}

	return filtered, nil
}

// UpsertKubernetesServer creates or updates a Server representing a teleport
// kubernetes server.
func (a *ServerWithRoles) UpsertKubernetesServer(ctx context.Context, s types.KubeServer) (*types.KeepAlive, error) {
	// TODO(Joerger): DELETE IN v20.0.0 - remove the RoleKube agent-owned path.
	// Only v18 agents attempt to fallback to upsert.
	if err := a.ScopedServerWithRoles().scopedContext.AgentOwnedResourceAction("", s.GetHostID(), types.RoleKube); err != nil {
		if err := a.authorizeAction(types.KindKubeServer, types.VerbCreate, types.VerbUpdate); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	if s.GetScope() != "" {
		return nil, trace.BadParameter("scoped kubernetes server must register a control stream")
	}
	return a.authServer.UpsertKubernetesServer(ctx, s)
}

// DeleteKubernetesServer deletes specified kubernetes server.
//
// Deprecated: Use DeleteKubeServer in the presence service instead.
// TODO (eriktate): remove in v20
func (a *ScopedServerWithRoles) DeleteKubernetesServer(ctx context.Context, req *proto.DeleteKubernetesServerRequest) error {
	var existingServer types.KubeServer
	for server, err := range a.authServer.RangeKubernetesServersWithName(ctx, req.GetName()) {
		if err != nil {
			return trace.Wrap(err)
		}
		// only allow unscoped kube servers to be deleted using this deprecated DeleteKubernetesServer method
		if server.GetScope() == "" && server.GetHostID() == req.GetHostID() {
			existingServer = server
			break
		}
	}
	if existingServer == nil {
		return trace.NotFound("%s %q doesn't exist", types.KindKubeServer, req.GetName())
	}
	if err := a.scopedContext.AgentOwnedResourceAction(existingServer.GetScope(), existingServer.GetHostID(), types.RoleKube); err != nil {
		ruleCtx := a.scopedContext.RuleContext()
		if _, err := a.scopedContext.CheckerContext.Decision(ctx, existingServer.GetScope(), func(checker *services.ScopedAccessChecker) error {
			return checker.CheckAccessToRules(&ruleCtx, types.KindKubeServer, scopedaccess.Delete)
		}); err != nil {
			return trace.Wrap(err)
		}
	}
	return a.authServer.DeleteKubeServer(ctx, presencev1.DeleteKubeServerRequest_builder{
		Scope:  existingServer.GetScope(),
		Name:   req.GetName(),
		HostId: req.GetHostID(),
	}.Build())
}

// DeleteAllKubernetesServers deletes all registered kubernetes servers.
func (a *ServerWithRoles) DeleteAllKubernetesServers(ctx context.Context) error {
	if err := a.authorizeAction(types.KindKubeServer, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteAllKubernetesServers(ctx)
}

// GetNetworkRestrictions retrieves all the network restrictions (allow/deny lists).
func (a *ServerWithRoles) GetNetworkRestrictions(ctx context.Context) (types.NetworkRestrictions, error) {
	if err := a.authorizeAction(types.KindNetworkRestrictions, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GetNetworkRestrictions(ctx)
}

// SetNetworkRestrictions updates the network restrictions.
func (a *ServerWithRoles) SetNetworkRestrictions(ctx context.Context, nr types.NetworkRestrictions) error {
	if err := a.authorizeAction(types.KindNetworkRestrictions, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.SetNetworkRestrictions(ctx, nr)
}

// DeleteNetworkRestrictions deletes the network restrictions.
func (a *ServerWithRoles) DeleteNetworkRestrictions(ctx context.Context) error {
	if err := a.authorizeAction(types.KindNetworkRestrictions, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteNetworkRestrictions(ctx)
}

// GetMFADevices returns a list of MFA devices.
func (a *ServerWithRoles) GetMFADevices(ctx context.Context, req *proto.GetMFADevicesRequest) (*proto.GetMFADevicesResponse, error) {
	return a.authServer.GetMFADevices(ctx, req)
}

// AddMFADeviceSync is implemented by AuthService.AddMFADeviceSync.
func (a *ServerWithRoles) AddMFADeviceSync(ctx context.Context, req *proto.AddMFADeviceSyncRequest) (*proto.AddMFADeviceSyncResponse, error) {
	switch {
	case req.TokenID != "":
	default: // ContextUser
		if !authz.IsLocalOrRemoteUser(a.context) {
			return nil, trace.BadParameter("only end users are allowed to register devices using ContextUser")
		}
	}

	// The following serve as means of authentication for this RPC:
	//   - privilege token (or equivalent)
	//   - authenticated user using non-Proxy identity
	resp, err := a.authServer.AddMFADeviceSync(ctx, req)
	return resp, trace.Wrap(err)
}

// DeleteMFADeviceSync is implemented by AuthService.DeleteMFADeviceSync.
func (a *ServerWithRoles) DeleteMFADeviceSync(ctx context.Context, req *proto.DeleteMFADeviceSyncRequest) error {
	switch {
	case req.TokenID != "":
		// OK. Token holds the user.
	case req.ExistingMFAResponse != nil:
		// Sanity check: caller must be an end user.
		if !authz.IsLocalOrRemoteUser(a.context) {
			return trace.BadParameter("only end users are allowed to delete devices using an MFA authentication challenge")
		}
	default:
		// Let Server.DeleteMFADeviceSync handle the failure.
	}

	return a.authServer.DeleteMFADeviceSync(ctx, req)
}

// IsMFARequired queries whether MFA is required for the specified target.
func (a *ServerWithRoles) IsMFARequired(ctx context.Context, req *proto.IsMFARequiredRequest) (*proto.IsMFARequiredResponse, error) {
	// Check if MFA is required for admin actions. We don't currently have
	// a reason to check the name of the admin action in question.
	if _, ok := req.Target.(*proto.IsMFARequiredRequest_AdminAction); ok {
		if a.context.AdminActionAuthState == authz.AdminActionAuthNotRequired {
			return &proto.IsMFARequiredResponse{
				Required:    false,
				MFARequired: proto.MFARequired_MFA_REQUIRED_NO,
			}, nil
		}
		return &proto.IsMFARequiredResponse{
			Required:    true,
			MFARequired: proto.MFARequired_MFA_REQUIRED_YES,
		}, nil
	}

	// Other than for admin action targets, IsMFARequired should only be called by users.
	if !authz.IsLocalOrRemoteUser(a.context) {
		return nil, trace.AccessDenied("only a user role can call IsMFARequired, got %T", a.context.Checker)
	}

	// Certain hardware-key based private key policies are treated as MFA verification,
	// except for app sessions which can only be attested with the key policy "web_session".
	if a.context.Identity.GetIdentity().PrivateKeyPolicy.MFAVerified() {
		if _, isAppReq := req.Target.(*proto.IsMFARequiredRequest_App); !isAppReq {
			return &proto.IsMFARequiredResponse{
				Required:    false,
				MFARequired: proto.MFARequired_MFA_REQUIRED_NO,
			}, nil
		}
	}

	return a.authServer.isMFARequired(ctx, authz.ScopedContextFromUnscopedContext(&a.context), req)
}

// IsMFARequired is the scoped equivalent of [ServerWithRoles.IsMFARequired].
func (a *ScopedServerWithRoles) IsMFARequired(ctx context.Context, req *proto.IsMFARequiredRequest) (*proto.IsMFARequiredResponse, error) {
	if unscoped, ok := a.UnscopedServerWithRoles(); ok {
		return unscoped.IsMFARequired(ctx, req)
	}

	// Admin actions are not supported for scoped identities.
	if _, ok := req.Target.(*proto.IsMFARequiredRequest_AdminAction); ok {
		return nil, trace.AccessDenied("admin actions are not supported for scoped identities")
	}

	// Scoped identities do not support remote users, so we do a simpler check here.
	if _, isLocal := a.scopedContext.Identity.(authz.LocalUser); !isLocal {
		return nil, trace.AccessDenied("only a user role can call IsMFARequired, got %T", a.scopedContext.Identity)
	}

	// Certain hardware-key based private key policies are treated as MFA verification,
	// except for app sessions which can only be attested with the key policy "web_session".
	if a.scopedContext.Identity.GetIdentity().PrivateKeyPolicy.MFAVerified() {
		if _, isAppReq := req.Target.(*proto.IsMFARequiredRequest_App); !isAppReq {
			return &proto.IsMFARequiredResponse{
				Required:    false,
				MFARequired: proto.MFARequired_MFA_REQUIRED_NO,
			}, nil
		}
	}

	return a.authServer.isMFARequired(ctx, a.scopedContext, req)
}

// SearchEvents allows searching audit events with pagination support.
func (a *ServerWithRoles) SearchEvents(ctx context.Context, req events.SearchEventsRequest) (outEvents []apievents.AuditEvent, lastKey string, err error) {
	if err := a.authorizeAction(types.KindEvent, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}

	outEvents, lastKey, err = a.alog.SearchEvents(ctx, req)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}

	return outEvents, lastKey, nil
}

// SearchUnstructuredEvents allows searching for unstructured audit events with pagination support.
func (a *ServerWithRoles) SearchUnstructuredEvents(ctx context.Context, req events.SearchEventsRequest) (outEvents []*auditlogpb.EventUnstructured, lastKey string, err error) {
	if err := a.authorizeAction(types.KindEvent, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}

	outEvents, lastKey, err = a.alog.SearchUnstructuredEvents(ctx, req)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}
	return outEvents, lastKey, nil
}

// ExportUnstructuredEvents exports events from a given event chunk returned by GetEventExportChunks. This API prioritizes
// performance over ordering and filtering, and is intended for bulk export of events.
func (a *ServerWithRoles) ExportUnstructuredEvents(ctx context.Context, req *auditlogpb.ExportUnstructuredEventsRequest) iter.Seq2[*auditlogpb.ExportEventUnstructured, error] {
	if err := a.authorizeAction(types.KindEvent, types.VerbList); err != nil {
		return stream.Fail[*auditlogpb.ExportEventUnstructured](trace.Wrap(err))
	}

	return a.alog.ExportUnstructuredEvents(ctx, req)
}

// GetEventExportChunks returns a stream of event chunks that can be exported via ExportUnstructuredEvents. The returned
// list isn't ordered and polling for new chunks requires re-consuming the entire stream from the beginning.
func (a *ServerWithRoles) GetEventExportChunks(ctx context.Context, req *auditlogpb.GetEventExportChunksRequest) iter.Seq2[*auditlogpb.EventExportChunk, error] {
	if err := a.authorizeAction(types.KindEvent, types.VerbList); err != nil {
		return stream.Fail[*auditlogpb.EventExportChunk](trace.Wrap(err))
	}

	return a.alog.GetEventExportChunks(ctx, req)
}

// SearchSessionEvents allows searching session audit events with pagination support.
func (a *ServerWithRoles) SearchSessionEvents(ctx context.Context, req events.SearchSessionEventsRequest) (outEvents []apievents.AuditEvent, lastKey string, err error) {
	if req.Cond != nil {
		return nil, "", trace.BadParameter("cond is an internal parameter, should not be set by client")
	}

	if len(req.EventTypes) == 0 {
		req.EventTypes = events.SessionRecordingEvents
	} else {
		for _, t := range req.EventTypes {
			if !slices.Contains(events.SessionRecordingEvents, t) {
				return nil, "", trace.BadParameter("event type %q is not a session recording event. valid event types are: %v", t, events.SessionRecordingEvents)
			}
		}
	}

	cond, err := a.actionForListWithCondition(ctx, types.KindSession, services.SessionIdentifier)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}

	// TODO(codingllama): Refactor cond out of SearchSessionEvents and simplify signature.
	req.Cond = cond
	outEvents, lastKey, err = a.alog.SearchSessionEvents(ctx, req)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}

	return outEvents, lastKey, nil
}

// GetLock gets a lock by name.
func (a *ScopedServerWithRoles) GetLock(ctx context.Context, name string) (types.Lock, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadLock, &ruleCtx); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.GetLock(ctx, name)
}

// GetLocks gets all/in-force locks that match at least one of the targets when specified.
func (a *ScopedServerWithRoles) GetLocks(ctx context.Context, inForceOnly bool, targets ...types.LockTarget) ([]types.Lock, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadAndListLock, &ruleCtx); err != nil {
		return nil, trace.Wrap(err)
	}
	return a.authServer.Cache.GetLocks(ctx, inForceOnly, targets...)
}

// ListLocks returns a page of locks
func (a *ScopedServerWithRoles) ListLocks(ctx context.Context, limit int, startKey string, filter *types.LockFilter) ([]types.Lock, string, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.RiskyAuthorizeUnpinnedRead(ctx, services.UnpinnedReadAndListLock, &ruleCtx); err != nil {
		return nil, "", trace.Wrap(err)
	}

	return a.authServer.Cache.ListLocks(ctx, limit, startKey, filter)
}

// UpsertLock upserts a lock.
func (a *ServerWithRoles) UpsertLock(ctx context.Context, lock types.Lock) error {
	if err := a.authorizeAction(types.KindLock, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	if err := okta.CheckOrigin(&a.context, lock); err != nil {
		return trace.Wrap(err)
	}

	if err := checkOktaLockTarget(ctx, &a.context, a.authServer, lock); err != nil {
		return trace.Wrap(err)
	}

	if err := checkOktaLockAccess(ctx, &a.context, a.authServer, lock.GetName(), types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	if lock.CreatedBy() == "" {
		hasAdmin := a.hasBuiltinRole(types.RoleAdmin)
		createdBy := string(types.RoleAdmin)
		if !hasAdmin {
			createdBy = a.context.User.GetName()
		}
		lock.SetCreatedBy(createdBy)
	}

	if lock.CreatedAt().IsZero() {
		lock.SetCreatedAt(a.authServer.clock.Now().UTC())
	}

	return a.authServer.UpsertLock(ctx, lock)
}

// DeleteLock deletes a lock.
func (a *ServerWithRoles) DeleteLock(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindLock, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := checkOktaLockAccess(ctx, &a.context, a.authServer, name, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteLock(ctx, name)
}

// ReplaceRemoteLocks replaces the set of locks associated with a remote cluster.
func (a *ServerWithRoles) ReplaceRemoteLocks(ctx context.Context, clusterName string, locks []types.Lock) error {
	role, ok := a.context.Identity.(authz.RemoteBuiltinRole)
	if !a.hasRemoteBuiltinRole(string(types.RoleRemoteProxy)) || !ok || role.ClusterName != clusterName {
		return trace.AccessDenied("this request can be only executed by a remote proxy of cluster %q", clusterName)
	}
	return a.authServer.ReplaceRemoteLocks(ctx, clusterName, locks)
}

// StreamSessionEvents streams all events from a given session recording. An error is returned on the first
// channel if one is encountered. Otherwise the event channel is closed when the stream ends.
// The event channel is not closed on error to prevent race conditions in downstream select statements.
func (a *ServerWithRoles) StreamSessionEvents(ctx context.Context, sessionID session.ID, startIndex int64) (chan apievents.AuditEvent, chan error) {
	if err := a.actionForKindSession(ctx, sessionID); err != nil {
		c, e := make(chan apievents.AuditEvent), make(chan error, 1)
		e <- trace.Wrap(err)
		return c, e
	}

	// We can only determine the session type after the streaming started. For
	// this reason, we delay the emit audit event until the first event or if
	// the streaming returns an error.
	cb := func(evt apievents.AuditEvent, _ error) {
		if err := a.authServer.emitter.EmitAuditEvent(ctx, &apievents.SessionRecordingAccess{
			Metadata: apievents.Metadata{
				Type: events.SessionRecordingAccessEvent,
				Code: events.SessionRecordingAccessCode,
			},
			SessionID:    sessionID.String(),
			UserMetadata: a.context.Identity.GetIdentity().GetUserMetadata(),
			SessionType:  string(sessionTypeFromStartEvent(evt)),
			Format:       metadata.SessionRecordingFormatFromContext(ctx),
		}); err != nil {
			a.authServer.logger.ErrorContext(ctx, "Failed to emit stream session event audit event", "error", err)
		}
	}

	return a.alog.StreamSessionEvents(events.ContextWithSessionStartCallback(ctx, cb), sessionID, startIndex)
}

// sessionTypeFromStartEvent determines the session type given the session start
// event.
func sessionTypeFromStartEvent(sessionStart apievents.AuditEvent) types.SessionKind {
	switch e := sessionStart.(type) {
	case *apievents.SessionStart:
		if e.KubernetesCluster != "" {
			return types.KubernetesSessionKind
		}
		return types.SSHSessionKind
	case *apievents.DatabaseSessionStart:
		return types.DatabaseSessionKind
	case *apievents.AppSessionStart:
		return types.AppSessionKind
	case *apievents.WindowsDesktopSessionStart:
		return types.WindowsDesktopSessionKind
	case *apievents.LinuxDesktopSessionStart:
		return types.LinuxDesktopSessionKind
	default:
		return types.UnknownSessionKind
	}
}

func hasInternalBeamsLabel(labels map[string]string) bool {
	for key := range maps.Keys(labels) {
		if strings.HasPrefix(key, types.BeamsInternalLabelPrefix) {
			return true
		}
	}
	return false
}

type labelsResource interface {
	HasDynamicLabels() bool
}

func checkNoDynamicLabels(name string, res labelsResource) error {
	if res.HasDynamicLabels() {
		return errDynamicLabelsNotAllowed(name)
	}
	return nil
}

func checkNoStdioMCP(app types.Application) error {
	if app.IsStdioMCP() {
		return trace.AccessDenied("dynamic apps must not define an stdio MCP")
	}
	return nil
}

// CreateApp creates a new application resource.
func (a *ScopedServerWithRoles) CreateApp(ctx context.Context, app types.Application) error {
	ruleCtx := a.scopedContext.RuleContext()

	// Scoped apps never carry a user-supplied public address (RFD 0309).
	if err := services.EnsureScopedAppPubAddrEmpty(app); err != nil {
		return trace.Wrap(err)
	}

	// Validate before the access check so callers with
	// the correct role see input errors rather than access-denied from
	// a label mismatch on a malformed app.
	if err := services.ValidateApp(app, a.authServer); err != nil {
		return trace.Wrap(err)
	}
	if err := checkNoDynamicLabels("app", app); err != nil {
		return trace.Wrap(err)
	}
	if err := checkNoStdioMCP(app); err != nil {
		return trace.Wrap(err)
	}

	if _, err := a.scopedContext.CheckerContext.Decision(ctx, app.GetScope(), func(checker *services.ScopedAccessChecker) error {
		if err := checker.CheckAccessToRules(&ruleCtx, types.KindApp, scopedaccess.Create); err != nil {
			return err
		}
		return checker.App().CanAccessApp(app)
	}); err != nil {
		return trace.Wrap(err)
	}

	// Users are not allowed to create apps that would be picked up
	// by the beams app_service.
	if hasInternalBeamsLabel(app.GetAllLabels()) {
		return trace.AccessDenied("access denied")
	}

	return trace.Wrap(a.authServer.CreateApp(ctx, app))
}

// UpdateApp updates existing application resource.
func (a *ScopedServerWithRoles) UpdateApp(ctx context.Context, app types.Application) error {
	ruleCtx := a.scopedContext.RuleContext()

	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, types.KindApp, scopedaccess.Update); err != nil {
		return trace.Wrap(err)
	}

	// Scoped apps never carry a user-supplied public address (RFD 0309).
	if err := services.EnsureScopedAppPubAddrEmpty(app); err != nil {
		return trace.Wrap(err)
	}

	// Validate before the existence check so a malformed name returns
	// the input error rather than "doesn't exist".
	if err := services.ValidateApp(app, a.authServer); err != nil {
		return trace.Wrap(err)
	}
	if err := checkNoDynamicLabels("app", app); err != nil {
		return trace.Wrap(err)
	}
	if err := checkNoStdioMCP(app); err != nil {
		return trace.Wrap(err)
	}

	// Don't allow users update apps they don't have access to (e.g.
	// non-matching labels). Make sure to check existing app too.
	existing, err := a.authServer.GetApplication(ctx, presencev1.GetApplicationRequest_builder{
		Scope: app.GetScope(),
		Name:  app.GetName(),
	}.Build())
	if err != nil {
		return trace.Wrap(err)
	}
	if _, err := a.scopedContext.CheckerContext.Decision(ctx, app.GetScope(), func(checker *services.ScopedAccessChecker) error {
		if err := checker.CheckAccessToRules(&ruleCtx, types.KindApp, scopedaccess.Update); err != nil {
			return err
		}
		if err := checker.App().CanAccessApp(existing); err != nil {
			return err
		}
		if err := checker.App().CanAccessApp(app); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return trace.Wrap(err)
	}

	// Users are not allowed to create apps that would be picked up
	// by the beams app_service.
	if hasInternalBeamsLabel(app.GetAllLabels()) {
		return trace.AccessDenied("access denied")
	}

	return trace.Wrap(a.authServer.UpdateApp(ctx, app))
}

// GetApp returns specified application resource.
// TODO (williamo): Remove in v20
//
// Deprecated: Use GetApplication from lib/auth/presence/presencev1/service.go instead.
func (a *ServerWithRoles) GetApp(ctx context.Context, name string) (types.Application, error) {
	if err := a.authorizeAction(types.KindApp, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	app, err := a.authServer.GetApplication(ctx, presencev1.GetApplicationRequest_builder{Name: name}.Build())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if err := a.checkAccessToApp(app); err != nil {
		return nil, trace.Wrap(err)
	}
	return app, nil
}

// GetApps returns all application resources.
// TODO (williamo): Remove in v20
//
// Deprecated: Use ListApplications from lib/auth/presence/presencev1/service.go instead.
func (a *ServerWithRoles) GetApps(ctx context.Context) (result []types.Application, err error) {
	if err := a.authorizeAction(types.KindApp, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	// Legacy callers can only get unscoped apps
	scopeFilter := a.ScopedServerWithRoles().scopedContext.CheckerContext.ResolveScopeFilter(nil)
	// Filter out apps user doesn't have access to.
	for app, err := range a.authServer.RangeApplications(ctx, presencev1.ListApplicationsRequest_builder{
		ScopeFilter: scopeFilter,
	}.Build()) {
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if err := a.checkAccessToApp(app); err == nil {
			result = append(result, app)
		}
	}
	return result, nil
}

// ListApps returns a page of application resources.
// TODO (williamo): Remove in v20
//
// Deprecated: Use ListApplications from lib/auth/presence/presencev1/service.go instead.
func (a *ServerWithRoles) ListApps(ctx context.Context, limit int, startKey string) ([]types.Application, string, error) {
	if err := a.authorizeAction(types.KindApp, types.VerbList, types.VerbRead); err != nil {
		return nil, "", trace.Wrap(err)
	}

	if limit <= 0 || limit > apidefaults.DefaultChunkSize {
		limit = apidefaults.DefaultChunkSize
	}

	var result []types.Application
	// Legacy callers can only list unscoped apps
	scopeFilter := a.ScopedServerWithRoles().scopedContext.CheckerContext.ResolveScopeFilter(nil)
	// Filter out apps user doesn't have access to.
	for app, err := range a.authServer.RangeApplications(ctx, presencev1.ListApplicationsRequest_builder{
		PageToken:   startKey,
		ScopeFilter: scopeFilter,
	}.Build()) {
		if err != nil {
			return nil, "", trace.Wrap(err)
		}

		if err := a.checkAccessToApp(app); err == nil {
			if len(result) == limit {
				// For unscoped apps the cursor is the bare name, which is what
				// legacy callers expect as a start key.
				return result, services.GetCursorForApp(app), nil
			}

			result = append(result, app)
		}
	}
	return result, "", nil
}

// DeleteApp removes the specified application resource.
//
// Deprecated: Use DeleteApplication from lib/auth/presence/presencev1/service.go instead.
// TODO (williamo): Remove in v20
func (a *ServerWithRoles) DeleteApp(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindApp, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	// Make sure user has access to the application before deleting.
	app, err := a.authServer.GetApplication(ctx, presencev1.GetApplicationRequest_builder{Name: name}.Build())
	if err != nil {
		return trace.Wrap(err)
	}
	if err := a.checkAccessToApp(app); err != nil {
		return trace.Wrap(err)
	}

	return trace.Wrap(a.authServer.DeleteApp(ctx, name))
}

// DeleteAllApps removes all application resources.
func (a *ServerWithRoles) DeleteAllApps(ctx context.Context) error {
	if err := a.authorizeAction(types.KindApp, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	// Legacy callers should only be able to delete unscoped apps
	scopeFilter := a.ScopedServerWithRoles().scopedContext.CheckerContext.ResolveScopeFilter(nil)
	// Make sure to only delete apps user has access to.
	for app, err := range a.authServer.RangeApplications(ctx, presencev1.ListApplicationsRequest_builder{
		ScopeFilter: scopeFilter,
	}.Build()) {
		if err != nil {
			return trace.Wrap(err)
		}
		if err := a.checkAccessToApp(app); err == nil {
			if err := a.authServer.DeleteApp(ctx, app.GetName()); err != nil {
				return trace.Wrap(err)
			}
		}
	}
	return nil
}

// CreateKubernetesCluster creates a new kubernetes cluster resource.
func (a *ScopedServerWithRoles) CreateKubernetesCluster(ctx context.Context, cluster types.KubeCluster) error {
	ruleCtx := a.scopedContext.RuleContext()
	if _, err := a.scopedContext.CheckerContext.Decision(ctx, cluster.GetScope(), func(checker *services.ScopedAccessChecker) error {
		if err := checker.CheckAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Create); err != nil {
			return err
		}
		// Don't allow users to create clusters they wouldn't have access to (e.g.
		// non-matching labels).
		return checker.Kube().CanAccessCluster(cluster)
	}); err != nil {
		return trace.Wrap(err)
	}
	if err := checkNoDynamicLabels("kubernetes cluster", cluster); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.CreateKubernetesCluster(ctx, cluster))
}

// UpdateKubernetesCluster updates existing kubernetes cluster resource.
func (a *ScopedServerWithRoles) UpdateKubernetesCluster(ctx context.Context, cluster types.KubeCluster) error {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Update); err != nil {
		return trace.Wrap(err)
	}

	// Don't allow users update clusters they don't have access to (e.g.
	// non-matching labels). Make sure to check existing cluster too.
	existing, err := a.authServer.GetKubeCluster(ctx, presencev1.GetKubeClusterRequest_builder{
		Scope: cluster.GetScope(),
		Name:  cluster.GetName(),
	}.Build())
	if err != nil {
		return trace.Wrap(err)
	}
	if _, err := a.scopedContext.CheckerContext.Decision(ctx, cluster.GetScope(), func(checker *services.ScopedAccessChecker) error {
		if err := checker.CheckAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Update); err != nil {
			return err
		}
		if err := checker.Kube().CanAccessCluster(existing); err != nil {
			return err
		}
		if err := checker.Kube().CanAccessCluster(cluster); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return trace.Wrap(err)
	}

	// We check if the scope has changed after the decision so we can provide a useful error message.
	// We do a naive equality check to cover when both scopes are empty and apiscopes.Compare for a more complete check
	// when at least one scope is set.
	if existing.GetScope() != cluster.GetScope() && apiscopes.Compare(existing.GetScope(), cluster.GetScope()) != apiscopes.Equivalent {
		return trace.BadParameter("scope of existing kubernetes cluster cannot be changed")
	}

	if err := checkNoDynamicLabels("kubernetes cluster", cluster); err != nil {
		return trace.Wrap(err)
	}

	return trace.Wrap(a.authServer.UpdateKubernetesCluster(ctx, cluster))
}

// GetKubernetesCluster returns specified kubernetes cluster resource.
//
// NOTE: this and the other legacy kube cluster reads below are what outdated clients reach, so they
// must retain their legacy secret-inclusive behavior, hence with_secrets and the Secrets verb. The
// secret-exclusive-by-default model is implemented by the newere presencev1 service methods.
//
// Deprecated: Use GetKubeCluster from lib/auth/presence/presencev1/service.go instead.
// TODO (eriktate): Remove in v20
func (a *ScopedServerWithRoles) GetKubernetesCluster(ctx context.Context, name string) (types.KubeCluster, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Secrets); err != nil {
		return nil, trace.Wrap(err)
	}

	kubeCluster, err := a.authServer.GetKubeCluster(ctx, presencev1.GetKubeClusterRequest_builder{
		Name:        name,
		WithSecrets: true,
	}.Build())
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if _, err := a.scopedContext.CheckerContext.Decision(ctx, kubeCluster.GetScope(), func(checker *services.ScopedAccessChecker) error {
		if err := checker.CheckAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Secrets); err != nil {
			return err
		}
		return checker.Kube().CanAccessCluster(kubeCluster)
	}); err != nil {
		return nil, trace.Wrap(err)
	}

	return kubeCluster, nil
}

// GetKubernetesClusters returns all kubernetes cluster resources.
func (a *ScopedServerWithRoles) GetKubernetesClusters(ctx context.Context) (result []types.KubeCluster, err error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Secrets, scopedaccess.List); err != nil {
		return nil, trace.Wrap(err)
	}

	out, err := stream.Collect(
		stream.FilterMap(
			a.authServer.RangeKubeClusters(ctx, presencev1.ListKubeClustersRequest_builder{
				ScopeFilter: a.scopedContext.CheckerContext.ResolveScopeFilter(nil),
				WithSecrets: true,
			}.Build()),
			func(cluster types.KubeCluster) (types.KubeCluster, bool) {
				// Filter out kube clusters user doesn't have access to.
				if _, err := a.scopedContext.CheckerContext.Decision(ctx, cluster.GetScope(), func(checker *services.ScopedAccessChecker) error {
					if err := checker.CheckAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Secrets, scopedaccess.List); err != nil {
						return err
					}
					return checker.Kube().CanAccessCluster(cluster)
				}); err == nil {
					return cluster, true
				}
				return nil, false
			},
		),
	)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return out, nil
}

// ListKubernetesClusters returns a page of registered kubernetes clusters.
//
// Deprecated: Use ListKubeClusters from lib/auth/presence/presencev1/service.go instead.
// TODO (eriktate): Remove in v20
func (a *ScopedServerWithRoles) ListKubernetesClusters(ctx context.Context, limit int, start string) ([]types.KubeCluster, string, error) {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Secrets, scopedaccess.List); err != nil {
		return nil, "", trace.Wrap(err)
	}

	return generic.CollectPageAndCursor(
		stream.FilterMap(
			a.authServer.RangeKubeClusters(ctx, presencev1.ListKubeClustersRequest_builder{
				PageToken:   start,
				ScopeFilter: a.scopedContext.CheckerContext.ResolveScopeFilter(nil),
				WithSecrets: true,
			}.Build()),
			func(cluster types.KubeCluster) (types.KubeCluster, bool) {
				// Filter out kube clusters user doesn't have access to.
				if _, err := a.scopedContext.CheckerContext.Decision(ctx, cluster.GetScope(), func(checker *services.ScopedAccessChecker) error {
					if err := checker.CheckAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Secrets, scopedaccess.List); err != nil {
						return err
					}
					return checker.Kube().CanAccessCluster(cluster)
				}); err == nil {
					return cluster, true
				}
				return nil, false
			},
		),
		limit,
		services.GetCursorForKubeCluster,
	)
}

// DeleteKubernetesCluster removes the specified kubernetes cluster resource.
//
// Deprecated: Use DeleteKubeCluster from lib/auth/presence/presencev1/service.go instead.
// TODO (eriktate): Remove in v20
func (a *ScopedServerWithRoles) DeleteKubernetesCluster(ctx context.Context, name string) error {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Delete); err != nil {
		return trace.Wrap(err)
	}
	// Make sure user has access to the kubernetes cluster before deleting.
	cluster, err := a.authServer.GetKubeCluster(ctx, presencev1.GetKubeClusterRequest_builder{
		Name: name,
	}.Build())
	if err != nil {
		return trace.Wrap(err)
	}
	if _, err := a.scopedContext.CheckerContext.Decision(ctx, cluster.GetScope(), func(checker *services.ScopedAccessChecker) error {
		if err := checker.CheckAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Delete); err != nil {
			return err
		}
		return checker.Kube().CanAccessCluster(cluster)
	}); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.DeleteKubeCluster(ctx, presencev1.DeleteKubeClusterRequest_builder{
		Name: name,
	}.Build()))
}

// DeleteAllKubernetesClusters removes all kubernetes cluster resources.
func (a *ScopedServerWithRoles) DeleteAllKubernetesClusters(ctx context.Context) error {
	ruleCtx := a.scopedContext.RuleContext()
	if err := a.scopedContext.CheckerContext.CheckMaybeHasAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.List, scopedaccess.Delete); err != nil {
		return trace.Wrap(err)
	}
	// Make sure to only delete kubernetes cluster user has access to.
	clusters, err := a.authServer.GetKubernetesClusters(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	var deletedAtLeastOneCluster bool
	for _, cluster := range clusters {
		if _, err := a.scopedContext.CheckerContext.Decision(ctx, cluster.GetScope(), func(checker *services.ScopedAccessChecker) error {
			if err := checker.CheckAccessToRules(&ruleCtx, types.KindKubernetesCluster, scopedaccess.Delete, scopedaccess.List); err != nil {
				return err
			}
			return checker.Kube().CanAccessCluster(cluster)
		}); err == nil {
			if err := a.authServer.DeleteKubeCluster(ctx, presencev1.DeleteKubeClusterRequest_builder{
				Scope: cluster.GetScope(),
				Name:  cluster.GetName(),
			}.Build()); err != nil {
				return trace.Wrap(err)
			}
			deletedAtLeastOneCluster = true
		}
	}

	// if we found clusters to be deleted but there were no successful deletions, at least on
	// return an access denied error so the caller knows the deletion was not successful
	if len(clusters) > 0 && !deletedAtLeastOneCluster {
		return trace.AccessDenied("access denied (decision)")
	}
	return nil
}

func (a *ServerWithRoles) checkAccessToNode(node types.Server) error {
	// For certain built-in roles, continue to allow full access and return
	// the full set of nodes to not break existing clusters during migration.
	//
	// In addition, allow proxy (and remote proxy) to access all nodes for its
	// smart resolution address resolution. Once the smart resolution logic is
	// moved to the auth server, this logic can be removed.
	builtinRole := authz.HasBuiltinRole(a.context, string(types.RoleAdmin)) ||
		authz.HasBuiltinRole(a.context, string(types.RoleProxy)) ||
		HasRemoteBuiltinRole(a.context, string(types.RoleRemoteProxy))

	if builtinRole {
		return nil
	}

	return a.context.Checker.CheckAccess(node,
		// MFA is not required for operations on node resources but
		// will be enforced at the connection time.
		services.AccessState{MFAVerified: true})
}

func (a *ServerWithRoles) checkAccessToDatabase(database types.Database) error {
	return a.context.Checker.CheckAccess(database,
		// MFA is not required for operations on database resources but
		// will be enforced at the connection time.
		services.AccessState{MFAVerified: true})
}

// CreateDatabase creates a new database resource.
func (a *ServerWithRoles) CreateDatabase(ctx context.Context, database types.Database) error {
	if err := a.authorizeAction(types.KindDatabase, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}
	// Don't allow users create databases they wouldn't have access to (e.g.
	// non-matching labels).
	if err := a.checkAccessToDatabase(database); err != nil {
		return trace.Wrap(err)
	}
	if err := checkNoDynamicLabels("database", database); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.CreateDatabase(ctx, database))
}

// UpdateDatabase updates existing database resource.
func (a *ServerWithRoles) UpdateDatabase(ctx context.Context, database types.Database) error {
	if err := a.authorizeAction(types.KindDatabase, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}
	// Don't allow users update databases they don't have access to (e.g.
	// non-matching labels). Make sure to check existing database too.
	existing, err := a.authServer.GetDatabase(ctx, database.GetName())
	if err != nil {
		return trace.Wrap(err)
	}
	if err := a.checkAccessToDatabase(existing); err != nil {
		return trace.Wrap(err)
	}
	if err := a.checkAccessToDatabase(database); err != nil {
		return trace.Wrap(err)
	}
	if err := checkNoDynamicLabels("database", database); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.UpdateDatabase(ctx, database))
}

// GetDatabase returns specified database resource.
func (a *ServerWithRoles) GetDatabase(ctx context.Context, name string) (types.Database, error) {
	if err := a.authorizeAction(types.KindDatabase, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	database, err := a.authServer.GetDatabase(ctx, name)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if err := a.checkAccessToDatabase(database); err != nil {
		return nil, trace.Wrap(err)
	}
	return database, nil
}

// GetDatabases returns all database resources.
// Deprecated: Prefer paginated variant such as [ListDatabases] or [RangeDatabases]
func (a *ServerWithRoles) GetDatabases(ctx context.Context) (result []types.Database, err error) {
	if err := a.authorizeAction(types.KindDatabase, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	// Filter out databases user doesn't have access to.
	databases, err := a.authServer.GetDatabases(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	for _, database := range databases {
		if err := a.checkAccessToDatabase(database); err == nil {
			result = append(result, database)
		}
	}
	return result, nil
}

// ListDatabases returns a page of database resources.
func (a *ServerWithRoles) ListDatabases(ctx context.Context, limit int, startKey string) ([]types.Database, string, error) {
	if err := a.authorizeAction(types.KindDatabase, types.VerbList, types.VerbRead); err != nil {
		return nil, "", trace.Wrap(err)
	}

	return generic.CollectPageAndCursor(
		stream.FilterMap(
			a.authServer.RangeDatabases(ctx, startKey, ""),
			func(db types.Database) (types.Database, bool) {
				if a.checkAccessToDatabase(db) == nil {
					return db, true
				}
				return nil, false
			},
		),
		limit,
		types.Database.GetName,
	)
}

// DeleteDatabase removes the specified database resource.
func (a *ServerWithRoles) DeleteDatabase(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindDatabase, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	// Make sure user has access to the database before deleting.
	database, err := a.authServer.GetDatabase(ctx, name)
	if err != nil {
		return trace.Wrap(err)
	}
	if err := a.checkAccessToDatabase(database); err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(a.authServer.DeleteDatabase(ctx, name))
}

// DeleteAllDatabases removes all database resources.
func (a *ServerWithRoles) DeleteAllDatabases(ctx context.Context) error {
	if err := a.authorizeAction(types.KindDatabase, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	// Make sure to only delete databases user has access to.
	databases, err := a.authServer.GetDatabases(ctx)
	if err != nil {
		return trace.Wrap(err)
	}
	for _, database := range databases {
		if err := a.checkAccessToDatabase(database); err == nil {
			if err := a.authServer.DeleteDatabase(ctx, database.GetName()); err != nil {
				return trace.Wrap(err)
			}
		}
	}
	return nil
}

// GetWindowsDesktopServices returns all registered windows desktop services.
func (a *ServerWithRoles) GetWindowsDesktopServices(ctx context.Context) ([]types.WindowsDesktopService, error) {
	if err := a.authorizeAction(types.KindWindowsDesktopService, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	services, err := a.authServer.GetWindowsDesktopServices(ctx)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return services, nil
}

// GetWindowsDesktopService returns a registered windows desktop service by name.
func (a *ServerWithRoles) GetWindowsDesktopService(ctx context.Context, name string) (types.WindowsDesktopService, error) {
	if err := a.authorizeAction(types.KindWindowsDesktopService, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	service, err := a.authServer.GetWindowsDesktopService(ctx, name)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return service, nil
}

// UpsertWindowsDesktopService creates or updates a new windows desktop service.
func (a *ServerWithRoles) UpsertWindowsDesktopService(ctx context.Context, s types.WindowsDesktopService) (*types.KeepAlive, error) {
	// TODO(wethreetrees): DELETE IN 20 - all supported agents will be using HeartbeatV2
	if err := a.ScopedServerWithRoles().scopedContext.AgentOwnedResourceAction("", s.GetName(), types.RoleWindowsDesktop); err != nil {
		if err := a.authorizeAction(types.KindWindowsDesktopService, types.VerbCreate, types.VerbUpdate); err != nil {
			return nil, trace.Wrap(err)
		}
	}
	return a.authServer.UpsertWindowsDesktopService(ctx, s)
}

// DeleteWindowsDesktopService removes the specified windows desktop service.
func (a *ServerWithRoles) DeleteWindowsDesktopService(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindWindowsDesktopService, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteWindowsDesktopService(ctx, name)
}

// DeleteAllWindowsDesktopServices removes all registered windows desktop services.
func (a *ServerWithRoles) DeleteAllWindowsDesktopServices(ctx context.Context) error {
	if err := a.authorizeAction(types.KindWindowsDesktopService, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteAllWindowsDesktopServices(ctx)
}

// GetWindowsDesktops returns all registered windows desktop hosts.
func (a *ServerWithRoles) GetWindowsDesktops(ctx context.Context, filter types.WindowsDesktopFilter) ([]types.WindowsDesktop, error) {
	if err := a.authorizeAction(types.KindWindowsDesktop, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}
	hosts, err := a.authServer.GetWindowsDesktops(ctx, filter)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	filtered, err := a.filterWindowsDesktops(hosts)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return filtered, nil
}

// ListWindowsDesktops returns a page of registered Windows desktop hosts.
func (a *ServerWithRoles) ListWindowsDesktops(ctx context.Context, req types.ListWindowsDesktopsRequest) (*types.ListWindowsDesktopsResponse, error) {
	if err := a.authorizeAction(types.KindWindowsDesktop, types.VerbList, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	var resp types.ListWindowsDesktopsResponse
	desktopStream := stream.FilterMap(a.authServer.streamWindowsDesktops(ctx, req), func(d types.WindowsDesktop) (types.WindowsDesktop, bool) {
		if err := a.checkAccessToWindowsDesktop(d); err == nil {
			return d, true
		}

		return nil, false
	})

	limit := cmp.Or(req.Limit, apidefaults.DefaultChunkSize)
	for desktop, err := range desktopStream {
		if err != nil {
			return nil, trace.Wrap(err)
		}

		if len(resp.Desktops) == limit {
			resp.NextKey = desktop.GetHostID() + "/" + desktop.GetName()
			break
		}

		resp.Desktops = append(resp.Desktops, desktop)
	}

	return &resp, nil
}

// CreateWindowsDesktop creates a new windows desktop host.
func (a *ServerWithRoles) CreateWindowsDesktop(ctx context.Context, s types.WindowsDesktop) error {
	if err := a.authorizeAction(types.KindWindowsDesktop, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}
	if err := a.checkAccessToWindowsDesktop(s); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.CreateWindowsDesktop(ctx, s)
}

// UpdateWindowsDesktop updates an existing windows desktop host.
func (a *ServerWithRoles) UpdateWindowsDesktop(ctx context.Context, s types.WindowsDesktop) error {
	if err := a.authorizeAction(types.KindWindowsDesktop, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	existing, err := a.authServer.GetWindowsDesktops(ctx,
		types.WindowsDesktopFilter{HostID: s.GetHostID(), Name: s.GetName()})
	if err != nil {
		return trace.Wrap(err)
	}
	if len(existing) == 0 {
		return trace.NotFound("no windows desktops with HostID %s and Name %s",
			s.GetHostID(), s.GetName())
	}

	if err := a.checkAccessToWindowsDesktop(existing[0]); err != nil {
		return trace.Wrap(err)
	}
	if err := a.checkAccessToWindowsDesktop(s); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.UpdateWindowsDesktop(ctx, s)
}

// UpsertWindowsDesktop updates a windows desktop resource, creating it if it doesn't exist.
func (a *ServerWithRoles) UpsertWindowsDesktop(ctx context.Context, s types.WindowsDesktop) error {
	if err := a.ScopedServerWithRoles().scopedContext.AgentOwnedResourceAction("", s.GetHostID(), types.RoleWindowsDesktop); err == nil {
		return a.authServer.UpsertWindowsDesktop(ctx, s)
	}

	// Ensure caller has both Create and Update permissions.
	if err := a.authorizeAction(types.KindWindowsDesktop, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	if s.GetHostID() == "" {
		// dont try to insert desktops with empty hostIDs
		return nil
	}

	// If the desktop exists, check access, if it doesn't, continue.
	existing, err := a.authServer.GetWindowsDesktops(
		ctx,
		types.WindowsDesktopFilter{HostID: s.GetHostID(), Name: s.GetName()},
	)
	if err == nil && len(existing) != 0 {
		if err := a.checkAccessToWindowsDesktop(existing[0]); err != nil {
			return trace.Wrap(err)
		}
	} else if err != nil && !trace.IsNotFound(err) {
		return trace.Wrap(err)
	}

	if err := a.checkAccessToWindowsDesktop(s); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.UpsertWindowsDesktop(ctx, s)
}

// DeleteWindowsDesktop removes the specified Windows desktop host.
// Note: unlike GetWindowsDesktops, this will delete at-most one desktop.
// Passing an empty host ID will not trigger "delete all" behavior. To delete
// all desktops, use DeleteAllWindowsDesktops.
func (a *ServerWithRoles) DeleteWindowsDesktop(ctx context.Context, hostID, name string) error {
	if err := a.ScopedServerWithRoles().scopedContext.AgentOwnedResourceAction("", hostID, types.RoleWindowsDesktop); err == nil {
		return a.authServer.DeleteWindowsDesktop(ctx, hostID, name)
	}
	if err := a.authorizeAction(types.KindWindowsDesktop, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	desktop, err := a.authServer.GetWindowsDesktops(ctx,
		types.WindowsDesktopFilter{HostID: hostID, Name: name})
	if err != nil {
		return trace.Wrap(err)
	}
	if len(desktop) == 0 {
		return trace.NotFound("no windows desktops with HostID %s and Name %s",
			hostID, name)
	}
	if err := a.checkAccessToWindowsDesktop(desktop[0]); err != nil {
		return trace.Wrap(err)
	}
	return a.authServer.DeleteWindowsDesktop(ctx, hostID, name)
}

// DeleteAllWindowsDesktops removes all registered windows desktop hosts.
func (a *ServerWithRoles) DeleteAllWindowsDesktops(ctx context.Context) error {
	if err := a.authorizeAction(types.KindWindowsDesktop, types.VerbList, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	// Only delete the desktops the user has access to.
	desktops, err := a.authServer.GetWindowsDesktops(ctx, types.WindowsDesktopFilter{})
	if err != nil {
		return trace.Wrap(err)
	}
	for _, desktop := range desktops {
		if err := a.checkAccessToWindowsDesktop(desktop); err == nil {
			if err := a.authServer.DeleteWindowsDesktop(ctx, desktop.GetHostID(), desktop.GetName()); err != nil {
				return trace.Wrap(err)
			}
		}
	}
	return nil
}

func (a *ServerWithRoles) filterWindowsDesktops(desktops []types.WindowsDesktop) ([]types.WindowsDesktop, error) {
	filtered := make([]types.WindowsDesktop, 0, len(desktops))
	for _, desktop := range desktops {
		if err := a.checkAccessToWindowsDesktop(desktop); err == nil {
			filtered = append(filtered, desktop)
		}
	}

	return filtered, nil
}

func (a *ServerWithRoles) checkAccessToWindowsDesktop(w types.WindowsDesktop) error {
	return a.context.Checker.CheckAccess(w,
		// MFA is not required for operations on desktop resources
		services.AccessState{MFAVerified: true},
		// Note: we don't use the Windows login matcher here, as we won't know what OS user
		// the user is trying to log in as until they initiate the connection.
	)
}

// GenerateWindowsDesktopCert generates a certificate for Windows RDP or SQL Server
// authentication.
func (a *ServerWithRoles) GenerateWindowsDesktopCert(ctx context.Context, req *proto.WindowsDesktopCertRequest) (*proto.WindowsDesktopCertResponse, error) {
	// Only windows_desktop_service should be requesting Windows certificates.
	// (We also allow RoleAdmin for tctl auth sign)
	if !a.hasBuiltinRole(types.RoleWindowsDesktop, types.RoleAdmin) {
		return nil, trace.AccessDenied("access denied")
	}
	return a.authServer.GenerateWindowsDesktopCert(ctx, req)
}

func (a *ServerWithRoles) GetDesktopBootstrapScript(ctx context.Context) (*proto.DesktopBootstrapScriptResponse, error) {
	// No sensitive information is returned in the bootstrap script.
	return a.authServer.GetDesktopBootstrapScript(ctx)
}

// GetConnectionDiagnostic returns the connection diagnostic with the matching name
func (a *ServerWithRoles) GetConnectionDiagnostic(ctx context.Context, name string) (types.ConnectionDiagnostic, error) {
	if err := a.authorizeAction(types.KindConnectionDiagnostic, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	connectionsDiagnostic, err := a.authServer.GetConnectionDiagnostic(ctx, name)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return connectionsDiagnostic, nil
}

// CreateConnectionDiagnostic creates a new connection diagnostic.
func (a *ServerWithRoles) CreateConnectionDiagnostic(ctx context.Context, connectionDiagnostic types.ConnectionDiagnostic) error {
	if err := a.authorizeAction(types.KindConnectionDiagnostic, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}

	if err := a.authServer.CreateConnectionDiagnostic(ctx, connectionDiagnostic); err != nil {
		return trace.Wrap(err)
	}

	return nil
}

// UpdateConnectionDiagnostic updates a connection diagnostic.
func (a *ServerWithRoles) UpdateConnectionDiagnostic(ctx context.Context, connectionDiagnostic types.ConnectionDiagnostic) error {
	if err := a.authorizeAction(types.KindConnectionDiagnostic, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	if err := a.authServer.UpdateConnectionDiagnostic(ctx, connectionDiagnostic); err != nil {
		return trace.Wrap(err)
	}

	return nil
}

// AppendDiagnosticTrace adds a new trace for the given ConnectionDiagnostic.
func (a *ServerWithRoles) AppendDiagnosticTrace(ctx context.Context, name string, t *types.ConnectionDiagnosticTrace) (types.ConnectionDiagnostic, error) {
	if err := a.authorizeAction(types.KindConnectionDiagnostic, types.VerbUpdate); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.AppendDiagnosticTrace(ctx, name, t)
}

// StartAccountRecovery is implemented by AuthService.StartAccountRecovery.
func (a *ServerWithRoles) StartAccountRecovery(ctx context.Context, req *proto.StartAccountRecoveryRequest) (types.UserToken, error) {
	return a.authServer.StartAccountRecovery(ctx, req)
}

// VerifyAccountRecovery is implemented by AuthService.VerifyAccountRecovery.
func (a *ServerWithRoles) VerifyAccountRecovery(ctx context.Context, req *proto.VerifyAccountRecoveryRequest) (types.UserToken, error) {
	// The token provides its own authorization and authentication.
	return a.authServer.VerifyAccountRecovery(ctx, req)
}

// CompleteAccountRecovery is implemented by AuthService.CompleteAccountRecovery.
func (a *ServerWithRoles) CompleteAccountRecovery(ctx context.Context, req *proto.CompleteAccountRecoveryRequest) error {
	// The token provides its own authorization and authentication.
	return a.authServer.CompleteAccountRecovery(ctx, req)
}

// CreateAccountRecoveryCodes is implemented by AuthService.CreateAccountRecoveryCodes.
func (a *ServerWithRoles) CreateAccountRecoveryCodes(ctx context.Context, req *proto.CreateAccountRecoveryCodesRequest) (*proto.RecoveryCodes, error) {
	return a.authServer.CreateAccountRecoveryCodes(ctx, req)
}

// GetAccountRecoveryToken is implemented by AuthService.GetAccountRecoveryToken.
func (a *ServerWithRoles) GetAccountRecoveryToken(ctx context.Context, req *proto.GetAccountRecoveryTokenRequest) (types.UserToken, error) {
	return a.authServer.GetAccountRecoveryToken(ctx, req)
}

// CreateAuthenticateChallenge is implemented by AuthService.CreateAuthenticateChallenge.
func (a *ServerWithRoles) CreateAuthenticateChallenge(ctx context.Context, req *proto.CreateAuthenticateChallengeRequest) (*proto.MFAAuthenticateChallenge, error) {
	isLocalOrRemoteUser := authz.IsLocalOrRemoteUser(a.context)

	// Run preliminary user checks first.
	switch req.GetRequest().(type) {
	case *proto.CreateAuthenticateChallengeRequest_UserCredentials:
	case *proto.CreateAuthenticateChallengeRequest_RecoveryStartTokenID:
	case *proto.CreateAuthenticateChallengeRequest_Passwordless:
	default: // nil or *proto.CreateAuthenticateChallengeRequest_ContextUser:
		if !isLocalOrRemoteUser {
			return nil, trace.Wrap(&mfa.ErrMFANotSupportedContextUser)
		}
	}

	// Have we been asked to check if MFA is necessary? Resolve that first.
	//
	// We run the check in this layer, instead of under Server.IsMFARequired,
	// because the ServerWithRoles.IsMFARequired variant adds logic of its own.
	var mfaRequired proto.MFARequired
	if req.MFARequiredCheck != nil {
		// Return a nicer error message.
		if !isLocalOrRemoteUser {
			return nil, trace.Wrap(&mfa.ErrMFANotSupportedMFARequiredCheck)
		}

		mfaRequiredResp, err := a.IsMFARequired(ctx, req.MFARequiredCheck)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		// Exit early if we are certain that MFA is not necessary.
		if !mfaRequiredResp.Required {
			return &proto.MFAAuthenticateChallenge{
				// No challenges provided.
				MFARequired: mfaRequiredResp.MFARequired,
			}, nil
		}
		mfaRequired = mfaRequiredResp.MFARequired
	}

	// The following serve as means of authentication for this RPC:
	//   - username + password, anyone who has user's password can generate a sign request
	//   - token provide its own auth
	//   - the user extracted from context can create their own challenges
	authnChal, err := a.authServer.CreateAuthenticateChallenge(ctx, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Set MFA requirement queried above, if any.
	authnChal.MFARequired = mfaRequired
	return authnChal, nil
}

// CreatePrivilegeToken is implemented by AuthService.CreatePrivilegeToken.
func (a *ServerWithRoles) CreatePrivilegeToken(ctx context.Context, req *proto.CreatePrivilegeTokenRequest) (*types.UserTokenV3, error) {
	// Device trust: authorize device before issuing a privileged token without an MFA response.
	//
	// This is an exceptional case for that that results in a "privilege_exception" token, which can
	// used to register a user's first MFA device thorugh the WebUI. Since a register challenge can
	// be created on behalf of the user using this token (e.g. by the Proxy Service), we must enforce
	// the device trust requirement seen in [CreatePrivilegeToken] here instead.
	if mfaResp := req.GetExistingMFAResponse(); mfaResp.GetTOTP() == nil && mfaResp.GetWebauthn() == nil {
		if err := a.enforceGlobalModeTrustedDevice(ctx); err != nil {
			return nil, trace.Wrap(err, "device trust is required for users to create a privileged token without an MFA check")
		}
	}

	return a.authServer.CreatePrivilegeToken(ctx, req)
}

// CreateRegisterChallenge is implemented by AuthService.CreateRegisterChallenge.
func (a *ServerWithRoles) CreateRegisterChallenge(ctx context.Context, req *proto.CreateRegisterChallengeRequest) (*proto.MFARegisterChallenge, error) {
	if req.TokenID == "" {
		if !authz.IsLocalOrRemoteUser(a.context) {
			return nil, trace.BadParameter("only end users are allowed issue registration challenges without a privilege token")
		}

		// Device trust: authorize device before issuing a register challenge without an MFA response or privilege token.
		// This is an exceptional case for users registering their first MFA challenge through `tsh`.
		if mfaResp := req.GetExistingMFAResponse(); mfaResp.GetTOTP() == nil && mfaResp.GetWebauthn() == nil && mfaResp.GetBrowser() == nil {
			if err := a.enforceGlobalModeTrustedDevice(ctx); err != nil {
				return nil, trace.Wrap(err, "device trust is required for users to register their first MFA device")
			}
		}
	}

	// The following serve as means of authentication for this RPC:
	//   - privilege token (or equivalent)
	//   - authenticated user using non-Proxy identity
	return a.authServer.CreateRegisterChallenge(ctx, req)
}

// enforceGlobalModeTrustedDevice is used to enforce global device trust requirements
// for key endpoints.
func (a *ServerWithRoles) enforceGlobalModeTrustedDevice(ctx context.Context) error {
	readOnlyAuthPref, err := a.authServer.GetReadOnlyAuthPreference(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	err = dtauthz.VerifyTLSUser(ctx, readOnlyAuthPref.GetDeviceTrust(), a.context.Identity.GetIdentity())
	return trace.Wrap(err)
}

// GetAccountRecoveryCodes is implemented by AuthService.GetAccountRecoveryCodes.
func (a *ServerWithRoles) GetAccountRecoveryCodes(ctx context.Context, req *proto.GetAccountRecoveryCodesRequest) (*proto.RecoveryCodes, error) {
	// User in context can retrieve their own recovery codes.
	return a.authServer.GetAccountRecoveryCodes(ctx, req)
}

// GenerateCertAuthorityCRL generates an empty CRL for a CA.
//
// This CRL can be requested by:
//
//   - Windows desktop service when updating the certificate authority contents
//     on LDAP.
//   - Cluster administrator using "tctl auth crl --type=db_client" command locally
//     on the auth server to produce revocation list used to be configured on
//     external services such as Windows certificate store.
//   - Remote user using "tctl auth crl --type=db_client" command with a remote
//     proxy (e.g. Teleport Cloud), as long as they have permission to read
//     certificate authorities.
func (a *ServerWithRoles) GenerateCertAuthorityCRL(ctx context.Context, caType types.CertAuthType) ([]byte, error) {
	// Assume this is a user request, check if the user has permission to read CAs.
	err := a.authorizeAction(types.KindCertAuthority, types.VerbReadNoSecrets)
	if err != nil {
		// An error means the user doesn't have permission to read CAs, or this
		// is an admin on the auth server or the windows desktop service. We
		// expect to see an access denied error in any of those cases.
		if !trace.IsAccessDenied(err) {
			return nil, trace.Wrap(err)
		}

		// If this is an admin on the auth server (types.RoleAdmin) or the
		// windows desktop service (types.RoleWindowsDesktop), allow the
		// request. Otherwise, return the access denied error.
		if !a.hasBuiltinRole(types.RoleAdmin, types.RoleWindowsDesktop) {
			return nil, trace.AccessDenied("access denied")
		}
	}

	crl, err := a.authServer.GenerateCertAuthorityCRL(ctx, caType)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return crl, nil
}

// SubmitUsageEvent submits an external usage event.
func (a *ServerWithRoles) SubmitUsageEvent(ctx context.Context, req *proto.SubmitUsageEventRequest) error {
	if err := a.authorizeAction(types.KindUsageEvent, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}

	if err := a.authServer.SubmitUsageEvent(ctx, req); err != nil {
		return trace.Wrap(err)
	}

	return nil
}

// GetLicense returns the license used to start the auth server
func (a *ServerWithRoles) GetLicense(ctx context.Context) (string, error) {
	if err := a.authorizeAction(types.KindLicense, types.VerbRead); err != nil {
		return "", trace.Wrap(err)
	}
	return a.authServer.GetLicense(ctx)
}

// ListReleases return Teleport Enterprise releases
func (a *ServerWithRoles) ListReleases(ctx context.Context) ([]*types.Release, error) {
	// on Cloud, any user is allowed to list releases
	if !a.authServer.modules.Features().Cloud {
		if err := a.authorizeAction(types.KindDownload, types.VerbList); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	return a.authServer.releaseService.ListReleases(ctx)
}

func (a *ServerWithRoles) checkAccessToSAMLIdPServiceProvider(ctx context.Context, sp types.SAMLIdPServiceProvider) error {
	authPref, err := a.authServer.GetAuthPreference(ctx)
	if err != nil {
		return trace.Wrap(err)
	}
	return a.context.Checker.CheckAccessToSAMLIdP(
		sp,
		authPref,
		// TODO(sshah): remove MFAVerified once the Web UI supports
		// prompting for MFA during SAML service provider create/update
		// operations.
		services.AccessState{MFAVerified: true})
}

// samlAppLabelFriendlyMsg returns a user friendly RBAC message to be displayed
// in the Web UI or tctl when creating or updating a service provider resource.
// It is only processed for errors that may have occurred due to missing
// app_labels in role version 8.
func samlAppLabelFriendlyMsg(err error, action string, emptyLabel bool) string {
	if err == nil {
		return ""
	}
	if !strings.Contains(err.Error(), "app_labels") {
		return ""
	}

	const docs = "https://goteleport.com/docs/identity-governance/idps/saml-idp-rbac"
	// TODO(sshah): adjust error message once we land Teleport role version 9.
	if emptyLabel {
		return fmt.Sprintf(`%s this resource with an empty label requires a version 8 role permitting wildcard "app_labels". `+
			`Consider applying labels for granular access: %s `, action, docs)
	}
	return fmt.Sprintf(`You need a version 8 role with "app_labels" permitting label(s) configured for this resource. `+
		`Check the SAML IdP RBAC guide for more details: %s`, docs)
}

// ListSAMLIdPServiceProviders returns a paginated list of SAML IdP service provider resources.
func (a *ServerWithRoles) ListSAMLIdPServiceProviders(ctx context.Context, pageSize int, nextToken string) ([]types.SAMLIdPServiceProvider, string, error) {
	if err := a.authorizeAction(types.KindSAMLIdPServiceProvider, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}

	sps, nextKey, err := a.authServer.ListSAMLIdPServiceProviders(ctx, pageSize, nextToken)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}

	// Filter out service providers the caller doesn't have access to.
	var filtered []types.SAMLIdPServiceProvider
	for _, sp := range sps {
		err := a.checkAccessToSAMLIdPServiceProvider(ctx, sp)
		if err != nil && !trace.IsAccessDenied(err) {
			return nil, "", trace.Wrap(err)
		} else if err == nil {
			filtered = append(filtered, sp)
		}

	}
	return filtered, nextKey, nil
}

// GetSAMLIdPServiceProvider returns the specified SAML IdP service provider resources.
func (a *ServerWithRoles) GetSAMLIdPServiceProvider(ctx context.Context, name string) (types.SAMLIdPServiceProvider, error) {
	if err := a.authorizeAction(types.KindSAMLIdPServiceProvider, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	sp, err := a.authServer.GetSAMLIdPServiceProvider(ctx, name)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if err = a.checkAccessToSAMLIdPServiceProvider(ctx, sp); err != nil {
		return nil, trace.Wrap(err)
	}

	return sp, nil
}

// CreateSAMLIdPServiceProvider creates a new SAML IdP service provider resource.
func (a *ServerWithRoles) CreateSAMLIdPServiceProvider(ctx context.Context, sp types.SAMLIdPServiceProvider) (err error) {
	defer func() {
		code := events.SAMLIdPServiceProviderCreateCode
		if err != nil {
			code = events.SAMLIdPServiceProviderCreateFailureCode
		}

		if emitErr := a.authServer.emitter.EmitAuditEvent(a.authServer.closeCtx, &apievents.SAMLIdPServiceProviderCreate{
			Metadata: apievents.Metadata{
				Type: events.SAMLIdPServiceProviderCreateEvent,
				Code: code,
			},
			ResourceMetadata: apievents.ResourceMetadata{
				Name:      sp.GetName(),
				UpdatedBy: authz.ClientUsername(ctx),
			},
			SAMLIdPServiceProviderMetadata: apievents.SAMLIdPServiceProviderMetadata{
				ServiceProviderEntityID: sp.GetEntityID(),
				AttributeMapping:        typesAttrMapToEventAttrMap(sp.GetAttributeMapping()),
			},
		}); emitErr != nil {
			a.authServer.logger.WarnContext(ctx, "Failed to emit SAML IdP service provider created event", "error", emitErr)
		}
	}()

	if err = a.authorizeAction(types.KindSAMLIdPServiceProvider, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err = a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	if err = a.checkAccessToSAMLIdPServiceProvider(ctx, sp); err != nil {
		return trace.WrapWithMessage(err, samlAppLabelFriendlyMsg(err, "Creating", len(sp.GetAllLabels()) == 0))
	}

	if err := services.ValidateSAMLIdPACSURLAndRelayStateInputs(sp); err != nil {
		return trace.Wrap(err)
	}

	if sp.GetEntityDescriptor() != "" {
		if err := services.ValidateAndFilterEntityDescriptor(sp, services.SAMLACSInputStrictFilter); err != nil {
			return trace.Wrap(err)
		}
	}

	if err := services.ValidateAttributeMapping(sp.GetAttributeMapping()); err != nil {
		return trace.Wrap(err)
	}

	err = a.authServer.CreateSAMLIdPServiceProvider(ctx, sp)
	return trace.Wrap(err)
}

// UpdateSAMLIdPServiceProvider updates an existing SAML IdP service provider resource.
func (a *ServerWithRoles) UpdateSAMLIdPServiceProvider(ctx context.Context, sp types.SAMLIdPServiceProvider) (err error) {
	defer func() {
		code := events.SAMLIdPServiceProviderUpdateCode
		if err != nil {
			code = events.SAMLIdPServiceProviderUpdateFailureCode
		}

		if emitErr := a.authServer.emitter.EmitAuditEvent(a.authServer.closeCtx, &apievents.SAMLIdPServiceProviderUpdate{
			Metadata: apievents.Metadata{
				Type: events.SAMLIdPServiceProviderUpdateEvent,
				Code: code,
			},
			ResourceMetadata: apievents.ResourceMetadata{
				Name:      sp.GetName(),
				UpdatedBy: authz.ClientUsername(ctx),
			},
			SAMLIdPServiceProviderMetadata: apievents.SAMLIdPServiceProviderMetadata{
				ServiceProviderEntityID: sp.GetEntityID(),
				AttributeMapping:        typesAttrMapToEventAttrMap(sp.GetAttributeMapping()),
			},
		}); emitErr != nil {
			a.authServer.logger.WarnContext(ctx, "Failed to emit SAML IdP service provider updated event", "error", emitErr)
		}
	}()

	if err := a.authorizeAction(types.KindSAMLIdPServiceProvider, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	// Support reused MFA for bulk tctl create requests.
	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	existingSP, err := a.authServer.GetSAMLIdPServiceProvider(ctx, sp.GetName())
	if err != nil {
		return trace.Wrap(err)
	}
	if err = a.checkAccessToSAMLIdPServiceProvider(ctx, existingSP); err != nil {
		return trace.WrapWithMessage(err, samlAppLabelFriendlyMsg(err, "Updating", len(sp.GetAllLabels()) == 0))
	}
	if err = a.checkAccessToSAMLIdPServiceProvider(ctx, sp); err != nil {
		return trace.WrapWithMessage(err, samlAppLabelFriendlyMsg(err, "Updating", len(sp.GetAllLabels()) == 0))
	}

	if err := services.ValidateSAMLIdPACSURLAndRelayStateInputs(sp); err != nil {
		return trace.Wrap(err)
	}

	if err := services.ValidateAndFilterEntityDescriptor(sp, services.SAMLACSInputStrictFilter); err != nil {
		return trace.Wrap(err)
	}

	if err := services.ValidateAttributeMappingUpdate(sp.GetAttributeMapping(), existingSP.GetAttributeMapping()); err != nil {
		return trace.Wrap(err)
	}

	err = a.authServer.UpdateSAMLIdPServiceProvider(ctx, sp)
	return trace.Wrap(err)
}

func typesAttrMapToEventAttrMap(attributeMapping []*types.SAMLAttributeMapping) map[string]string {
	amap := make(map[string]string, len(attributeMapping))
	for _, attribute := range attributeMapping {
		amap[attribute.Name] = attribute.Value
	}
	return amap
}

// DeleteSAMLIdPServiceProvider removes the specified SAML IdP service provider resource.
func (a *ServerWithRoles) DeleteSAMLIdPServiceProvider(ctx context.Context, name string) (err error) {
	var entityID string
	defer func() {
		code := events.SAMLIdPServiceProviderDeleteCode
		if err != nil {
			code = events.SAMLIdPServiceProviderDeleteFailureCode
		}

		if emitErr := a.authServer.emitter.EmitAuditEvent(a.authServer.closeCtx, &apievents.SAMLIdPServiceProviderDelete{
			Metadata: apievents.Metadata{
				Type: events.SAMLIdPServiceProviderDeleteEvent,
				Code: code,
			},
			ResourceMetadata: apievents.ResourceMetadata{
				Name:      name,
				UpdatedBy: authz.ClientUsername(ctx),
			},
			SAMLIdPServiceProviderMetadata: apievents.SAMLIdPServiceProviderMetadata{
				ServiceProviderEntityID: entityID,
			},
		}); emitErr != nil {
			a.authServer.logger.WarnContext(ctx, "Failed to emit SAML IdP service provider deleted event", "error", emitErr)
		}
	}()

	if err := a.authorizeAction(types.KindSAMLIdPServiceProvider, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	// Get the service provider so we can emit its entity ID later.
	sp, err := a.authServer.GetSAMLIdPServiceProvider(ctx, name)
	if err != nil {
		return trace.Wrap(err)
	}

	if err = a.checkAccessToSAMLIdPServiceProvider(ctx, sp); err != nil {
		return trace.Wrap(err)
	}

	name = sp.GetName()
	entityID = sp.GetEntityID()

	// Delete the actual service provider.
	err = a.authServer.DeleteSAMLIdPServiceProvider(ctx, name)
	return trace.Wrap(err)
}

// DeleteAllSAMLIdPServiceProviders removes all SAML IdP service providers.
// Returns without deleting any resource if user role denies access to any one of the listed resource.
func (a *ServerWithRoles) DeleteAllSAMLIdPServiceProviders(ctx context.Context) (err error) {
	defer func() {
		code := events.SAMLIdPServiceProviderDeleteAllCode
		if err != nil {
			code = events.SAMLIdPServiceProviderDeleteAllFailureCode
		}

		if emitErr := a.authServer.emitter.EmitAuditEvent(a.authServer.closeCtx, &apievents.SAMLIdPServiceProviderDeleteAll{
			Metadata: apievents.Metadata{
				Type: events.SAMLIdPServiceProviderDeleteAllEvent,
				Code: code,
			},
			ResourceMetadata: apievents.ResourceMetadata{
				UpdatedBy: authz.ClientUsername(ctx),
			},
		}); emitErr != nil {
			a.authServer.logger.WarnContext(ctx, "Failed to emit SAML IdP service provider deleted all event", "error", emitErr)
		}
	}()

	if err := a.authorizeAction(types.KindSAMLIdPServiceProvider, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminAction(); err != nil {
		return trace.Wrap(err)
	}

	var startKey string
	for {
		sps, nextKey, err := a.authServer.ListSAMLIdPServiceProviders(ctx, apidefaults.DefaultChunkSize, startKey)
		if err != nil {
			return trace.Wrap(err)
		}
		for _, sp := range sps {
			if err := a.checkAccessToSAMLIdPServiceProvider(ctx, sp); err != nil {
				return trace.Wrap(err)
			}
		}
		if nextKey == "" {
			break
		}
		startKey = nextKey
	}

	err = a.authServer.DeleteAllSAMLIdPServiceProviders(ctx)
	return trace.Wrap(err)
}

func (a *ServerWithRoles) checkAccessToUserGroup(userGroup types.UserGroup) error {
	return a.context.Checker.CheckAccess(
		userGroup,
		// MFA is not required for operations on user group resources.
		services.AccessState{MFAVerified: true})
}

// ListUserGroups returns a paginated list of user group resources.
func (a *ServerWithRoles) ListUserGroups(ctx context.Context, pageSize int, nextToken string) ([]types.UserGroup, string, error) {
	if err := a.authorizeAction(types.KindUserGroup, types.VerbList); err != nil {
		return nil, "", trace.Wrap(err)
	}

	// We have to set a default here.
	if pageSize == 0 {
		pageSize = local.GroupMaxPageSize
	}

	// Because access to user groups is determined by label, we'll need to calculate the entire list of
	// user groups and then check access to those user groups.
	var filteredUserGroups []types.UserGroup

	// Use the default page size since we're assembling our pages manually here.
	userGroups, nextToken, err := a.authServer.ListUserGroups(ctx, 0, nextToken)
	for {
		if err != nil {
			return nil, "", trace.Wrap(err)
		}

		for _, userGroup := range userGroups {
			err := a.checkAccessToUserGroup(userGroup)
			if err != nil && !trace.IsAccessDenied(err) {
				return nil, "", trace.Wrap(err)
			} else if err == nil {
				filteredUserGroups = append(filteredUserGroups, userGroup)
			}
		}

		if nextToken == "" {
			break
		}

		userGroups, nextToken, err = a.authServer.ListUserGroups(ctx, 0, nextToken)
	}

	numUserGroups := len(filteredUserGroups)
	if numUserGroups <= pageSize {
		return filteredUserGroups, "", nil
	}

	return filteredUserGroups[:pageSize], filteredUserGroups[pageSize].GetName(), nil
}

// GetUserGroup returns the specified user group resources.
func (a *ServerWithRoles) GetUserGroup(ctx context.Context, name string) (types.UserGroup, error) {
	if err := a.authorizeAction(types.KindUserGroup, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	userGroup, err := a.authServer.GetUserGroup(ctx, name)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if err := a.checkAccessToUserGroup(userGroup); err != nil {
		return nil, trace.Wrap(err)
	}

	return userGroup, nil
}

// CreateUserGroup creates a new user group resource.
func (a *ServerWithRoles) CreateUserGroup(ctx context.Context, userGroup types.UserGroup) error {
	if err := a.authorizeAction(types.KindUserGroup, types.VerbCreate); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	if err := a.checkAccessToUserGroup(userGroup); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.CreateUserGroup(ctx, userGroup)
}

// UpdateUserGroup updates an existing user group resource.
func (a *ServerWithRoles) UpdateUserGroup(ctx context.Context, userGroup types.UserGroup) error {
	if err := a.authorizeAction(types.KindUserGroup, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	previousUserGroup, err := a.authServer.GetUserGroup(ctx, userGroup.GetName())
	if err != nil {
		return trace.Wrap(err)
	}

	if err := a.checkAccessToUserGroup(previousUserGroup); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.UpdateUserGroup(ctx, userGroup)
}

// DeleteUserGroup removes the specified user group resource.
func (a *ServerWithRoles) DeleteUserGroup(ctx context.Context, name string) error {
	if err := a.authorizeAction(types.KindUserGroup, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	previousUserGroup, err := a.authServer.GetUserGroup(ctx, name)
	if err != nil {
		return trace.Wrap(err)
	}

	if err := a.checkAccessToUserGroup(previousUserGroup); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteUserGroup(ctx, name)
}

// DeleteAllUserGroups removes all user groups.
func (a *ServerWithRoles) DeleteAllUserGroups(ctx context.Context) error {
	if err := a.authorizeAction(types.KindUserGroup, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}

	if err := a.context.AuthorizeAdminActionAllowReusedMFA(); err != nil {
		return trace.Wrap(err)
	}

	return a.authServer.DeleteAllUserGroups(ctx)
}

// GetHeadlessAuthentication gets a headless authentication from the backend.
func (a *ServerWithRoles) GetHeadlessAuthentication(ctx context.Context, name string) (*types.HeadlessAuthentication, error) {
	if !authz.IsLocalUser(a.context) {
		return nil, trace.AccessDenied("non-local user roles cannot get headless authentication resources")
	}
	username := a.context.User.GetName()

	headlessAuthn, err := a.authServer.GetHeadlessAuthentication(ctx, username, name)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return headlessAuthn, nil
}

// GetHeadlessAuthenticationFromWatcher gets a headless authentication from the headless
// authentication watcher.
func (a *ServerWithRoles) GetHeadlessAuthenticationFromWatcher(ctx context.Context, name string) (*types.HeadlessAuthentication, error) {
	if !authz.IsLocalUser(a.context) {
		return nil, trace.AccessDenied("non-local user roles cannot get headless authentication resources")
	}
	username := a.context.User.GetName()

	headlessAuthn, err := a.authServer.GetHeadlessAuthenticationFromWatcher(ctx, username, name)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return headlessAuthn, nil
}

// UpsertHeadlessAuthenticationStub creates a headless authentication stub for the user
// that will expire after the standard callback timeout. Headless login processes will
// look for this stub before inserting the headless authentication resource into the
// backend as a form of indirect authorization.
func (a *ServerWithRoles) UpsertHeadlessAuthenticationStub(ctx context.Context) error {
	if !authz.IsLocalUser(a.context) {
		return trace.AccessDenied("non-local user roles cannot create headless authentication stubs")
	}
	username := a.context.User.GetName()

	err := a.authServer.UpsertHeadlessAuthenticationStub(ctx, username)
	return trace.Wrap(err)
}

// UpdateHeadlessAuthenticationState updates a headless authentication state.
func (a *ServerWithRoles) UpdateHeadlessAuthenticationState(ctx context.Context, name string, state types.HeadlessAuthenticationState, mfaResp *proto.MFAAuthenticateResponse) error {
	if !authz.IsLocalUser(a.context) {
		return trace.AccessDenied("non-local user roles cannot approve or deny headless authentication resources")
	}
	username := a.context.User.GetName()

	headlessAuthn, err := a.authServer.GetHeadlessAuthentication(ctx, username, name)
	if err != nil {
		return trace.Wrap(err)
	}

	if !headlessAuthn.State.IsPending() {
		return trace.AccessDenied("cannot update a headless authentication state from a non-pending state")
	}

	// Shallow copy headless authn for compare and swap below.
	replaceHeadlessAuthn := *headlessAuthn
	replaceHeadlessAuthn.State = state

	eventCode := ""
	switch state {
	case types.HeadlessAuthenticationState_HEADLESS_AUTHENTICATION_STATE_APPROVED:
		// The user must authenticate with MFA to change the state to approved.
		if mfaResp == nil {
			err = trace.BadParameter("expected MFA auth challenge response")
			emitHeadlessLoginEvent(ctx, events.UserHeadlessLoginApprovedFailureCode, a.authServer.emitter, headlessAuthn, err)
			return err
		}

		// Only WebAuthn and SSO are supported in headless login flow for superior phishing prevention.
		switch mfaResp.Response.(type) {
		case *proto.MFAAuthenticateResponse_Webauthn, *proto.MFAAuthenticateResponse_SSO:
		default:
			err = trace.BadParameter("MFA response of type %T is not supported for headless authentication", mfaResp.Response)
			emitHeadlessLoginEvent(ctx, events.UserHeadlessLoginApprovedFailureCode, a.authServer.emitter, headlessAuthn, err)
			return err
		}

		requiredExt := &mfav1.ChallengeExtensions{Scope: mfav1.ChallengeScope_CHALLENGE_SCOPE_HEADLESS_LOGIN}
		mfaData, err := a.authServer.ValidateMFAAuthResponse(ctx, mfaResp, headlessAuthn.User, requiredExt)
		if err != nil {
			emitHeadlessLoginEvent(ctx, events.UserHeadlessLoginApprovedFailureCode, a.authServer.emitter, headlessAuthn, err)
			return trace.Wrap(err)
		}

		replaceHeadlessAuthn.MfaDevice = mfaData.Device
		eventCode = events.UserHeadlessLoginApprovedCode
	case types.HeadlessAuthenticationState_HEADLESS_AUTHENTICATION_STATE_DENIED:
		eventCode = events.UserHeadlessLoginRejectedCode
		// continue to compare and swap without MFA.
	default:
		return trace.AccessDenied("cannot update a headless authentication state to %v", state.String())
	}

	_, err = a.authServer.CompareAndSwapHeadlessAuthentication(ctx, headlessAuthn, &replaceHeadlessAuthn)
	if err != nil && eventCode == events.UserHeadlessLoginApprovedCode {
		eventCode = events.UserHeadlessLoginApprovedFailureCode
	}
	emitHeadlessLoginEvent(ctx, eventCode, a.authServer.emitter, headlessAuthn, err)
	return trace.Wrap(err)
}

// MaintainHeadlessAuthenticationStub maintains a headless authentication stub for the user.
// Headless login processes will look for this stub before inserting the headless authentication
// resource into the backend as a form of indirect authorization.
func (a *ServerWithRoles) MaintainHeadlessAuthenticationStub(ctx context.Context) error {
	if !authz.IsLocalUser(a.context) {
		return trace.AccessDenied("non-local user roles cannot create headless authentication stubs")
	}
	username := a.context.User.GetName()

	// Create a stub and re-create it each time it expires.
	// Authorization is handled by UpsertHeadlessAuthenticationStub.
	if err := a.authServer.UpsertHeadlessAuthenticationStub(ctx, username); err != nil {
		return trace.Wrap(err)
	}

	ticker := time.NewTicker(defaults.HeadlessLoginTimeout)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if err := a.authServer.UpsertHeadlessAuthenticationStub(ctx, username); err != nil {
				return trace.Wrap(err)
			}
		case <-ctx.Done():
			return nil
		}
	}
}

// WatchPendingHeadlessAuthentications creates a watcher for pending headless authentication for the current user.
func (a *ServerWithRoles) WatchPendingHeadlessAuthentications(ctx context.Context) (types.Watcher, error) {
	if !authz.IsLocalUser(a.context) {
		return nil, trace.AccessDenied("non-local user roles cannot watch headless authentications")
	}
	username := a.context.User.GetName()

	// Authorization is handled by NewWatcher.
	filter := types.HeadlessAuthenticationFilter{
		Username: username,
		State:    types.HeadlessAuthenticationState_HEADLESS_AUTHENTICATION_STATE_PENDING,
	}

	return a.ScopedServerWithRoles().NewWatcher(ctx, types.Watch{
		Name: username,
		Kinds: []types.WatchKind{{
			Kind:   types.KindHeadlessAuthentication,
			Filter: filter.IntoMap(),
		}},
	})
}

// ExportUpgradeWindows is used to load derived upgrade window values for agents that
// need to export schedules to external upgraders.
func (a *ServerWithRoles) ExportUpgradeWindows(ctx context.Context, req proto.ExportUpgradeWindowsRequest) (proto.ExportUpgradeWindowsResponse, error) {
	// Ensure that caller is a teleport server
	role, ok := a.context.Identity.(authz.BuiltinRole)
	if !ok || !role.IsServer() {
		return proto.ExportUpgradeWindowsResponse{}, trace.AccessDenied("agent maintenance schedule is only accessible to teleport built-in servers")
	}

	return a.authServer.ExportUpgradeWindows(ctx, req)
}

// GetClusterMaintenanceConfig gets the current maintenance config singleton.
func (a *ServerWithRoles) GetClusterMaintenanceConfig(ctx context.Context) (types.ClusterMaintenanceConfig, error) {
	if err := a.authorizeAction(types.KindClusterMaintenanceConfig, types.VerbRead); err != nil {
		return nil, trace.Wrap(err)
	}

	return a.authServer.GetClusterMaintenanceConfig(ctx)
}

// UpdateClusterMaintenanceConfig updates the current maintenance config singleton.
func (a *ServerWithRoles) UpdateClusterMaintenanceConfig(ctx context.Context, cmc types.ClusterMaintenanceConfig) error {
	if err := a.authorizeAction(types.KindClusterMaintenanceConfig, types.VerbCreate, types.VerbUpdate); err != nil {
		return trace.Wrap(err)
	}

	if a.authServer.modules.Features().Cloud {
		// maintenance configuration in cloud is derived from values stored in
		// an external cloud-specific database.
		return trace.NotImplemented("cloud clusters do not support custom cluster maintenance resources")
	}

	return a.authServer.UpdateClusterMaintenanceConfig(ctx, cmc)
}

func (a *ServerWithRoles) DeleteClusterMaintenanceConfig(ctx context.Context) error {
	if err := a.authorizeAction(types.KindClusterMaintenanceConfig, types.VerbDelete); err != nil {
		return trace.Wrap(err)
	}
	if a.authServer.modules.Features().Cloud {
		// maintenance configuration in cloud is derived from values stored in
		// an external cloud-specific database.
		return trace.NotImplemented("cloud clusters do not support custom cluster maintenance resources")
	}

	return a.authServer.DeleteClusterMaintenanceConfig(ctx)
}

func emitHeadlessLoginEvent(ctx context.Context, code string, emitter apievents.Emitter, headlessAuthn *types.HeadlessAuthentication, err error) {
	clientAddr := ""
	if code == events.UserHeadlessLoginRequestedCode {
		clientAddr = headlessAuthn.ClientIpAddress
	} else if c, err := authz.ClientSrcAddrFromContext(ctx); err == nil {
		clientAddr = c.String()
	}

	message := ""
	if code != events.UserHeadlessLoginRequestedCode {
		// For events.UserHeadlessLoginRequestedCode remote.addr will be the IP of requester.
		// For other events that IP will be different because user will be approving the request from another machine,
		// so we mentioned requester IP in the message.
		message = fmt.Sprintf("Headless login was requested from the address %s", headlessAuthn.ClientIpAddress)
	}
	errorMessage := ""
	if err != nil {
		errorMessage = trace.Unwrap(err).Error()
	}
	event := apievents.UserLogin{
		Metadata: apievents.Metadata{
			Type: events.UserLoginEvent,
			Code: code,
		},
		Method: events.LoginMethodHeadless,
		UserMetadata: apievents.UserMetadata{
			User: headlessAuthn.User,
		},
		ConnectionMetadata: apievents.ConnectionMetadata{
			RemoteAddr: clientAddr,
		},
		Status: apievents.Status{
			Success:     code == events.UserHeadlessLoginApprovedCode,
			UserMessage: message,
			Error:       errorMessage,
		},
	}

	if emitErr := emitter.EmitAuditEvent(ctx, &event); emitErr != nil {
		logger.WarnContext(ctx, "Failed to emit headless login event", "event_code", code, "error", emitErr)
	}
}

func emitSSOLoginFailureEvent(ctx context.Context, emitter apievents.Emitter, method string, err error, testFlow bool) {
	code := events.UserSSOLoginFailureCode
	if testFlow {
		code = events.UserSSOTestFlowLoginFailureCode
	}

	emitErr := emitter.EmitAuditEvent(ctx, &apievents.UserLogin{
		Metadata: apievents.Metadata{
			Type: events.UserLoginEvent,
			Code: code,
		},
		Method: method,
		Status: apievents.Status{
			Success:     false,
			Error:       trace.Unwrap(err).Error(),
			UserMessage: err.Error(),
		},
	})

	if emitErr != nil {
		logger.WarnContext(ctx, "Failed to emit sso login event",
			"sso_method", method,
			"event_code", code,
			"error", emitErr,
		)
	}
}

// checkOktaLockTarget prevents the okta service from locking users that are not
// controlled by the Okta service.
func checkOktaLockTarget(ctx context.Context, authzCtx *authz.Context, users services.UserGetter, lock types.Lock) error {
	const errorMsg = "Okta service may only lock okta user"

	if !authz.HasBuiltinRole(*authzCtx, string(types.RoleOkta)) {
		return nil
	}

	target := lock.Target()
	switch {
	case target != (types.LockTarget{User: target.User}):
		return trace.BadParameter("%s", errorMsg)

	case target.User == "":
		return trace.BadParameter("%s", errorMsg)
	}

	targetUser, err := users.GetUser(ctx, target.User, false /* withSecrets */)
	if err != nil {
		if trace.IsNotFound(err) {
			return trace.AccessDenied("%s", errorMsg)
		}
		return trace.Wrap(err)
	}

	if targetUser.Origin() != types.OriginOkta {
		return trace.AccessDenied("%s", errorMsg)
	}

	return nil
}

// checkOktaLockAccess gates access to update operations on lock records based
// on the origin label on the supplied user record.
func checkOktaLockAccess(ctx context.Context, authzCtx *authz.Context, locks services.LockGetter, existingLockName string, verb string) error {
	existingLock, err := locks.GetLock(ctx, existingLockName)
	if err != nil && !trace.IsNotFound(err) {
		return trace.Wrap(err)
	}

	return okta.CheckAccess(authzCtx, existingLock, verb)
}

// getLocalServerID returns the builtin server ID associated with the identity.
// If the identity is not a builtin server role, and empty string and false are returned.
func getLocalServerID(identityGetter authz.IdentityGetter) (serverID string, isBuiltinServer bool) {
	switch role := identityGetter.(type) {
	case authz.BuiltinRole:
		return role.GetServerID(), role.IsServer()
	case authz.ScopedBuiltinRole:
		return role.GetServerID(), role.IsServer()
	}

	return "", false
}

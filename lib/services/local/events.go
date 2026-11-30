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

package local

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/gravitational/trace"
	"github.com/jonboulle/clockwork"

	"github.com/gravitational/teleport"
	apidefaults "github.com/gravitational/teleport/api/defaults"
	accessgraphsecretsv1pb "github.com/gravitational/teleport/api/gen/proto/go/teleport/accessgraph/v1"
	"github.com/gravitational/teleport/api/gen/proto/go/teleport/autoupdate/v1"
	dbobjectv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/dbobject/v1"
	headerv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/header/v1"
	kubewaitingcontainerpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/kubewaitingcontainer/v1"
	machineidv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/machineid/v1"
	notificationsv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/notifications/v1"
	provisioningv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/provisioning/v1"
	scopedaccessv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/scopes/access/v1"
	userprovisioningpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/userprovisioning/v2"
	apiscopes "github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/api/types/accesslist"
	"github.com/gravitational/teleport/api/types/header"
	"github.com/gravitational/teleport/api/types/kubewaitingcontainer"
	"github.com/gravitational/teleport/lib/backend"
	"github.com/gravitational/teleport/lib/defaults"
	"github.com/gravitational/teleport/lib/devicetrust"
	"github.com/gravitational/teleport/lib/scopes"
	scopedaccess "github.com/gravitational/teleport/lib/scopes/access"
	"github.com/gravitational/teleport/lib/services"
	"github.com/gravitational/teleport/lib/services/local/generic"
)

// EventsService implements service to watch for events
type EventsService struct {
	logger  *slog.Logger
	backend backend.Backend
}

// NewEventsService returns new events service instance
func NewEventsService(b backend.Backend) *EventsService {
	return &EventsService{
		logger:  slog.With(teleport.ComponentKey, "Events"),
		backend: b,
	}
}

// NewWatcher returns a new event watcher
func (e *EventsService) NewWatcher(ctx context.Context, watch types.Watch) (types.Watcher, error) {
	if len(watch.Kinds) == 0 {
		return nil, trace.BadParameter("global watches are not supported yet")
	}
	if err := types.ValidateWatch(watch); err != nil {
		return nil, trace.Wrap(err)
	}

	validKinds := make([]types.WatchKind, 0, len(watch.Kinds))
	var parsers []resourceParser
	var prefixes []backend.Key
	for _, kind := range watch.Kinds {
		if kind.Name != "" && kind.Kind != types.KindNamespace {
			if watch.AllowPartialSuccess {
				continue
			}
			return nil, trace.BadParameter("watch with Name is only supported for Namespace resource")
		}
		var parser resourceParser
		switch kind.Kind {
		case types.KindCertAuthority:
			parser = newCertAuthorityParser(kind.LoadSecrets, kind.Filter)
		case types.KindToken:
			parser = newProvisionTokenParser()
		case types.KindStaticTokens:
			parser = newStaticTokensParser()
		case types.KindStaticScopedTokens:
			parser = newStaticScopedTokenParser(kind.LoadSecrets)
		case types.KindClusterAuditConfig:
			parser = newClusterAuditConfigParser()
		case types.KindClusterNetworkingConfig:
			parser = newClusterNetworkingConfigParser()
		case types.KindClusterAuthPreference:
			parser = newAuthPreferenceParser()
		case types.KindSessionRecordingConfig:
			parser = newSessionRecordingConfigParser()
		case types.KindUIConfig:
			parser = newUIConfigParser()
		case types.KindClusterName:
			parser = newClusterNameParser()
		case types.KindAutoUpdateConfig:
			parser = newAutoUpdateConfigParser()
		case types.KindAutoUpdateVersion:
			parser = newAutoUpdateVersionParser()
		case types.KindAutoUpdateAgentRollout:
			parser = newAutoUpdateAgentRolloutParser()
		case types.KindAutoUpdateAgentReport:
			parser = newAutoUpdateAgentReportParser()
		case types.KindAutoUpdateBotInstanceReport:
			parser = newAutoUpdateBotInstanceReportParser()
		case types.KindNamespace:
			parser = newNamespaceParser(kind.Name)
		case types.KindRole:
			parser = newRoleParser()
		case scopedaccess.KindScopedRole:
			parser = newScopedRoleParser()
		case scopedaccess.KindScopedRoleAssignment:
			parser = newScopedRoleAssignmentParser()
		case types.KindUser:
			parser = newUserParser()
		case types.KindNode:
			parser = newNodeParser()
		case types.KindProxy:
			parser = newProxyParser()
		case types.KindAuthServer:
			parser = newAuthServerParser()
		case types.KindTunnelConnection:
			parser = newTunnelConnectionParser()
		case types.KindReverseTunnel:
			parser = newReverseTunnelParser()
		case types.KindAccessRequest:
			p, err := newAccessRequestParser(kind.Filter)
			if err != nil {
				if watch.AllowPartialSuccess {
					continue
				}
				return nil, trace.Wrap(err)
			}
			parser = p
		case types.KindAppServer:
			parser = newAppServerV3Parser()
		case types.KindBeam:
			parser = newBeamParser()
		case types.KindPhase:
			parser = newPhaseParser()
		case types.KindBeamsConfig:
			parser = newBeamsConfigParser()
		case types.KindWebSession:
			switch kind.SubKind {
			case types.KindSnowflakeSession:
				parser = newSnowflakeSessionParser(kind.LoadSecrets)
			case types.KindAppSession:
				parser = newAppSessionParser(kind.LoadSecrets)
			case types.KindWebSession:
				parser = newWebSessionParser(kind.LoadSecrets)
			default:
				if watch.AllowPartialSuccess {
					continue
				}
				return nil, trace.BadParameter("watcher on object subkind %q is not supported", kind.SubKind)
			}
		case types.KindWebToken:
			parser = newWebTokenParser()
		case types.KindRemoteCluster:
			parser = newRemoteClusterParser()
		case types.KindKubeServer:
			parser = newKubeServerParser()
		case types.KindDatabaseServer:
			parser = newDatabaseServerParser()
		case types.KindDatabaseService:
			parser = newDatabaseServiceParser()
		case types.KindDatabase:
			parser = newDatabaseParser()
		case types.KindDatabaseObject:
			parser = newDatabaseObjectParser()
		case types.KindApp:
			parser = newAppParser()
		case types.KindLock:
			parser = newLockParser()
		case types.KindNetworkRestrictions:
			parser = newNetworkRestrictionsParser()
		case types.KindWindowsDesktopService:
			parser = newWindowsDesktopServicesParser()
		case types.KindWindowsDesktop:
			parser = newWindowsDesktopsParser()
		case types.KindDynamicWindowsDesktop:
			parser = newDynamicWindowsDesktopsParser()
		case types.KindLinuxDesktop:
			parser = newLinuxDesktopsParser()
		case types.KindInstaller:
			parser = newInstallerParser()
		case types.KindKubernetesCluster:
			parser = newKubeClusterParser(kind.LoadSecrets)
		case types.KindCrownJewel:
			parser = newCrownJewelParser()
		case types.KindPlugin:
			parser = newPluginParser(kind.LoadSecrets)
		case types.KindSAMLConnector:
			parser = newSAMLConnectorParser(kind.LoadSecrets)
		case types.KindSAMLIdPServiceProvider:
			parser = newSAMLIDPServiceProviderParser()
		case types.KindUserGroup:
			parser = newUserGroupParser()
		case types.KindOktaImportRule:
			parser = newOktaImportRuleParser()
		case types.KindOktaAssignment:
			parser = newOktaAssignmentParser()
		case types.KindIntegration:
			parser = newIntegrationParser()
		case types.KindUserTask:
			parser = newUserTaskParser()
		case types.KindDiscoveryConfig:
			parser = newDiscoveryConfigParser()
		case types.KindHeadlessAuthentication:
			p, err := newHeadlessAuthenticationParser(kind.Filter)
			if err != nil {
				if watch.AllowPartialSuccess {
					continue
				}
				return nil, trace.Wrap(err)
			}
			parser = p
		case types.KindAccessList:
			parser = newAccessListParser()
		case types.KindAccessListMember:
			parser = newAccessListMemberParser()
		case types.KindAccessListReview:
			parser = newAccessListReviewParser()
		case types.KindAuditQuery:
			parser = newAuditQueryParser()
		case types.KindSecurityReport:
			parser = newSecurityReportParser()
		case types.KindSecurityReportState:
			parser = newSecurityReportStateParser()
		case types.KindUserLoginState:
			parser = newUserLoginStateParser()
		case types.KindKubeWaitingContainer:
			parser = newKubeWaitingContainerParser()
		case types.KindNotification:
			parser = newUserNotificationParser()
		case types.KindGlobalNotification:
			parser = newGlobalNotificationParser()
		case types.KindAccessMonitoringRule:
			parser = newAccessMonitoringRuleParser()
		case types.KindBotInstance:
			parser = newBotInstanceParser()
		case types.KindInstance:
			parser = newInstanceParser()
		case types.KindDevice:
			parser = newDeviceParser()
		case types.KindAccessGraphSecretPrivateKey:
			parser = newAccessGraphSecretPrivateKeyParser()
		case types.KindAccessGraphSecretAuthorizedKey:
			parser = newAccessGraphSecretAuthorizedKeyParser()
		case types.KindAccessGraphSettings:
			parser = newAccessGraphSettingsParser()
		case types.KindSPIFFEFederation:
			parser = newSPIFFEFederationParser()
		case types.KindStaticHostUser:
			parser = newStaticHostUserParser()
		case types.KindProvisioningPrincipalState:
			parser = newProvisioningStateParser()
		case types.KindIdentityCenterAccount:
			parser = newIdentityCenterAccountParser()
		case types.KindIdentityCenterPrincipalAssignment:
			parser = newIdentityCenterPrincipalAssignmentParser()
		case types.KindIdentityCenterAccountAssignment:
			parser = newIdentityCenterAccountAssignmentParser()
		case types.KindPluginStaticCredentials:
			parser = newPluginStaticCredentialsParser()
		case types.KindGitServer:
			parser = newGitServerParser()
		case types.KindWorkloadIdentity:
			parser = newWorkloadIdentityParser()
		case types.KindWorkloadIdentityX509Revocation:
			parser = newWorkloadIdentityX509RevocationParser()
		case types.KindHealthCheckConfig:
			parser = newHealthCheckConfigParser()
		case types.KindRecordingEncryption:
			parser = newRecordingEncryptionParser()
		case types.KindRotatedKey:
			parser = newRotatedKeyParser()
		case types.KindRelayServer:
			parser = newRelayServerParser()
		case types.KindScopedToken:
			parser = newScopedTokenParser(kind.LoadSecrets)
		case types.KindInferenceModel:
			parser = newInferenceModelParser()
		case types.KindInferencePolicy:
			parser = newInferencePolicyParser()
		case types.KindInferenceSecret:
			parser = newInferenceSecretParser()
		case types.KindClassifier:
			parser = newClassifierParser()
		case types.KindRetrievalModel:
			parser = newRetrievalModelParser()
		case types.KindCertAuthorityOverride:
			parser = newCertAuthorityOverrideParser()
		case types.KindPendingCSRRequest:
			parser = newPendingCSRRequestParser()
		case types.KindValidatedMFAChallenge:
			parser = newValidatedMFAChallengeParser(kind.Filter)
		case types.KindLLMEndpointQuota:
			parser = newLLMEndpointQuotaParser()
		default:
			if watch.AllowPartialSuccess {
				continue
			}
			return nil, trace.BadParameter("watcher on object kind %q is not supported", kind.Kind)
		}
		prefixes = append(prefixes, parser.prefixes()...)

		// NOTE: we rely on parsers[<some-index>] being the parser associated with validKinds[<some-index>] and vise-versa.
		parsers = append(parsers, parser)
		validKinds = append(validKinds, kind)
	}

	if len(validKinds) == 0 {
		return nil, trace.BadParameter("none of the requested kinds can be watched")
	}

	origNumPrefixes := len(prefixes)
	redundantNumPrefixes := len(backend.RemoveRedundantPrefixes(prefixes))
	if origNumPrefixes != redundantNumPrefixes {
		// If you've hit this error, the prefixes in two or more of your parsers probably overlap, meaning
		// one prefix will also contain another as a subset. Look into using backend.ExactKey instead of
		// backend.NewKey in your parser.
		return nil, trace.BadParameter("redundant prefixes detected in events, which will result in event parsers not aligning with their intended prefix (this is a bug)")
	}

	w, err := e.backend.NewWatcher(ctx, backend.Watch{
		Name:            watch.Name,
		Prefixes:        prefixes,
		QueueSize:       watch.QueueSize,
		MetricComponent: watch.MetricComponent,
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return newWatcher(w, e.logger, parsers, validKinds), nil
}

func newWatcher(backendWatcher backend.Watcher, l *slog.Logger, parsers []resourceParser, kinds []types.WatchKind) *watcher {
	w := &watcher{
		backendWatcher: backendWatcher,
		logger:         l,
		parsers:        parsers,
		eventsC:        make(chan types.Event),
		kinds:          kinds,
	}
	go w.forwardEvents()
	return w
}

type watcher struct {
	logger         *slog.Logger
	parsers        []resourceParser
	backendWatcher backend.Watcher
	eventsC        chan types.Event
	kinds          []types.WatchKind
}

func (w *watcher) Error() error {
	return nil
}

func (w *watcher) parseEvent(e backend.Event) ([]types.Event, []error) {
	if e.Type == types.OpInit {
		return []types.Event{{Type: e.Type, Resource: types.NewWatchStatus(w.kinds)}}, nil
	}
	events := []types.Event{}
	errs := []error{}
	for i, p := range w.parsers {
		if p.match(e.Item.Key) {
			resource, err := p.parse(e)
			if err != nil {
				if eo := parseEventOverrideError(nil); errors.As(err, &eo) {
					for _, ev := range eo {
						if services.WatchKindMatchesScope(w.kinds[i], ev.Resource) {
							events = append(events, ev)
						}
					}
					continue
				}
				errs = append(errs, trace.Wrap(err))
				continue
			}
			// if resource is nil, then it was well-formed but is being filtered out.
			if resource == nil {
				continue
			}
			// apply the watch kind's scope filter. parsers[i] always correponds to kinds[i].
			if !services.WatchKindMatchesScope(w.kinds[i], resource) {
				continue
			}
			events = append(events, types.Event{Type: e.Type, Resource: resource})
		}
	}
	return events, errs
}

func (w *watcher) forwardEvents() {
	for {
		select {
		case <-w.backendWatcher.Done():
			return
		case event := <-w.backendWatcher.Events():
			converted, errs := w.parseEvent(event)
			for _, err := range errs {
				// not found errors are expected, for example
				// when namespace prefix is watched, it captures
				// node events as well, and there could be no
				// handler registered for nodes, only for namespaces
				if !trace.IsNotFound(err) {
					w.logger.WarnContext(context.Background(), "failed parsing event", "error", err)
				}
			}
			for _, c := range converted {
				select {
				case w.eventsC <- c:
				case <-w.backendWatcher.Done():
					return
				}
			}
		}
	}
}

// Events returns channel with events
func (w *watcher) Events() <-chan types.Event {
	return w.eventsC
}

// Done returns the channel signaling the closure
func (w *watcher) Done() <-chan struct{} {
	return w.backendWatcher.Done()
}

// Close closes the watcher and releases
// all associated resources
func (w *watcher) Close() error {
	return w.backendWatcher.Close()
}

// resourceParser is an interface
// for parsing resource from backend byte event stream
type resourceParser interface {
	// parse parses resource from the backend event; if the returned error is a
	// parseEventOverrideError then the returned resource is ignored and the
	// events in the parseEventOverrideError will be added to the generated
	// events instead. The watch kind's scope filter applies to those events.
	parse(event backend.Event) (types.Resource, error)
	// match returns true if event key matches
	match(key backend.Key) bool
	// prefixes returns prefixes to watch
	prefixes() []backend.Key
}

type parseEventOverrideError []types.Event

func (p parseEventOverrideError) Error() string { return "parseEventOverrideError" }

// baseParser is a partial implementation of resourceParser for the most common
// resource types (stored under a static prefix).
type baseParser struct {
	matchPrefixes []backend.Key
}

func newBaseParser(prefixes ...backend.Key) baseParser {
	return baseParser{matchPrefixes: prefixes}
}

func (p baseParser) prefixes() []backend.Key {
	return p.matchPrefixes
}

func (p baseParser) match(key backend.Key) bool {
	return slices.ContainsFunc(p.matchPrefixes, key.HasPrefix)
}

func newCertAuthorityParser(loadSecrets bool, filter map[string]string) *certAuthorityParser {
	var caFilter types.CertAuthorityFilter
	caFilter.FromMap(filter)
	return &certAuthorityParser{
		loadSecrets: loadSecrets,
		baseParser:  newBaseParser(backend.NewKey(authoritiesPrefix)),
		filter:      caFilter,
	}
}

type certAuthorityParser struct {
	baseParser
	loadSecrets bool
	filter      types.CertAuthorityFilter
}

func (p *certAuthorityParser) parse(event backend.Event) (types.Resource, error) {
	// This parser matches `/authorities/**`, which includes the inactive range
	// at /authorities/deactivated/<type>/<domain>. Deactivating a CA is implemented
	// as a put of the full CA value there, and - if not filtered out - it's captured
	// by the OpPut branch below.
	// Inactive CAs are not part of any consumer's view of the world, so drop
	// their events entirely rather than relying on the key's component count to
	// exclude them.
	components := event.Item.Key.Components()
	if len(components) > 1 && components[1] == deactivatedPrefix {
		return nil, nil
	}

	switch event.Type {
	case types.OpDelete:
		if len(components) != 3 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindCertAuthority,
			SubKind: components[1],
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      components[2],
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		ca, err := services.UnmarshalCertAuthority(event.Item.Value,
			services.WithExpires(event.Item.Expires), services.WithRevision(event.Item.Revision))
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if !p.filter.Match(ca) {
			return nil, nil
		}
		// never send private signing keys over event stream?
		// this might not be true
		setSigningKeys(ca, p.loadSecrets)
		return ca, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newProvisionTokenParser() *provisionTokenParser {
	return &provisionTokenParser{
		baseParser: newBaseParser(backend.NewKey(tokensPrefix)),
	}
}

type provisionTokenParser struct {
	baseParser
}

func (p *provisionTokenParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(tokensPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindToken,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil

	case types.OpPut:
		token, err := services.UnmarshalProvisionToken(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return token, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newStaticTokensParser() *staticTokensParser {
	return &staticTokensParser{
		baseParser: newBaseParser(backend.NewKey(clusterConfigPrefix, staticTokensPrefix)),
	}
}

type staticTokensParser struct {
	baseParser
}

func (p *staticTokensParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindStaticTokens,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      types.MetaNameStaticTokens,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		tokens, err := services.UnmarshalStaticTokens(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return tokens, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newClusterAuditConfigParser() *clusterAuditConfigParser {
	return &clusterAuditConfigParser{
		baseParser: newBaseParser(backend.NewKey(clusterConfigPrefix, auditPrefix)),
	}
}

type clusterAuditConfigParser struct {
	baseParser
}

func (p *clusterAuditConfigParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindClusterAuditConfig,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      types.MetaNameClusterAuditConfig,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		clusterAuditConfig, err := services.UnmarshalClusterAuditConfig(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return clusterAuditConfig, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newClusterNetworkingConfigParser() *clusterNetworkingConfigParser {
	return &clusterNetworkingConfigParser{
		baseParser: newBaseParser(backend.NewKey(clusterConfigPrefix, networkingPrefix)),
	}
}

type clusterNetworkingConfigParser struct {
	baseParser
}

func (p *clusterNetworkingConfigParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindClusterNetworkingConfig,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      types.MetaNameClusterNetworkingConfig,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		clusterNetworkingConfig, err := services.UnmarshalClusterNetworkingConfig(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return clusterNetworkingConfig, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAuthPreferenceParser() *authPreferenceParser {
	return &authPreferenceParser{
		baseParser: newBaseParser(backend.NewKey(authPrefix, preferencePrefix, generalPrefix)),
	}
}

type authPreferenceParser struct {
	baseParser
}

func (p *authPreferenceParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindClusterAuthPreference,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      types.MetaNameClusterAuthPreference,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		ap, err := services.UnmarshalAuthPreference(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return ap, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newUIConfigParser() *uiConfigParser {
	return &uiConfigParser{
		baseParser: newBaseParser(backend.NewKey(clusterConfigPrefix, uiPrefix)),
	}
}

type uiConfigParser struct {
	baseParser
}

func (p *uiConfigParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindUIConfig,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      types.MetaNameUIConfig,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		ap, err := services.UnmarshalUIConfig(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return ap, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newSessionRecordingConfigParser() *sessionRecordingConfigParser {
	return &sessionRecordingConfigParser{
		baseParser: newBaseParser(backend.NewKey(clusterConfigPrefix, sessionRecordingPrefix)),
	}
}

type sessionRecordingConfigParser struct {
	baseParser
}

func (p *sessionRecordingConfigParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindSessionRecordingConfig,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      types.MetaNameSessionRecordingConfig,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		ap, err := services.UnmarshalSessionRecordingConfig(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return ap, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newClusterNameParser() *clusterNameParser {
	return &clusterNameParser{
		baseParser: newBaseParser(backend.NewKey(clusterConfigPrefix, namePrefix)),
	}
}

type clusterNameParser struct {
	baseParser
}

func (p *clusterNameParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindClusterName,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      types.MetaNameClusterName,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		clusterName, err := services.UnmarshalClusterName(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return clusterName, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAutoUpdateConfigParser() *autoUpdateConfigParser {
	return &autoUpdateConfigParser{
		baseParser: newBaseParser(backend.NewKey(autoUpdateConfigPrefix)),
	}
}

type autoUpdateConfigParser struct {
	baseParser
}

func (p *autoUpdateConfigParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindAutoUpdateConfig,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      types.MetaNameAutoUpdateConfig,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		autoUpdateConfig, err := services.UnmarshalProtoResource[*autoupdate.AutoUpdateConfig](event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(autoUpdateConfig), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAutoUpdateVersionParser() *autoUpdateVersionParser {
	return &autoUpdateVersionParser{
		baseParser: newBaseParser(backend.NewKey(autoUpdateVersionPrefix)),
	}
}

type autoUpdateVersionParser struct {
	baseParser
}

func (p *autoUpdateVersionParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindAutoUpdateVersion,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      types.MetaNameAutoUpdateVersion,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		autoUpdateVersion, err := services.UnmarshalProtoResource[*autoupdate.AutoUpdateVersion](event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(autoUpdateVersion), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAutoUpdateAgentRolloutParser() *autoUpdateAgentRolloutParser {
	return &autoUpdateAgentRolloutParser{
		baseParser: newBaseParser(backend.NewKey(autoUpdateAgentRolloutPrefix)),
	}
}

type autoUpdateAgentRolloutParser struct {
	baseParser
}

func (p *autoUpdateAgentRolloutParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindAutoUpdateAgentRollout,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      types.MetaNameAutoUpdateAgentRollout,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		autoUpdateAgentRollout, err := services.UnmarshalProtoResource[*autoupdate.AutoUpdateAgentRollout](event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(autoUpdateAgentRollout), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAutoUpdateAgentReportParser() *autoUpdateAgentReportParser {
	return &autoUpdateAgentReportParser{
		baseParser: newBaseParser(backend.NewKey(autoUpdateAgentReportPrefix)),
	}
}

type autoUpdateAgentReportParser struct {
	baseParser
}

func (p *autoUpdateAgentReportParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(autoUpdateAgentReportPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		return &types.ResourceHeader{
			Kind:    types.KindAutoUpdateAgentReport,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		autoUpdateAgentReport, err := services.UnmarshalProtoResource[*autoupdate.AutoUpdateAgentReport](event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(autoUpdateAgentReport), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAutoUpdateBotInstanceReportParser() *autoUpdateBotInstanceReportParser {
	return &autoUpdateBotInstanceReportParser{
		baseParser: newBaseParser(backend.NewKey(autoUpdateBotInstanceReportPrefix)),
	}
}

type autoUpdateBotInstanceReportParser struct {
	baseParser
}

func (p *autoUpdateBotInstanceReportParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(autoUpdateBotInstanceReportPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		return &types.ResourceHeader{
			Kind:    types.KindAutoUpdateBotInstanceReport,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		autoUpdateBotInstanceReport, err := services.UnmarshalProtoResource[*autoupdate.AutoUpdateBotInstanceReport](event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(autoUpdateBotInstanceReport), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newNamespaceParser(name string) *namespaceParser {
	prefix := backend.NewKey(namespacesPrefix)
	if name != "" {
		prefix = backend.NewKey(namespacesPrefix, name, paramsPrefix)
	}
	return &namespaceParser{
		baseParser: newBaseParser(prefix),
	}
}

type namespaceParser struct {
	baseParser
}

func (p *namespaceParser) match(key backend.Key) bool {
	// namespaces are stored under key '/namespaces/<namespace-name>/params'
	// and this code matches similar pattern
	return p.baseParser.match(key) &&
		key.HasSuffix(backend.NewKey(paramsPrefix)) &&
		len(key.Components()) > 2
}

func (p *namespaceParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(namespacesPrefix)).TrimSuffix(backend.NewKey(paramsPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindNamespace,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		namespace, err := services.UnmarshalNamespace(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return namespace, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newRoleParser() *roleParser {
	return &roleParser{
		baseParser: newBaseParser(backend.NewKey(rolesPrefix)),
	}
}

type roleParser struct {
	baseParser
}

func (p *roleParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(rolesPrefix)).TrimSuffix(backend.NewKey(paramsPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindRole,
			Version: types.V8,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalRole(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if err := services.ValidateRole(resource); err != nil {
			slog.WarnContext(context.Background(), "Role has invalid expressions", "role", resource.GetName(), "error", err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

// scopedRoleFromKey returns a scoped role with only the scope and name
// that key encodes.
func scopedRoleFromKey(key backend.Key) (types.Resource, error) {
	components := key.TrimPrefix(scopedRoleWatchPrefix()).Components()
	if len(components) != 2 {
		return nil, trace.NotFound("malformed scoped role key %q", key.String())
	}
	scope, err := scopes.DecodeFromKey(components[0])
	if err != nil {
		return nil, trace.Wrap(err, "failed decoding scope from scoped role key %q", key.String())
	}
	// delete events must use full type instead of resource header in order to
	// propagate scope
	return types.Resource153ToLegacy(scopedaccessv1.ScopedRole_builder{
		Kind: scopedaccess.KindScopedRole,
		Metadata: headerv1.Metadata_builder{
			Name: components[1],
		}.Build(),
		Scope: scope,
	}.Build()), nil
}

func newScopedRoleParser() *scopedRoleParser {
	return &scopedRoleParser{
		baseParser: newBaseParser(scopedRoleWatchPrefix()),
	}
}

type scopedRoleParser struct {
	baseParser
}

func (p *scopedRoleParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return scopedRoleFromKey(event.Item.Key)
	case types.OpPut:
		role, err := scopedRoleFromItem(&event.Item)
		if err != nil {
			// The value at this key is not a valid role, so the put becomes a
			// delete of the role the key encodes. An earlier revision held in
			// a cache then grants nothing.
			deleted, keyErr := scopedRoleFromKey(event.Item.Key)
			if keyErr != nil {
				return nil, trace.Wrap(err)
			}
			slog.WarnContext(context.Background(), "Evicting scoped role that failed to parse", "key", event.Item.Key.String(), "error", err)
			return nil, parseEventOverrideError{{Type: types.OpDelete, Resource: deleted}}
		}
		return types.Resource153ToLegacy(role), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newScopedRoleAssignmentParser() *scopedRoleAssignmentParser {
	return &scopedRoleAssignmentParser{
		baseParser: newBaseParser(scopedRoleAssignmentWatchPrefix()),
	}
}

type scopedRoleAssignmentParser struct {
	baseParser
}

func (p *scopedRoleAssignmentParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		// delete events must use full type instead of resource header in order to propagate scope
		components := event.Item.Key.TrimPrefix(scopedRoleAssignmentWatchPrefix()).Components()
		if len(components) != 3 {
			return nil, trace.NotFound("malformed scoped role assignment key %q", event.Item.Key.String())
		}
		encodedScope, name, subKind := components[0], components[1], components[2]
		if subKind == scopedaccess.SubKindMaterialized {
			// Materialized assignments are filtered out from backend events in
			// case a future version persists materialized assignments to the
			// backend.
			return nil, nil
		}
		scope, err := scopes.DecodeFromKey(encodedScope)
		if err != nil {
			return nil, trace.Wrap(err, "failed decoding scope from scoped role assignment key %q", event.Item.Key.String())
		}
		return types.Resource153ToLegacy(scopedaccessv1.ScopedRoleAssignment_builder{
			Kind: scopedaccess.KindScopedRoleAssignment,
			Metadata: headerv1.Metadata_builder{
				Name: name,
			}.Build(),
			SubKind: subKind,
			Scope:   scope,
		}.Build()), nil
	case types.OpPut:
		assignment, err := scopedRoleAssignmentFromItem(&event.Item)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if assignment.GetSubKind() == scopedaccess.SubKindMaterialized {
			// Materialized assignments are filtered out from backend events in
			// case a future version persists materialized assignments to the
			// backend.
			return nil, nil
		}
		return types.Resource153ToLegacy(assignment), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAccessRequestParser(m map[string]string) (*accessRequestParser, error) {
	var filter types.AccessRequestFilter
	if err := filter.FromMap(m); err != nil {
		return nil, trace.Wrap(err)
	}
	return &accessRequestParser{
		filter:      filter,
		matchPrefix: backend.NewKey(accessRequestsPrefix),
		matchSuffix: backend.NewKey(paramsPrefix),
	}, nil
}

type accessRequestParser struct {
	filter      types.AccessRequestFilter
	matchPrefix backend.Key
	matchSuffix backend.Key
}

func (p *accessRequestParser) prefixes() []backend.Key {
	return []backend.Key{p.matchPrefix}
}

func (p *accessRequestParser) match(key backend.Key) bool {
	if !key.HasPrefix(p.matchPrefix) {
		return false
	}
	if !key.HasSuffix(p.matchSuffix) {
		return false
	}
	return true
}

func (p *accessRequestParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(accessRequestsPrefix)).TrimSuffix(backend.NewKey(paramsPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindAccessRequest,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		req, err := itemToAccessRequest(event.Item)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if !p.filter.Match(req) {
			return nil, nil
		}
		return req, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newUserParser() *userParser {
	return &userParser{
		baseParser: newBaseParser(backend.NewKey(webPrefix, usersPrefix)),
	}
}

type userParser struct {
	baseParser
}

func (p *userParser) match(key backend.Key) bool {
	// users are stored under key '/web/users/<username>/params'
	// and this code matches similar pattern
	return p.baseParser.match(key) &&
		key.HasSuffix(backend.NewKey(paramsPrefix)) &&
		len(key.Components()) >= 4
}

func (p *userParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(webPrefix, usersPrefix)).TrimSuffix(backend.NewKey(paramsPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindUser,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalUser(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newNodeParser() *nodeParser {
	return &nodeParser{
		baseParser: newBaseParser(
			backend.NewKey(nodesPrefix, apidefaults.Namespace),
			backend.NewKey(scopedPrefix, nodesPrefix)),
	}
}

type nodeParser struct {
	baseParser
}

func (p *nodeParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		scopedNodeParserKey := backend.NewKey(scopedPrefix, nodesPrefix)
		if event.Item.Key.HasPrefix(scopedNodeParserKey) {
			components := event.Item.Key.TrimPrefix(scopedNodeParserKey).Components()
			if len(components) != 2 {
				return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
			}
			scope, err := scopes.DecodeFromKey(components[0])
			if err != nil {
				return nil, trace.Wrap(err, "failed decoding scope from node server key %q", event.Item.Key.String())
			}
			return &types.ServerV2{
				Kind:    types.KindNode,
				Version: types.V2,
				Metadata: types.Metadata{
					Name: components[1],
				},
				Scope: scope,
			}, nil
		}
		name := event.Item.Key.TrimPrefix(backend.NewKey(nodesPrefix, apidefaults.Namespace)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindNode,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalServer(event.Item.Value,
			types.KindNode,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newProxyParser() *proxyParser {
	return &proxyParser{
		baseParser: newBaseParser(backend.NewKey(proxiesPrefix)),
	}
}

type proxyParser struct {
	baseParser
}

func (p *proxyParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(proxiesPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindProxy,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalServer(event.Item.Value,
			types.KindProxy,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAuthServerParser() *authServerParser {
	return &authServerParser{
		baseParser: newBaseParser(backend.NewKey(authServersPrefix)),
	}
}

type authServerParser struct {
	baseParser
}

func (p *authServerParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(authServersPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindAuthServer,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalServer(event.Item.Value,
			types.KindAuthServer,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newTunnelConnectionParser() *tunnelConnectionParser {
	return &tunnelConnectionParser{
		baseParser: newBaseParser(backend.NewKey(tunnelConnectionsPrefix)),
	}
}

type tunnelConnectionParser struct {
	baseParser
}

func (p *tunnelConnectionParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		components := event.Item.Key.Components()
		if len(components) != 3 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindTunnelConnection,
			SubKind: components[1],
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      components[2],
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalTunnelConnection(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newReverseTunnelParser() *reverseTunnelParser {
	return &reverseTunnelParser{
		baseParser: newBaseParser(backend.NewKey(reverseTunnelsPrefix)),
	}
}

type reverseTunnelParser struct {
	baseParser
}

func (p *reverseTunnelParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(reverseTunnelsPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindReverseTunnel,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalReverseTunnel(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAppServerV3Parser() *appServerV3Parser {
	return &appServerV3Parser{
		baseParser: newBaseParser(
			backend.NewKey(appServersPrefix, apidefaults.Namespace),
			backend.NewKey(scopedPrefix, appServersPrefix),
		),
	}
}

type appServerV3Parser struct {
	baseParser
}

func (p *appServerV3Parser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		// Scoped app servers live under
		// /scoped/appServers/<encoded-scope>/<host-id>/<name>.
		scopedAppServersKey := backend.NewKey(scopedPrefix, appServersPrefix)
		if event.Item.Key.HasPrefix(scopedAppServersKey) {
			components := event.Item.Key.TrimPrefix(scopedAppServersKey).Components()
			if len(components) != 3 {
				return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
			}
			scope, err := scopes.DecodeFromKey(components[0])
			if err != nil {
				return nil, trace.Wrap(err, "failed decoding scope from app server key %q", event.Item.Key.String())
			}
			return &types.AppServerV3{
				Kind:    types.KindAppServer,
				Version: types.V3,
				Metadata: types.Metadata{
					Name: components[2],
					// The host ID is stored in the description for compatibility
					// with resource header stubs; some caches rely on it
					Description: components[1],
				},
				Scope: scope,
				Spec: types.AppServerSpecV3{
					HostID: components[1],
				},
			}, nil
		}

		components := event.Item.Key.TrimPrefix(backend.NewKey(appServersPrefix, apidefaults.Namespace)).Components()
		if len(components) != 2 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindAppServer,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:        components[1],
				Namespace:   apidefaults.Namespace,
				Description: components[0],
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalAppServer(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newSnowflakeSessionParser(loadSecrets bool) *webSessionParser {
	return &webSessionParser{
		baseParser:  newBaseParser(backend.NewKey(snowflakePrefix, sessionsPrefix)),
		loadSecrets: loadSecrets,
		hdr: types.ResourceHeader{
			Kind:    types.KindWebSession,
			SubKind: types.KindSnowflakeSession,
			Version: types.V2,
		},
	}
}

func newAppSessionParser(loadSecrets bool) *webSessionParser {
	return &webSessionParser{
		baseParser:  newBaseParser(backend.NewKey(appsPrefix, sessionsPrefix)),
		loadSecrets: loadSecrets,
		hdr: types.ResourceHeader{
			Kind:    types.KindWebSession,
			SubKind: types.KindAppSession,
			Version: types.V2,
		},
	}
}

func newWebSessionParser(loadSecrets bool) *webSessionParser {
	return &webSessionParser{
		baseParser:  newBaseParser(backend.NewKey(webPrefix, sessionsPrefix)),
		loadSecrets: loadSecrets,
		hdr: types.ResourceHeader{
			Kind:    types.KindWebSession,
			SubKind: types.KindWebSession,
			Version: types.V2,
		},
	}
}

type webSessionParser struct {
	baseParser
	loadSecrets bool
	hdr         types.ResourceHeader
}

func (p *webSessionParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		components := event.Item.Key.Components()
		if len(components) != 3 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    p.hdr.Kind,
			SubKind: p.hdr.SubKind,
			Version: p.hdr.Version,
			Metadata: types.Metadata{
				Name:      components[2],
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalWebSession(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if !p.loadSecrets {
			return resource.WithoutSecrets(), nil
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newWebTokenParser() *webTokenParser {
	return &webTokenParser{
		baseParser: newBaseParser(backend.NewKey(webPrefix, tokensPrefix)),
	}
}

type webTokenParser struct {
	baseParser
}

func (p *webTokenParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		components := event.Item.Key.Components()
		if len(components) != 3 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindWebToken,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      components[2],
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalWebToken(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newKubeServerParser() *kubeServerParser {
	return &kubeServerParser{
		baseParser: newBaseParser(kubeServersUnscopedPrefix(), kubeServersScopedPrefix()),
	}
}

type kubeServerParser struct {
	baseParser
}

func (p *kubeServerParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		// Scoped kube servers live under
		// /scoped/kubeServers/<encoded-scope>/<host-id>/<name>.
		sqn, hostID, err := kubeServerNameFromKey(event.Item.Key)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		return &types.KubernetesServerV3{
			Kind:    types.KindKubeServer,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:        sqn.Name,
				Namespace:   apidefaults.Namespace,
				Description: hostID,
			},
			Scope: sqn.Scope,
			Spec: types.KubernetesServerSpecV3{
				HostID: hostID,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalKubeServer(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newDatabaseServerParser() *databaseServerParser {
	return &databaseServerParser{
		baseParser: newBaseParser(backend.NewKey(dbServersPrefix, apidefaults.Namespace)),
	}
}

type databaseServerParser struct {
	baseParser
}

func (p *databaseServerParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		components := event.Item.Key.TrimPrefix(backend.NewKey(dbServersPrefix, apidefaults.Namespace)).Components()
		if len(components) != 2 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindDatabaseServer,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:        components[1],
				Namespace:   apidefaults.Namespace,
				Description: components[0],
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalDatabaseServer(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newDatabaseServiceParser() *databaseServiceParser {
	return &databaseServiceParser{
		baseParser: newBaseParser(backend.NewKey(databaseServicePrefix)),
	}
}

type databaseServiceParser struct {
	baseParser
}

func (p *databaseServiceParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(databaseServicePrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		return &types.ResourceHeader{
			Kind:    types.KindDatabaseService,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalDatabaseService(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newKubeClusterParser(loadSecrets bool) *kubeClusterParser {
	return &kubeClusterParser{
		loadSecrets: loadSecrets,
		baseParser: newBaseParser(
			kubeUnscopedPrefix(),
			kubeScopedPrefix(),
		),
	}
}

type kubeClusterParser struct {
	baseParser
	loadSecrets bool
}

func (p *kubeClusterParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		sqn, err := kubeNameFromKey(event.Item.Key)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		return &types.KubernetesClusterV3{
			Kind:    types.KindKubernetesCluster,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:      sqn.Name,
				Namespace: apidefaults.Namespace,
			},
			Scope: sqn.Scope,
		}, nil
	case types.OpPut:
		cluster, err := services.UnmarshalKubeCluster(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if !p.loadSecrets {
			return cluster.WithoutSecrets(), nil
		}
		return cluster, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func kubeNameFromKey(key backend.Key) (apiscopes.QualifiedName, error) {
	switch {
	case key.HasPrefix(kubeScopedPrefix()):
		components := key.TrimPrefix(kubeScopedPrefix()).Components()
		if len(components) != 2 {
			return apiscopes.QualifiedName{}, trace.NotFound("failed parsing %v", key.String())
		}
		encodedScope, name := components[0], components[1]
		scope, err := scopes.DecodeFromKey(encodedScope)
		if err != nil {
			return apiscopes.QualifiedName{}, trace.Wrap(err)
		}
		return apiscopes.QualifiedName{
			Scope: scope,
			Name:  name,
		}, nil
	case key.HasPrefix(kubeUnscopedPrefix()):
		components := key.TrimPrefix(kubeUnscopedPrefix()).Components()
		if len(components) != 1 {
			return apiscopes.QualifiedName{}, trace.NotFound("failed parsing %v", key.String())
		}
		return apiscopes.QualifiedName{
			Name: components[0],
		}, nil
	default:
		return apiscopes.QualifiedName{}, trace.NotFound("failed parsing %v", key.String())
	}
}

func kubeServerNameFromKey(key backend.Key) (apiscopes.QualifiedName, string, error) {
	switch {
	case key.HasPrefix(kubeServersScopedPrefix()):
		components := key.TrimPrefix(kubeServersScopedPrefix()).Components()
		if len(components) != 3 {
			return apiscopes.QualifiedName{}, "", trace.NotFound("failed parsing %v", key.String())
		}
		encodedScope, hostID, name := components[0], components[1], components[2]
		scope, err := scopes.DecodeFromKey(encodedScope)
		if err != nil {
			return apiscopes.QualifiedName{}, "", trace.Wrap(err)
		}
		return apiscopes.QualifiedName{
			Scope: scope,
			Name:  name,
		}, hostID, nil
	case key.HasPrefix(kubeServersUnscopedPrefix()):
		components := key.TrimPrefix(kubeServersUnscopedPrefix()).Components()
		if len(components) != 2 {
			return apiscopes.QualifiedName{}, "", trace.NotFound("failed parsing %v", key.String())
		}
		return apiscopes.QualifiedName{
			Name: components[1],
		}, components[0], nil
	default:
		return apiscopes.QualifiedName{}, "", trace.NotFound("failed parsing %v", key.String())
	}
}

func newCrownJewelParser() *crownJewelParser {
	return &crownJewelParser{
		baseParser: newBaseParser(backend.NewKey(crownJewelsKey)),
	}
}

type crownJewelParser struct {
	baseParser
}

func (p *crownJewelParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(crownJewelsKey)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindCrownJewel,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		r, err := services.UnmarshalCrownJewel(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(r), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAppParser() *appParser {
	return &appParser{
		baseParser: newBaseParser(
			backend.NewKey(appPrefix),
			backend.NewKey(scopedPrefix, appPrefix),
		),
	}
}

type appParser struct {
	baseParser
}

func (p *appParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		key := event.Item.Key
		scopedAppPrefix := backend.NewKey(scopedPrefix, appPrefix)
		if key.HasPrefix(scopedAppPrefix) {
			components := key.TrimPrefix(scopedAppPrefix).Components()
			if len(components) != 2 {
				return nil, trace.NotFound("failed parsing %v", key.String())
			}

			scope, err := scopes.DecodeFromKey(components[0])
			if err != nil {
				return nil, trace.Wrap(err)
			}

			return &types.AppV3{
				Kind:    types.KindApp,
				Version: types.V3,
				Metadata: types.Metadata{
					Name:      components[1],
					Namespace: apidefaults.Namespace,
				},
				Scope: scope,
			}, nil
		}

		name := key.TrimPrefix(backend.NewKey(appPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindApp,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalApp(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newDatabaseParser() *databaseParser {
	return &databaseParser{
		baseParser: newBaseParser(backend.NewKey(databasesPrefix)),
	}
}

type databaseParser struct {
	baseParser
}

func (p *databaseParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(databasesPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindDatabase,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalDatabase(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newDatabaseObjectParser() *databaseObjectParser {
	return &databaseObjectParser{
		baseParser: newBaseParser(backend.NewKey(databaseObjectPrefix)),
	}
}

type databaseObjectParser struct {
	baseParser
}

func (p *databaseObjectParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(databaseObjectPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindDatabaseObject,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		//nolint:staticcheck // SA1019. Using this unmarshaler for json compatibility.
		resource, err := services.FastUnmarshalProtoResourceDeprecated[*dbobjectv1.DatabaseObject](event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(resource), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newRemoteClusterParser() *remoteClusterParser {
	return &remoteClusterParser{
		matchPrefix: backend.NewKey(remoteClustersPrefix),
	}
}

type remoteClusterParser struct {
	matchPrefix backend.Key
}

func (p *remoteClusterParser) prefixes() []backend.Key {
	return []backend.Key{p.matchPrefix}
}

func (p *remoteClusterParser) match(key backend.Key) bool {
	return key.HasPrefix(p.matchPrefix)
}

func (p *remoteClusterParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(remoteClustersPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindRemoteCluster,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalRemoteCluster(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newLockParser() *lockParser {
	return &lockParser{
		baseParser: newBaseParser(backend.NewKey(locksPrefix)),
	}
}

type lockParser struct {
	baseParser
}

func (p *lockParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(locksPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindLock,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalLock(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newNetworkRestrictionsParser() *networkRestrictionsParser {
	return &networkRestrictionsParser{
		matchPrefix: backend.NewKey(restrictionsPrefix, network),
	}
}

type networkRestrictionsParser struct {
	matchPrefix backend.Key
}

func (p *networkRestrictionsParser) prefixes() []backend.Key {
	return []backend.Key{p.matchPrefix}
}

func (p *networkRestrictionsParser) match(key backend.Key) bool {
	return key.HasPrefix(p.matchPrefix)
}

func (p *networkRestrictionsParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindNetworkRestrictions,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      types.MetaNameNetworkRestrictions,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		resource, err := services.UnmarshalNetworkRestrictions(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return resource, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newWindowsDesktopServicesParser() *windowsDesktopServicesParser {
	return &windowsDesktopServicesParser{
		baseParser: newBaseParser(backend.NewKey(windowsDesktopServicesPrefix, "")),
	}
}

type windowsDesktopServicesParser struct {
	baseParser
}

func (p *windowsDesktopServicesParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(windowsDesktopServicesPrefix, "")).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindWindowsDesktopService,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalWindowsDesktopService(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newDynamicWindowsDesktopsParser() *dynamicWindowsDesktopsParser {
	return &dynamicWindowsDesktopsParser{
		baseParser: newBaseParser(backend.NewKey(dynamicWindowsDesktopsPrefix, "")),
	}
}

type dynamicWindowsDesktopsParser struct {
	baseParser
}

func (p *dynamicWindowsDesktopsParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(dynamicWindowsDesktopsPrefix, "")).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindDynamicWindowsDesktop,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalDynamicWindowsDesktop(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newWindowsDesktopsParser() *windowsDesktopsParser {
	return &windowsDesktopsParser{
		baseParser: newBaseParser(backend.NewKey(windowsDesktopsPrefix, "")),
	}
}

type windowsDesktopsParser struct {
	baseParser
}

func (p *windowsDesktopsParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		key := event.Item.Key.TrimPrefix(backend.NewKey(windowsDesktopsPrefix))
		if len(key.Components()) < 2 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		hostID := key.Components()[0]

		return &types.ResourceHeader{
			Kind:    types.KindWindowsDesktop,
			Version: types.V3,
			Metadata: types.Metadata{
				Name:        strings.TrimPrefix(key.TrimPrefix(backend.NewKey(hostID)).String(), backend.SeparatorString),
				Namespace:   apidefaults.Namespace,
				Description: hostID,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalWindowsDesktop(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newLinuxDesktopsParser() *linuxDesktopParser {
	return &linuxDesktopParser{
		baseParser: newBaseParser(backend.NewKey(linuxDesktopKey)),
	}
}

type linuxDesktopParser struct {
	baseParser
}

func (p *linuxDesktopParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(linuxDesktopKey)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindLinuxDesktop,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		r, err := services.UnmarshalLinuxDesktop(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.ProtoResource153ToLegacy(r), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

type installerParser struct {
	baseParser
}

func newInstallerParser() *installerParser {
	return &installerParser{
		baseParser: newBaseParser(backend.NewKey(clusterConfigPrefix, scriptsPrefix, installerPrefix)),
	}
}

func (p *installerParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(clusterConfigPrefix, scriptsPrefix, installerPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindInstaller,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		inst, err := services.UnmarshalInstaller(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return inst, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

type pluginParser struct {
	baseParser
	loadSecrets bool
}

func newPluginParser(loadSecrets bool) *pluginParser {
	return &pluginParser{
		baseParser:  newBaseParser(backend.NewKey(pluginsPrefix)),
		loadSecrets: loadSecrets,
	}
}

func (p *pluginParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(pluginsPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindPlugin,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		plugin, err := services.UnmarshalPlugin(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return plugin, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newSAMLIDPServiceProviderParser() *samlIDPServiceProviderParser {
	return &samlIDPServiceProviderParser{
		baseParser: newBaseParser(backend.NewKey(samlIDPServiceProviderPrefix)),
	}
}

type samlIDPServiceProviderParser struct {
	baseParser
}

func (p *samlIDPServiceProviderParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(samlIDPServiceProviderPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindSAMLIdPServiceProvider,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalSAMLIdPServiceProvider(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newUserGroupParser() *userGroupParser {
	return &userGroupParser{
		baseParser: newBaseParser(backend.NewKey(userGroupPrefix)),
	}
}

type userGroupParser struct {
	baseParser
}

func (p *userGroupParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(userGroupPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindUserGroup,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalUserGroup(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newOktaImportRuleParser() *oktaImportRuleParser {
	return &oktaImportRuleParser{
		baseParser: newBaseParser(backend.NewKey(oktaImportRulePrefix)),
	}
}

type oktaImportRuleParser struct {
	baseParser
}

func (p *oktaImportRuleParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(oktaImportRulePrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindOktaImportRule,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalOktaImportRule(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newOktaAssignmentParser() *oktaAssignmentParser {
	return &oktaAssignmentParser{
		baseParser: newBaseParser(backend.NewKey(oktaAssignmentPrefix)),
	}
}

type oktaAssignmentParser struct {
	baseParser
}

func (p *oktaAssignmentParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(oktaAssignmentPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindOktaAssignment,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalOktaAssignment(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newIntegrationParser() *integrationParser {
	return &integrationParser{
		baseParser: newBaseParser(
			backend.NewKey(integrationsPrefix),
			backend.NewKey(scopedPrefix, integrationsPrefix),
		),
	}
}

type integrationParser struct {
	baseParser
}

func (p *integrationParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		key := event.Item.Key

		scopedIntegrationPrefix := backend.NewKey(scopedPrefix, integrationsPrefix)
		if key.HasPrefix(scopedIntegrationPrefix) {
			components := key.TrimPrefix(scopedIntegrationPrefix).Components()
			if len(components) != 2 {
				return nil, trace.NotFound("failed parsing %v", key.String())
			}

			scope, err := scopes.DecodeFromKey(components[0])
			if err != nil {
				return nil, trace.Wrap(err)
			}

			return &types.IntegrationV1{
				ResourceHeader: types.ResourceHeader{
					Kind:    types.KindIntegration,
					Version: types.V1,
					Metadata: types.Metadata{
						Name:      components[1],
						Namespace: apidefaults.Namespace,
					},
				},
				Scope: scope,
			}, nil
		}

		name := event.Item.Key.TrimPrefix(backend.NewKey(integrationsPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindIntegration,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalIntegration(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newUserTaskParser() *userTaskParser {
	return &userTaskParser{
		baseParser: newBaseParser(backend.NewKey(userTasksKey)),
	}
}

type userTaskParser struct {
	baseParser
}

func (p *userTaskParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(userTasksKey)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindUserTask,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		r, err := services.UnmarshalUserTask(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(r), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newDiscoveryConfigParser() *discoveryConfigParser {
	return &discoveryConfigParser{
		baseParser: newBaseParser(backend.NewKey(discoveryConfigPrefix)),
	}
}

type discoveryConfigParser struct {
	baseParser
}

func (p *discoveryConfigParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(discoveryConfigPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindDiscoveryConfig,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalDiscoveryConfig(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newHeadlessAuthenticationParser(m map[string]string) (*headlessAuthenticationParser, error) {
	var filter types.HeadlessAuthenticationFilter
	if err := filter.FromMap(m); err != nil {
		return nil, trace.Wrap(err)
	}

	return &headlessAuthenticationParser{
		baseParser: newBaseParser(backend.NewKey(headlessAuthenticationPrefix)),
		filter:     filter,
	}, nil
}

type headlessAuthenticationParser struct {
	baseParser
	filter types.HeadlessAuthenticationFilter
}

func (p *headlessAuthenticationParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		// Key should look like [headlessAuthenticationPrefix]/[usersPrefix]/{user_id}/{headless_id}
		components := event.Item.Key.Components()
		if len(components) != 4 || components[0] != headlessAuthenticationPrefix || components[1] != usersPrefix {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindHeadlessAuthentication,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      components[3],
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		ha, err := unmarshalHeadlessAuthentication(event.Item.Value)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if !p.filter.Match(ha) {
			return nil, nil
		}
		return ha, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func trimScopePrefix(key backend.Key) (scope string, remaining []string, err error) {
	parts := key.Components()
	if len(parts) < 2 {
		return "", nil, trace.NotFound("failed parsing %v", key.String())
	}
	encodedScope := parts[0]
	scope, err = scopes.DecodeFromKey(encodedScope)
	if err != nil {
		return "", nil, trace.Wrap(err)
	}
	return scope, parts[1:], nil
}

func newAccessListParser() *accessListParser {
	return &accessListParser{
		baseParser: newBaseParser(
			backend.ExactKey(accessListPrefix),
			backend.ExactKey(scopedPrefix, accessListPrefix),
		),
	}
}

type accessListParser struct {
	baseParser
}

func (p *accessListParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		if key, found := event.Item.Key.CutPrefix(backend.ExactKey(scopedPrefix, accessListPrefix)); found {
			scope, remaining, err := trimScopePrefix(key)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			if len(remaining) != 1 {
				return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
			}
			name := remaining[0]
			// Delete events for scoped resources use an AccessList rather than
			// ResourceHeader, to include the scope.
			return &accesslist.AccessList{
				ResourceHeader: header.ResourceHeader{
					Kind:    types.KindAccessList,
					Version: types.V1,
					Metadata: header.Metadata{
						Name: name,
					},
				},
				Scope: scope,
			}, nil
		}

		name := event.Item.Key.TrimPrefix(backend.NewKey(accessListPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindAccessList,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalAccessList(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAuditQueryParser() *auditQueryParser {
	return &auditQueryParser{
		baseParser: newBaseParser(AuditQueryPrefix),
	}
}

type auditQueryParser struct {
	baseParser
}

func (p *auditQueryParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(AuditQueryPrefix).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindAuditQuery,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalAuditQuery(event.Item.Value,
			services.WithExpires(event.Item.Expires),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newSecurityReportParser() *securityReportParser {
	return &securityReportParser{
		baseParser: newBaseParser(SecurityReportPrefix),
	}
}

type securityReportParser struct {
	baseParser
}

func (p *securityReportParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(SecurityReportPrefix).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindSecurityReport,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalSecurityReport(event.Item.Value,
			services.WithExpires(event.Item.Expires),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newSecurityReportStateParser() *securityReportStateParser {
	return &securityReportStateParser{
		baseParser: newBaseParser(SecurityReportStatePrefix),
	}
}

type securityReportStateParser struct {
	baseParser
}

func (p *securityReportStateParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(SecurityReportStatePrefix).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindSecurityReportState,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalSecurityReportState(event.Item.Value,
			services.WithExpires(event.Item.Expires),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newUserLoginStateParser() *userLoginStateParser {
	return &userLoginStateParser{
		baseParser: newBaseParser(backend.NewKey(userLoginStatePrefix)),
	}
}

type userLoginStateParser struct {
	baseParser
}

func (p *userLoginStateParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(userLoginStatePrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindUserLoginState,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalUserLoginState(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAccessListMemberParser() *accessListMemberParser {
	return &accessListMemberParser{
		baseParser: newBaseParser(
			backend.ExactKey(accessListMemberPrefix),
			backend.ExactKey(scopedPrefix, accessListMemberPrefix),
		),
	}
}

type accessListMemberParser struct {
	baseParser
}

func (p *accessListMemberParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		if key, found := event.Item.Key.CutPrefix(backend.ExactKey(scopedPrefix, accessListMemberPrefix)); found {
			listScope, remaining, err := trimScopePrefix(key)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			if len(remaining) != 3 {
				return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
			}
			listName, encodedMemberScope, memberName := remaining[0], remaining[1], remaining[2]
			memberScope, err := scopes.DecodeFromKey(encodedMemberScope)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			listSQN := apiscopes.QualifiedName{
				Scope: listScope,
				Name:  listName,
			}
			memberSQN := apiscopes.QualifiedName{
				Scope: memberScope,
				Name:  memberName,
			}
			membershipKind := accesslist.MembershipKindUnspecified
			if memberScope != "" {
				membershipKind = accesslist.MembershipKindScopedList
			}
			// Delete events for scoped resources use an AccessListMember rather than
			// ResourceHeader, to include the scope.
			return &accesslist.AccessListMember{
				ResourceHeader: header.ResourceHeader{
					Kind:    types.KindAccessListMember,
					Version: types.V1,
					Metadata: header.Metadata{
						Name: memberSQN.String(),
					},
				},
				Scope: listScope,
				Spec: accesslist.AccessListMemberSpec{
					AccessList:     listSQN.String(),
					Name:           memberSQN.String(),
					MembershipKind: membershipKind,
				},
			}, nil
		}
		key := event.Item.Key.TrimPrefix(backend.NewKey(accessListMemberPrefix))
		if len(key.Components()) < 2 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		accessList := key.Components()[0]

		return &types.ResourceHeader{
			Kind:    types.KindAccessListMember,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:        strings.TrimPrefix(key.TrimPrefix(backend.NewKey(accessList)).String(), backend.SeparatorString),
				Namespace:   apidefaults.Namespace,
				Description: accessList,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalAccessListMember(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAccessListReviewParser() *accessListReviewParser {
	return &accessListReviewParser{
		baseParser: newBaseParser(
			backend.ExactKey(accessListReviewPrefix),
			backend.ExactKey(scopedPrefix, accessListReviewPrefix),
		),
	}
}

type accessListReviewParser struct {
	baseParser
}

func (p *accessListReviewParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		if key, found := event.Item.Key.CutPrefix(backend.ExactKey(scopedPrefix, accessListReviewPrefix)); found {
			listScope, remaining, err := trimScopePrefix(key)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			if len(remaining) != 2 {
				return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
			}
			listName, reviewName := remaining[0], remaining[1]
			listSQN := apiscopes.QualifiedName{
				Scope: listScope,
				Name:  listName,
			}
			// Delete events for scoped resources use a Review rather than
			// ResourceHeader, to include the scope.
			return &accesslist.Review{
				ResourceHeader: header.ResourceHeader{
					Kind:    types.KindAccessListReview,
					Version: types.V1,
					Metadata: header.Metadata{
						Name: reviewName,
					},
				},
				Scope: listScope,
				Spec: accesslist.ReviewSpec{
					AccessList: listSQN.String(),
				},
			}, nil
		}
		key := event.Item.Key.TrimPrefix(backend.NewKey(accessListReviewPrefix))
		if len(key.Components()) < 2 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		accessList := key.Components()[0]

		return &types.ResourceHeader{
			Kind:    types.KindAccessListReview,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:        strings.TrimPrefix(backend.NewKey(key.Components()[1:]...).String(), backend.SeparatorString),
				Namespace:   apidefaults.Namespace,
				Description: accessList,
			},
		}, nil
	case types.OpPut:
		return services.UnmarshalAccessListReview(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newKubeWaitingContainerParser() *kubeWaitingContainerParser {
	return &kubeWaitingContainerParser{
		baseParser: newBaseParser(backend.NewKey(kubeWaitingContPrefix)),
	}
}

type kubeWaitingContainerParser struct {
	baseParser
}

func (p *kubeWaitingContainerParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		parts := event.Item.Key.Components()
		if len(parts) != 6 {
			return nil, trace.BadParameter("malformed key for %s event: %s", types.KindKubeWaitingContainer, event.Item.Key)
		}

		resource, err := kubewaitingcontainer.NewKubeWaitingContainer(
			parts[5],
			kubewaitingcontainerpb.KubernetesWaitingContainerSpec_builder{
				Username:      parts[1],
				Cluster:       parts[2],
				Namespace:     parts[3],
				PodName:       parts[4],
				ContainerName: parts[5],
				Patch:         []byte("{}"),                       // default to empty patch. It doesn't matter for delete ops.
				PatchType:     kubewaitingcontainer.JSONPatchType, // default to JSON patch. It doesn't matter for delete ops.
			}.Build(),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(resource), nil
	case types.OpPut:
		resource, err := services.UnmarshalKubeWaitingContainer(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(resource), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAccessMonitoringRuleParser() *AccessMonitoringRuleParser {
	return &AccessMonitoringRuleParser{
		baseParser: newBaseParser(backend.ExactKey(accessMonitoringRulesPrefix)),
	}
}

type AccessMonitoringRuleParser struct {
	baseParser
}

func (p *AccessMonitoringRuleParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(accessMonitoringRulesPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindAccessMonitoringRule,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		r, err := services.UnmarshalAccessMonitoringRule(event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(r), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newUserNotificationParser() *userNotificationParser {
	return &userNotificationParser{
		baseParser: newBaseParser(notificationsUserSpecificPrefix),
	}
}

type userNotificationParser struct {
	baseParser
}

func (p *userNotificationParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		parts := event.Item.Key.Components()
		if len(parts) != 4 {
			return nil, trace.BadParameter("malformed key for %s event: %s", types.KindNotification, event.Item.Key)
		}

		notification := notificationsv1.Notification_builder{
			Kind:    types.KindNotification,
			Version: types.V1,
			Spec: notificationsv1.NotificationSpec_builder{
				Username: parts[2],
			}.Build(),
			Metadata: headerv1.Metadata_builder{
				Name: parts[3],
			}.Build(),
		}.Build()

		return types.Resource153ToLegacy(notification), nil
	case types.OpPut:
		notification, err := services.UnmarshalNotification(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision))
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(notification), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newGlobalNotificationParser() *globalNotificationParser {
	return &globalNotificationParser{
		baseParser: newBaseParser(notificationsGlobalPrefix),
	}
}

type globalNotificationParser struct {
	baseParser
}

func (p *globalNotificationParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		parts := event.Item.Key.Components()
		if len(parts) != 3 {
			return nil, trace.BadParameter("malformed key for %s event: %s", types.KindGlobalNotification, event.Item.Key)
		}

		globalNotification := notificationsv1.GlobalNotification_builder{
			Kind:    types.KindGlobalNotification,
			Version: types.V1,
			Spec: notificationsv1.GlobalNotificationSpec_builder{
				Notification: notificationsv1.Notification_builder{
					Spec: &notificationsv1.NotificationSpec{},
				}.Build(),
			}.Build(),
			Metadata: headerv1.Metadata_builder{
				Name: parts[2],
			}.Build(),
		}.Build()

		return types.Resource153ToLegacy(globalNotification), nil
	case types.OpPut:
		globalNotification, err := services.UnmarshalGlobalNotification(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision))
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(globalNotification), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newBotInstanceParser() *botInstanceParser {
	return &botInstanceParser{
		baseParser: newBaseParser(
			botInstanceUnscopedWatchPrefix(),
			botInstanceScopedWatchPrefix(),
		),
	}
}

type botInstanceParser struct {
	baseParser
}

func (p *botInstanceParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		bot, instanceID, err := botInstanceNameFromKey(event.Item.Key)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		botInstance := machineidv1.BotInstance_builder{
			Kind:    types.KindBotInstance,
			Version: types.V1,
			Scope:   bot.Scope,
			Spec: machineidv1.BotInstanceSpec_builder{
				BotName:    bot.Name,
				InstanceId: instanceID,
			}.Build(),
			Metadata: headerv1.Metadata_builder{
				Name: instanceID,
			}.Build(),
		}.Build()
		return types.Resource153ToLegacy(botInstance), nil
	case types.OpPut:
		botInstance, err := services.UnmarshalBotInstance(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision))
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(botInstance), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

// botInstanceNameFromKey parses a bot instance backend key into the qualified
// name of the owning bot and the instance ID. The scope must be carried on
// delete events: consumers (e.g. the cache) key their stores by
// (scope, bot name, instance id).
func botInstanceNameFromKey(key backend.Key) (apiscopes.QualifiedName, string, error) {
	switch {
	case key.HasPrefix(botInstanceScopedWatchPrefix()):
		components := key.TrimPrefix(botInstanceScopedWatchPrefix()).Components()
		if len(components) != 3 {
			return apiscopes.QualifiedName{}, "", trace.BadParameter(
				"expected 3 components, got %d parsing backend key %v",
				len(components),
				key.String(),
			)
		}
		encodedScope, botName, instanceID := components[0], components[1], components[2]
		scope, err := scopes.DecodeFromKey(encodedScope)
		if err != nil {
			return apiscopes.QualifiedName{}, "", trace.Wrap(err)
		}
		return apiscopes.QualifiedName{
			Scope: scope,
			Name:  botName,
		}, instanceID, nil
	case key.HasPrefix(botInstanceUnscopedWatchPrefix()):
		components := key.TrimPrefix(botInstanceUnscopedWatchPrefix()).Components()
		if len(components) != 2 {
			return apiscopes.QualifiedName{}, "", trace.BadParameter(
				"expected 2 components, got %d parsing backend key %v",
				len(components),
				key.String(),
			)
		}
		return apiscopes.QualifiedName{
			Name: components[0],
		}, components[1], nil
	default:
		return apiscopes.QualifiedName{}, "", trace.BadParameter(
			"unexpected prefix parsing backend key %v", key.String(),
		)
	}
}

func newInstanceParser() *instanceParser {
	return &instanceParser{
		baseParser: newBaseParser(
			backend.NewKey(instancePrefix),
			backend.NewKey(scopedPrefix, instancePrefix),
		),
	}
}

type instanceParser struct {
	baseParser
}

func (p *instanceParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		scopedKey := backend.NewKey(scopedPrefix, instancePrefix)
		if event.Item.Key.HasPrefix(scopedKey) {
			components := event.Item.Key.TrimPrefix(scopedKey).Components()
			if len(components) != 2 {
				return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
			}
			scope, err := scopes.DecodeFromKey(components[0])
			if err != nil {
				return nil, trace.Wrap(err, "failed decoding scope from instance key %q", event.Item.Key.String())
			}

			return &types.InstanceV1{
				ResourceHeader: types.ResourceHeader{
					Kind:    types.KindInstance,
					Version: types.V1,
					Metadata: types.Metadata{
						Name: components[1],
					},
				},
				Scope: scope,
			}, nil
		}
		name := event.Item.Key.TrimPrefix(backend.NewKey(instancePrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindInstance,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		instance, err := generic.FastUnmarshal[*types.InstanceV1](event.Item)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return instance, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newStaticHostUserParser() *staticHostUserParser {
	return &staticHostUserParser{
		baseParser: newBaseParser(backend.NewKey(staticHostUserPrefix)),
	}
}

type staticHostUserParser struct {
	baseParser
}

func (p *staticHostUserParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(staticHostUserPrefix)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindStaticHostUser,
			Version: types.V2,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil

	case types.OpPut:
		resource, err := services.UnmarshalProtoResource[*userprovisioningpb.StaticHostUser](
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(resource), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

// WaitForEvent waits for the event matched by the specified event matcher in the given watcher.
func WaitForEvent(ctx context.Context, watcher types.Watcher, m EventMatcher, clock clockwork.Clock) (types.Resource, error) {
	tick := clock.NewTicker(defaults.WebHeadersTimeout)
	defer tick.Stop()

	select {
	case event := <-watcher.Events():
		if event.Type != types.OpInit {
			return nil, trace.BadParameter("expected init event, got %v instead", event.Type)
		}
	case <-watcher.Done():
		// Watcher closed, probably due to a network error.
		return nil, trace.ConnectionProblem(watcher.Error(), "watcher is closed")
	case <-tick.Chan():
		return nil, trace.LimitExceeded("timed out waiting for initialize event")
	}

	for {
		select {
		case event := <-watcher.Events():
			res, err := m.Match(event)
			if err == nil {
				return res, nil
			}
			if !trace.IsCompareFailed(err) {
				slog.DebugContext(ctx, "Failed to match event", "error", err)
			}
		case <-watcher.Done():
			// Watcher closed, probably due to a network error.
			return nil, trace.ConnectionProblem(watcher.Error(), "watcher is closed")
		case <-tick.Chan():
			return nil, trace.LimitExceeded("timed out waiting for event")
		}
	}
}

func newDeviceParser() *deviceParser {
	return &deviceParser{
		baseParser: newBaseParser(backend.NewKey(devicetrust.DevicesIDPrefix...)),
	}
}

type deviceParser struct {
	baseParser
}

func (p *deviceParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		name := event.Item.Key.TrimPrefix(backend.NewKey(devicetrust.DevicesIDPrefix...)).String()
		if name == "" {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}

		return &types.ResourceHeader{
			Kind:    types.KindDevice,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      strings.TrimPrefix(name, backend.SeparatorString),
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		device, err := services.UnmarshalDeviceFromBackendItem(event.Item)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		// [devicepb.Device] doesn't satisfy types.Resource interface or Resource153 interface,
		// so we need to convert it to types.DeviceV1 so it satisfy types.Resource interface.
		dev := types.DeviceToResource(device)
		// Set the expires and revision fields.
		dev.SetExpiry(event.Item.Expires)
		dev.SetRevision(event.Item.Revision)
		return dev, nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAccessGraphSecretPrivateKeyParser() *accessGraphSecretPrivateKeyParser {
	return &accessGraphSecretPrivateKeyParser{
		baseParser: newBaseParser(backend.NewKey(privateKeysPrefix)),
	}
}

type accessGraphSecretPrivateKeyParser struct {
	baseParser
}

func (p *accessGraphSecretPrivateKeyParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		key := event.Item.Key.TrimPrefix(backend.NewKey(privateKeysPrefix))
		if len(key.Components()) < 2 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		deviceID := key.Components()[0]

		privateKey := accessgraphsecretsv1pb.PrivateKey_builder{
			Kind:    types.KindAccessGraphSecretPrivateKey,
			Version: types.V1,
			Metadata: headerv1.Metadata_builder{
				Name: strings.TrimPrefix(key.TrimPrefix(backend.NewKey(deviceID)).String(), backend.SeparatorString),
			}.Build(),
			Spec: accessgraphsecretsv1pb.PrivateKeySpec_builder{
				DeviceId: deviceID,
			}.Build(),
		}.Build()

		return types.Resource153ToLegacy(privateKey), nil
	case types.OpPut:
		pk, err := services.UnmarshalAccessGraphPrivateKey(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision))
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(pk), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newAccessGraphSecretAuthorizedKeyParser() *accessGraphSecretAuthorizedKeyParser {
	return &accessGraphSecretAuthorizedKeyParser{
		baseParser: newBaseParser(backend.NewKey(authorizedKeysPrefix)),
	}
}

type accessGraphSecretAuthorizedKeyParser struct {
	baseParser
}

func (p *accessGraphSecretAuthorizedKeyParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		key := event.Item.Key.TrimPrefix(backend.NewKey(authorizedKeysPrefix))
		if len(key.Components()) < 2 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		hostID := key.Components()[0]

		authorizedKey := accessgraphsecretsv1pb.AuthorizedKey_builder{
			Kind:    types.KindAccessGraphSecretAuthorizedKey,
			Version: types.V1,
			Metadata: headerv1.Metadata_builder{
				Name: strings.TrimPrefix(key.TrimPrefix(backend.NewKey(hostID)).String(), backend.SeparatorString),
			}.Build(),
			Spec: accessgraphsecretsv1pb.AuthorizedKeySpec_builder{
				HostId: hostID,
			}.Build(),
		}.Build()

		return types.Resource153ToLegacy(authorizedKey), nil
	case types.OpPut:
		ak, err := services.UnmarshalAccessGraphAuthorizedKey(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision))
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(ak), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

// Match matches the specified resource event by applying itself
func (r EventMatcherFunc) Match(event types.Event) (types.Resource, error) {
	return r(event)
}

// EventMatcherFunc matches the specified resource event.
// Implements EventMatcher
type EventMatcherFunc func(types.Event) (types.Resource, error)

// EventMatcher matches a specific resource event
type EventMatcher interface {
	// Match matches the specified event.
	// Returns the matched resource if successful.
	// Returns trace.CompareFailedError for no match.
	Match(types.Event) (types.Resource, error)
}

func newAccessGraphSettingsParser() *accessGraphSettingsParser {
	return &accessGraphSettingsParser{
		baseParser: newBaseParser(backend.NewKey(clusterConfigPrefix, accessGraphSettingsPrefix)),
	}
}

type accessGraphSettingsParser struct {
	baseParser
}

func (p *accessGraphSettingsParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return &types.ResourceHeader{
			Kind:    types.KindAccessGraphSettings,
			Version: types.V1,
			Metadata: types.Metadata{
				Name:      types.MetaNameAccessGraphSettings,
				Namespace: apidefaults.Namespace,
			},
		}, nil
	case types.OpPut:
		settings, err := services.UnmarshalAccessGraphSettings(
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(settings), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

func newProvisioningStateParser() *provisioningStateParser {
	return &provisioningStateParser{
		baseParser: newBaseParser(backend.NewKey(provisioningStatePrefix)),
	}
}

type provisioningStateParser struct {
	baseParser
}

func (p *provisioningStateParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		// We need to send more than just the resource header to our consumers
		// in order for the event to be useful. Parse the key and inflate it
		// into a pseudo-, semi-valid PrincipalState so that consumers can easily
		// get the data they need.
		key := event.Item.Key.TrimPrefix(backend.NewKey(provisioningStatePrefix))
		keyComponents := key.Components()
		if len(keyComponents) < 2 {
			return nil, trace.NotFound("failed parsing %v", event.Item.Key.String())
		}
		downstreamID := keyComponents[0]
		resourceID := keyComponents[1]

		pseudoState := provisioningv1.PrincipalState_builder{
			Kind:    types.KindProvisioningPrincipalState,
			Version: types.V1,
			Metadata: headerv1.Metadata_builder{
				Name: resourceID,
			}.Build(),
			Spec: provisioningv1.PrincipalStateSpec_builder{
				DownstreamId: downstreamID,
			}.Build(),
		}.Build()
		return types.Resource153ToLegacy(pseudoState), nil

	case types.OpPut:
		r, err := services.UnmarshalProtoResource[*provisioningv1.PrincipalState](
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(r), nil
	default:
		return nil, trace.BadParameter("event %v is not supported", event.Type)
	}
}

// Thinking of adding a new parser? To avoid this file growing unreasonably
// large, instead add the parser into the resource specific file, e.g, for the
// workloadIdentityParser, use the existing `workload_identity.go`.

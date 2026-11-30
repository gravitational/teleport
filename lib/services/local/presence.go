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
	"iter"
	"log/slog"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/gravitational/trace"

	"github.com/gravitational/teleport"
	"github.com/gravitational/teleport/api/client/proto"
	"github.com/gravitational/teleport/api/constants"
	apidefaults "github.com/gravitational/teleport/api/defaults"
	headerv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/header/v1"
	identitycenterv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/identitycenter/v1"
	presencev1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/presence/v1"
	apiscopes "github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/api/utils/retryutils"
	"github.com/gravitational/teleport/lib/backend"
	"github.com/gravitational/teleport/lib/itertools/stream"
	"github.com/gravitational/teleport/lib/scopes"
	"github.com/gravitational/teleport/lib/services"
	"github.com/gravitational/teleport/lib/services/local/generic"
	"github.com/gravitational/teleport/lib/utils"
	logutils "github.com/gravitational/teleport/lib/utils/log"
	"github.com/gravitational/teleport/lib/utils/typical"
)

// PresenceService records and reports the presence of all components
// of the cluster - Nodes, Proxies and SSH nodes
type PresenceService struct {
	logger *slog.Logger
	jitter retryutils.Jitter
	backend.Backend

	relayServers *generic.ServiceWrapper[*presencev1.RelayServer]
	appServers   *generic.ScopeAwareService[types.AppServer]
	kubeServers  *generic.ScopeAwareService[types.KubeServer]
	sshServers   *generic.ScopeAwareService[types.Server]
	instances    *generic.ScopeAwareService[types.Instance]
}

type appServerServiceParams struct {
	Scope, Host string
}

// appServerServiceForHost returns a [*generic.Service] prefixed for the app
// servers of a single host:
//   - unscoped: /appServers/default/<host-id>/<name>
//   - scoped:   /scoped/appServers/<encoded-scope>/<host-id>/<name>
//
// The legacy default namespace is part of the unscoped backend prefix, as we
// do not support anything other than default.
//
// Since an app server represents a single proxied application, there may be
// multiple app servers on a single host, so the hostID prefix is needed.
func appServerServiceForHost(
	appServers *generic.ScopeAwareService[types.AppServer],
	params appServerServiceParams,
) (*generic.Service[types.AppServer], error) {
	service, err := appServers.WithScopePrefix(params.Scope)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return service.WithPrefix(params.Host), nil
}

// kubeServerServiceForHost returns a [*generic.Service] prefixed for the kube
// servers of a single host:
//   - unscoped: /kubeServers/default/<host-id>/<name>
//   - scoped:   /scoped/kubeServers/<encoded-scope>/<host-id>/<name>
//
// Since a kube server represents a single forwarded kube cluster, there may be
// multiple kube clusters on a single host, so the hostID prefix is needed.
func kubeServerServiceForHost(
	kubeServers *generic.ScopeAwareService[types.KubeServer],
	sqn apiscopes.QualifiedName,
) (*generic.Service[types.KubeServer], error) {
	service, err := kubeServers.WithScopePrefix(sqn.Scope)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return service.WithPrefix(sqn.Name), nil
}

var _ services.PresenceInternal = (*PresenceService)(nil)

// backendItemToResourceFunc defines a function that unmarshals a
// `backend.Item` into the implementation of `types.Resource`.
type backendItemToResourceFunc func(item backend.Item) (types.ResourceWithLabels, error)

// NewPresenceService returns new presence service instance
func NewPresenceService(b backend.Backend) *PresenceService {
	relayServers, err := generic.NewServiceWrapper(generic.ServiceConfig[*presencev1.RelayServer]{
		Backend:       b,
		ResourceKind:  types.KindRelayServer,
		BackendPrefix: backend.NewKey(relayServersPrefix),
		MarshalFunc:   services.MarshalProtoResource[*presencev1.RelayServer],
		UnmarshalFunc: services.UnmarshalProtoResource[*presencev1.RelayServer],
		ValidateFunc:  services.ValidateRelayServer,
	})
	if err != nil {
		panic("impossible: failed to construct relay_server service wrapper")
	}

	appServers, err := generic.NewScopeAwareService(&generic.ScopeAwareServiceConfig[types.AppServer]{
		Backend:               b,
		ResourceKind:          types.KindAppServer,
		UnscopedBackendPrefix: backend.NewKey(appServersPrefix, apidefaults.Namespace),
		ScopedBackendPrefix:   backend.NewKey(scopedPrefix, appServersPrefix),
		MarshalFunc:           services.MarshalAppServer,
		UnmarshalFunc:         services.UnmarshalAppServer,
	})
	if err != nil {
		panic("impossible: failed to construct app_server service wrapper")
	}

	kubeServers, err := generic.NewScopeAwareService(&generic.ScopeAwareServiceConfig[types.KubeServer]{
		Backend:               b,
		ResourceKind:          types.KindKubeServer,
		UnscopedBackendPrefix: kubeServersUnscopedPrefix(),
		ScopedBackendPrefix:   kubeServersScopedPrefix(),
		MarshalFunc: func(server types.KubeServer, option ...services.MarshalOption) ([]byte, error) {
			return services.MarshalKubeServer(server, option...)
		},
		UnmarshalFunc: func(bytes []byte, option ...services.MarshalOption) (types.KubeServer, error) {
			server, err := services.UnmarshalKubeServer(bytes, option...)
			return server, trace.Wrap(err)
		},
	})
	if err != nil {
		panic("impossible: failed to construct kube_server service wrapper")
	}

	sshServers, err := generic.NewScopeAwareService(&generic.ScopeAwareServiceConfig[types.Server]{
		Backend:               b,
		ResourceKind:          types.KindNode,
		UnscopedBackendPrefix: nodesUnscopedPrefix(),
		ScopedBackendPrefix:   nodesScopedPrefix(),
		MarshalFunc:           services.MarshalServer,
		UnmarshalFunc: func(b []byte, mo ...services.MarshalOption) (types.Server, error) {
			server, err := services.UnmarshalServer(b, types.KindNode, mo...)
			return server, trace.Wrap(err)
		},
	})
	if err != nil {
		panic("impossible: failed to construct node service wrapper")
	}

	instances, err := generic.NewScopeAwareService(&generic.ScopeAwareServiceConfig[types.Instance]{
		Backend:               b,
		ResourceKind:          types.KindInstance,
		UnscopedBackendPrefix: backend.NewKey(instancePrefix),
		ScopedBackendPrefix:   backend.NewKey(scopedPrefix, instancePrefix),
		MarshalFunc: func(i types.Instance, _ ...services.MarshalOption) ([]byte, error) {
			return utils.FastMarshal(i)
		},
		UnmarshalFunc: func(b []byte, _ ...services.MarshalOption) (types.Instance, error) {
			var i types.InstanceV1
			if err := utils.FastUnmarshal(b, &i); err != nil {
				return nil, trace.Wrap(err)
			}

			return &i, nil
		},
	})
	if err != nil {
		panic("impossible: failed to construct instance service wrapper")
	}

	return &PresenceService{
		logger:  slog.With(teleport.ComponentKey, "Presence"),
		jitter:  retryutils.FullJitter,
		Backend: b,

		relayServers: relayServers,
		appServers:   appServers,
		kubeServers:  kubeServers,
		sshServers:   sshServers,
		instances:    instances,
	}
}

// GetServerInfos returns a stream of ServerInfos.
func (s *PresenceService) GetServerInfos(ctx context.Context) iter.Seq2[types.ServerInfo, error] {
	startKey := backend.ExactKey(serverInfoPrefix)
	endKey := backend.RangeEnd(startKey)
	return stream.FilterMap(
		s.Backend.Items(ctx, backend.ItemsParams{StartKey: startKey, EndKey: endKey}),
		func(item backend.Item) (types.ServerInfo, bool) {
			si, err := services.UnmarshalServerInfo(
				item.Value,
				services.WithExpires(item.Expires),
				services.WithRevision(item.Revision),
			)
			if err != nil {
				s.logger.WarnContext(ctx, "Failed to unmarshal server info",
					"key", item.Key,
					"error", err,
				)
				return nil, false
			}
			return si, true
		},
	)
}

// GetServerInfo returns a ServerInfo by name.
func (s *PresenceService) GetServerInfo(ctx context.Context, name string) (types.ServerInfo, error) {
	if name == "" {
		return nil, trace.BadParameter("missing server info name")
	}
	item, err := s.Get(ctx, serverInfoKey(types.SubKindCloudInfo, name))
	if err != nil {
		if trace.IsNotFound(err) {
			return nil, trace.NotFound("server info %q is not found", name)
		}
		return nil, trace.Wrap(err)
	}
	si, err := services.UnmarshalServerInfo(
		item.Value, services.WithExpires(item.Expires), services.WithRevision(item.Revision),
	)
	return si, trace.Wrap(err)
}

// DeleteAllServerInfos deletes all ServerInfos.
func (s *PresenceService) DeleteAllServerInfos(ctx context.Context) error {
	startKey := backend.ExactKey(serverInfoPrefix)
	return trace.Wrap(s.DeleteRange(ctx, startKey, backend.RangeEnd(startKey)))
}

// UpsertServerInfo upserts a ServerInfo.
func (s *PresenceService) UpsertServerInfo(ctx context.Context, si types.ServerInfo) error {
	if err := services.CheckAndSetDefaults(si); err != nil {
		return trace.Wrap(err)
	}
	rev := si.GetRevision()
	value, err := services.MarshalServerInfo(si)
	if err != nil {
		return trace.Wrap(err)
	}
	item := backend.Item{
		Key:      serverInfoKey(si.GetSubKind(), si.GetName()),
		Value:    value,
		Expires:  si.Expiry(),
		Revision: rev,
	}

	_, err = s.Put(ctx, item)
	return trace.Wrap(err)
}

// DeleteServerInfo deletes a ServerInfo by name.
func (s *PresenceService) DeleteServerInfo(ctx context.Context, name string) error {
	if name == "" {
		return trace.BadParameter("missing server info name")
	}
	err := s.Delete(ctx, serverInfoKey(types.SubKindCloudInfo, name))
	if err != nil {
		if trace.IsNotFound(err) {
			return trace.NotFound("server info %q is not found", name)
		}
		return trace.Wrap(err)
	}
	return nil
}

func serverInfoKey(subkind, name string) backend.Key {
	switch subkind {
	case types.SubKindCloudInfo:
		return backend.NewKey(serverInfoPrefix, cloudLabelsPrefix, name)
	default:
		return backend.NewKey(serverInfoPrefix, name)
	}
}

func (s *PresenceService) getServers(ctx context.Context, kind, prefix string) ([]types.Server, error) {
	startKey := backend.ExactKey(prefix)
	endKey := backend.RangeEnd(startKey)
	result, err := s.GetRange(ctx, startKey, endKey, backend.NoLimit)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	servers := make([]types.Server, len(result.Items))
	for i, item := range result.Items {
		server, err := services.UnmarshalServer(
			item.Value, kind,
			services.WithExpires(item.Expires),
			services.WithRevision(item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		servers[i] = server
	}
	// sorting helps with tests and makes it all deterministic
	sort.Sort(services.SortedServers(servers))
	return servers, nil
}

func (s *PresenceService) upsertServer(ctx context.Context, prefix string, server types.Server) (types.Server, error) {
	rev := server.GetRevision()
	value, err := services.MarshalServer(server)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	lease, err := s.Put(ctx, backend.Item{
		Key:      backend.NewKey(prefix, server.GetName()),
		Value:    value,
		Expires:  server.Expiry(),
		Revision: rev,
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	server.SetRevision(lease.Revision)
	return server, nil
}

// DeleteAllNodes deletes all scoped and unscoped nodes.
func (s *PresenceService) DeleteAllNodes(ctx context.Context, namespace string) error {
	return trace.Wrap(s.sshServers.DeleteAllResources(ctx))
}

// DeleteNode removes a specific scoped or unscoped node.
func (s *PresenceService) DeleteSSHServer(ctx context.Context, req *presencev1.DeleteSSHServerRequest) error {
	if req.GetName() == "" {
		return trace.BadParameter("no name specified for ssh server deletion")
	}
	return trace.Wrap(s.sshServers.DeleteResource(ctx, apiscopes.QualifiedName{
		Name:  req.GetName(),
		Scope: req.GetScope(),
	}))
}

// AppendDeleteNodeActions adds conditional actions to an atomic write to
// delete an unscoped node resource.
//
// Deprecated: use AppendDeleteScopedNodeActions instead. Kept temporarily so
// gravitational/teleport.e compiles across the rename; remove once e has
// migrated.
func (s *PresenceService) AppendDeleteNodeActions(
	actions []backend.ConditionalAction,
	namespace string,
	name string,
	condition backend.Condition,
) ([]backend.ConditionalAction, error) {
	return s.AppendDeleteSSHServerActions(actions, apiscopes.QualifiedName{Name: name}, condition)
}

// AppendDeleteSSHServerActions adds conditional actions to an atomic write to
// delete a scoped or unscoped node resource.
func (s *PresenceService) AppendDeleteSSHServerActions(
	actions []backend.ConditionalAction,
	scopedName apiscopes.QualifiedName,
	condition backend.Condition,
) ([]backend.ConditionalAction, error) {
	if scopedName.Name == "" {
		return nil, trace.BadParameter("no name specified for node deletion")
	}

	svc, err := s.sshServers.WithScopePrefix(scopedName.Scope)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return append(actions, backend.ConditionalAction{
		Key:       svc.MakeKey(backend.NewKey(scopedName.Name)),
		Condition: condition,
		Action:    backend.Delete(),
	}), nil
}

// GetNode returns an unscoped node by name.
//
// Deprecated: use GetSSHServer instead, which supports scoped nodes.
// TODO(williamo): Remove when e no longer needs this.
func (s *PresenceService) GetNode(ctx context.Context, namespace, name string) (types.Server, error) {
	return s.GetSSHServer(ctx, presencev1.GetSSHServerRequest_builder{Name: name}.Build())
}

// GetSSHServer returns a scoped or unscoped node by name.
func (s *PresenceService) GetSSHServer(ctx context.Context, req *presencev1.GetSSHServerRequest) (types.Server, error) {
	if req.GetName() == "" {
		return nil, trace.BadParameter("missing parameter name")
	}
	return s.sshServers.GetResource(ctx, apiscopes.QualifiedName{
		Name:  req.GetName(),
		Scope: req.GetScope(),
	})
}

// GetNodes returns all registered scoped and unscoped nodes.
func (s *PresenceService) GetNodes(ctx context.Context, namespace string) ([]types.Server, error) {
	return stream.Collect(s.sshServers.Resources(ctx, "", ""))
}

// UpsertSSHServer registers ssh server presence. It returns the upserted server
// with its revision populated.
func (s *PresenceService) UpsertSSHServer(ctx context.Context, server types.Server) (types.Server, error) {
	if server.GetNamespace() == "" {
		server.SetNamespace(apidefaults.Namespace)
	}
	if err := types.ValidateNamespaceDefault(server.GetNamespace()); err != nil {
		return nil, trace.Wrap(err)
	}

	upserted, err := s.sshServers.UpsertResource(ctx, server)
	return upserted, trace.Wrap(err)
}

// UpsertNode implements [services.Presence] by delegating to
// [PresenceService.UpsertSSHServer]. A server with no expiry is static, so it
// gets an empty keepalive.
func (s *PresenceService) UpsertNode(ctx context.Context, server types.Server) (*types.KeepAlive, error) {
	upserted, err := s.UpsertSSHServer(ctx, server)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if upserted.Expiry().IsZero() {
		return &types.KeepAlive{}, nil
	}
	return &types.KeepAlive{
		Type:    types.KeepAlive_NODE,
		Name:    server.GetName(),
		Expires: upserted.Expiry(),
		Scope:   server.GetScope(),
	}, nil
}

// AppendPutAppServerActions adds conditional actions to an atomic
// write to create or update an app server.
func (s *PresenceService) AppendPutAppServerActions(
	actions []backend.ConditionalAction,
	server types.AppServer,
	condition backend.Condition,
) ([]backend.ConditionalAction, error) {
	if err := services.CheckAndSetDefaults(server); err != nil {
		return nil, trace.Wrap(err)
	}

	if err := types.ValidateNamespaceDefault(server.GetNamespace()); err != nil {
		return nil, trace.Wrap(err)
	}

	svc, err := appServerServiceForHost(s.appServers, appServerServiceParams{
		Scope: server.GetScope(),
		Host:  server.GetHostID(),
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}

	item, err := svc.MakeBackendItem(server)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return append(actions, backend.ConditionalAction{
		Key:       item.Key,
		Condition: condition,
		Action:    backend.Put(item),
	}), nil
}

// ConditionalDeleteSSHServer removes an ssh server only if its stored revision
// matches. It returns CompareFailed on a mismatch or if the server does not
// exist.
func (s *PresenceService) ConditionalDeleteSSHServer(ctx context.Context, req *presencev1.DeleteSSHServerRequest, revision string) error {
	if req.GetName() == "" {
		return trace.BadParameter("no name specified for ssh server deletion")
	}

	svc, err := s.sshServers.WithScopePrefix(req.GetScope())
	if err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(svc.ConditionalDeleteResource(ctx, req.GetName(), revision))
}

// AppendPutNodeActions adds conditional actions to an atomic write to create
// or update a node resource.
func (s *PresenceService) AppendPutNodeActions(
	actions []backend.ConditionalAction,
	server types.Server,
	condition backend.Condition,
) ([]backend.ConditionalAction, error) {
	if server.GetNamespace() == "" {
		server.SetNamespace(apidefaults.Namespace)
	}
	if err := types.ValidateNamespaceDefault(server.GetNamespace()); err != nil {
		return nil, trace.Wrap(err)
	}

	item, err := s.sshServers.MakeBackendItem(server)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return append(actions, backend.ConditionalAction{
		Key:       item.Key,
		Condition: condition,
		Action:    backend.Put(item),
	}), nil
}

// UpdateNode conditionally updates the provided server.
func (s *PresenceService) UpdateNode(ctx context.Context, server types.Server) (types.Server, error) {
	if server.GetNamespace() == "" {
		server.SetNamespace(apidefaults.Namespace)
	}
	if err := types.ValidateNamespaceDefault(server.GetNamespace()); err != nil {
		return nil, trace.Wrap(err)
	}

	updated, err := s.sshServers.ConditionalUpdateResource(ctx, server)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return updated, nil
}

// ListSSHServers returns a page of nodes respecting scope filters, covering both the
// unscoped and the scoped backend entries.
func (s *PresenceService) ListSSHServers(ctx context.Context, req *presencev1.ListSSHServersRequest) ([]types.Server, string, error) {
	scopeFilter := req.GetScopeFilter()
	if err := scopes.ValidateFilter(scopeFilter); err != nil {
		return nil, "", trace.Wrap(err)
	}
	filterFn := func(server types.Server) bool {
		return scopes.MatchScope(scopeFilter, server.GetScope())
	}

	return s.sshServers.ListResourcesWithFilter(ctx, int(req.GetPageSize()), req.GetPageToken(), filterFn)
}

// RangeSSHServers returns a sequence of nodes filtered by the given
// [*presencev1.ListSSHServersRequest], covering both the unscoped and the scoped
// backend entries.
func (s *PresenceService) RangeSSHServers(ctx context.Context, req *presencev1.ListSSHServersRequest) iter.Seq2[types.Server, error] {
	scopeFilter := req.GetScopeFilter()
	if err := scopes.ValidateFilter(scopeFilter); err != nil {
		return stream.Fail[types.Server](trace.Wrap(err))
	}
	filterFn := func(server types.Server) (types.Server, bool) {
		return server, scopes.MatchScope(scopeFilter, server.GetScope())
	}

	return stream.FilterMap(s.sshServers.Resources(ctx, req.GetPageToken(), ""), filterFn)
}

// rangeAuthServers returns auth servers within the range [start, end]
func (s *PresenceService) rangeAuthServers(ctx context.Context, start, end string) iter.Seq2[types.Server, error] {
	mapFn := func(item backend.Item) (types.Server, bool) {
		server, err := services.UnmarshalServer(item.Value, types.KindAuthServer, services.WithExpires(item.Expires), services.WithRevision(item.Revision))
		if err != nil {
			s.logger.WarnContext(ctx, "Skipping item during ListAuthServers because conversion from backend item failed", "key", item.Key, "error", err)
			return nil, false
		}
		return server, true
	}

	startKey := backend.NewKey(authServersPrefix, start)
	endKey := backend.RangeEnd(backend.NewKey(authServersPrefix))
	if end != "" {
		endKey = backend.NewKey(authServersPrefix, end).ExactKey()
	}

	return stream.FilterMap(s.Backend.Items(ctx, backend.ItemsParams{StartKey: startKey, EndKey: endKey}), mapFn)
}

// rangeProxyServers returns proxy servers within the range [start, end]
func (s *PresenceService) rangeProxyServers(ctx context.Context, start, end string) iter.Seq2[types.Server, error] {
	mapFn := func(item backend.Item) (types.Server, bool) {
		server, err := services.UnmarshalServer(item.Value, types.KindProxy, services.WithExpires(item.Expires), services.WithRevision(item.Revision))
		if err != nil {
			s.logger.WarnContext(ctx, "Skipping item during ListProxyServers because conversion from backend item failed", "key", item.Key, "error", err)
			return nil, false
		}
		return server, true
	}
	startKey := backend.NewKey(proxiesPrefix, start)
	endKey := backend.RangeEnd(backend.NewKey(proxiesPrefix))
	if end != "" {
		endKey = backend.NewKey(proxiesPrefix, end).ExactKey()
	}

	return stream.FilterMap(s.Backend.Items(ctx, backend.ItemsParams{StartKey: startKey, EndKey: endKey}), mapFn)
}

func serverToPaginationKey(s types.Server) string {
	return backend.GetPaginationKey(s)
}

// GetAuthServers returns a list of registered servers
//
// Deprecated: Prefer paginated variant [ListAuthServers].
//
// TODO(kiosion): DELETE IN 21.0.0
func (s *PresenceService) GetAuthServers() ([]types.Server, error) {
	return s.getServers(context.TODO(), types.KindAuthServer, authServersPrefix)
}

// ListAuthServers returns a paginated list of registered auth servers.
func (s *PresenceService) ListAuthServers(ctx context.Context, pageSize int, pageToken string) ([]types.Server, string, error) {
	return generic.CollectPageAndCursor(s.rangeAuthServers(ctx, pageToken, ""), pageSize, serverToPaginationKey)
}

// UpsertAuthServer registers auth server presence, permanently if ttl is 0 or
// for the specified duration with second resolution if it's >= 1 second
func (s *PresenceService) UpsertAuthServer(ctx context.Context, server types.Server) error {
	_, err := s.upsertServer(ctx, authServersPrefix, server)
	return trace.Wrap(err)
}

// DeleteAllAuthServers deletes all auth servers
func (s *PresenceService) DeleteAllAuthServers() error {
	startKey := backend.ExactKey(authServersPrefix)
	return s.DeleteRange(context.TODO(), startKey, backend.RangeEnd(startKey))
}

// DeleteAuthServer deletes auth server by name
func (s *PresenceService) DeleteAuthServer(name string) error {
	key := backend.NewKey(authServersPrefix, name)
	return s.Delete(context.TODO(), key)
}

// UpsertProxyServer registers proxy server presence, permanently if ttl is 0
// or for the specified duration with second resolution if it's >= 1 second.
func (s *PresenceService) UpsertProxyServer(ctx context.Context, server types.Server) (types.Server, error) {
	return s.upsertServer(ctx, proxiesPrefix, server)
}

// GetProxies returns a list of registered proxies
//
// Deprecated: Prefer paginated variant [ListProxyServers].
//
// TODO(kiosion): DELETE IN 21.0.0
func (s *PresenceService) GetProxies() ([]types.Server, error) {
	return s.getServers(context.TODO(), types.KindProxy, proxiesPrefix)
}

// ListProxyServers returns a paginated list of registered proxy servers.
func (s *PresenceService) ListProxyServers(ctx context.Context, pageSize int, pageToken string) ([]types.Server, string, error) {
	return generic.CollectPageAndCursor(s.rangeProxyServers(ctx, pageToken, ""), pageSize, serverToPaginationKey)
}

// DeleteProxyServer deletes proxy
func (s *PresenceService) DeleteProxyServer(ctx context.Context, name string) error {
	key := backend.NewKey(proxiesPrefix, name)
	return s.Delete(ctx, key)
}

// DeleteAllReverseTunnels deletes all reverse tunnels
func (s *PresenceService) DeleteAllReverseTunnels(ctx context.Context) error {
	startKey := backend.ExactKey(reverseTunnelsPrefix)
	return s.DeleteRange(ctx, startKey, backend.RangeEnd(startKey))
}

// UpsertReverseTunnel upserts reverse tunnel entry
func (s *PresenceService) UpsertReverseTunnel(ctx context.Context, tunnel types.ReverseTunnel) (types.ReverseTunnel, error) {
	if err := services.ValidateReverseTunnel(tunnel); err != nil {
		return nil, trace.Wrap(err)
	}
	rev := tunnel.GetRevision()
	value, err := services.MarshalReverseTunnel(tunnel)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	lease, err := s.Put(ctx, backend.Item{
		Key:      backend.NewKey(reverseTunnelsPrefix, tunnel.GetName()),
		Value:    value,
		Expires:  tunnel.Expiry(),
		Revision: rev,
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}

	tunnel.SetRevision(lease.Revision)
	return tunnel, nil
}

// GetReverseTunnel returns reverse tunnel by name
func (s *PresenceService) GetReverseTunnel(ctx context.Context, name string) (types.ReverseTunnel, error) {
	item, err := s.Get(ctx, backend.NewKey(reverseTunnelsPrefix, name))
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return services.UnmarshalReverseTunnel(
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
}

// DeleteReverseTunnel deletes reverse tunnel by its cluster name
func (s *PresenceService) DeleteReverseTunnel(ctx context.Context, clusterName string) error {
	err := s.Delete(ctx, backend.NewKey(reverseTunnelsPrefix, clusterName))
	return trace.Wrap(err)
}

// ListReverseTunnels returns a paginated list of reverse tunnels
func (s *PresenceService) ListReverseTunnels(
	ctx context.Context, pageSize int, pageToken string,
) ([]types.ReverseTunnel, string, error) {
	return generic.CollectPageAndCursor(s.rangeReverseTunnels(ctx, pageToken, ""), pageSize, func(c types.ReverseTunnel) string {
		return backend.GetPaginationKey(c)
	})
}

// rangeReverseTunnels returns reverse tunnel resources within the range [start, end).
func (s *PresenceService) rangeReverseTunnels(ctx context.Context, start, end string) iter.Seq2[types.ReverseTunnel, error] {
	mapFn := func(item backend.Item) (types.ReverseTunnel, bool) {
		tunnel, err := services.UnmarshalReverseTunnel(item.Value,
			services.WithExpires(item.Expires),
			services.WithRevision(item.Revision))

		if err != nil {
			slog.WarnContext(ctx, "Failed to unmarshal reverse tunnel from backend item",
				"key", logutils.StringerAttr(item.Key),
				"error", err,
			)
			return nil, false
		}

		return tunnel, true
	}

	rcKey := backend.NewKey(reverseTunnelsPrefix)
	startKey := rcKey.AppendKey(backend.KeyFromString(start))
	endKey := backend.RangeEnd(rcKey)
	if end != "" {
		endKey = rcKey.AppendKey(backend.KeyFromString(end)).ExactKey()
	}

	return stream.TakeWhile(
		stream.FilterMap(
			s.Backend.Items(ctx, backend.ItemsParams{
				StartKey: startKey,
				EndKey:   endKey,
			}),
			mapFn, // mapping function
		),
		func(tunnel types.ReverseTunnel) bool {
			// The range is not inclusive of the end key, so return early
			// if the end has been reached.
			return end == "" || tunnel.GetName() < end
		})
}

// this combination of backoff parameters leads to worst-case total time spent
// in backoff between 1ms and 2000ms depending on jitter.  tests are in
// place to verify that this is sufficient to resolve a 20-lease contention
// event, which is worse than should ever occur in practice.
const (
	baseBackoff              = time.Millisecond * 400
	leaseRetryAttempts int64 = 6
)

// AcquireSemaphore attempts to acquire the specified semaphore.  AcquireSemaphore will automatically handle
// retry on contention.  If the semaphore has already reached MaxLeases, or there is too much contention,
// a LimitExceeded error is returned (contention in this context means concurrent attempts to update the
// *same* semaphore, separate semaphores can be modified concurrently without issue).  Note that this function
// is the only semaphore method that handles retries internally.  This is because this method both blocks
// user-facing operations, and contains multiple different potential contention points.
func (s *PresenceService) AcquireSemaphore(ctx context.Context, req types.AcquireSemaphoreRequest) (*types.SemaphoreLease, error) {
	if err := req.Check(); err != nil {
		return nil, trace.Wrap(err)
	}

	if req.Expires.Before(s.Clock().Now().UTC()) {
		return nil, trace.BadParameter("cannot acquire expired semaphore lease")
	}

	leaseID := uuid.New().String()

	// key is not modified, so allocate it once
	key := backend.NewKey(semaphoresPrefix, req.SemaphoreKind, req.SemaphoreName)

Acquire:
	for i := range leaseRetryAttempts {
		if i > 0 {
			// Not our first attempt, apply backoff. If we knew that we were only in
			// contention with one other acquire attempt we could retry immediately
			// since we got here because some other attempt *succeeded*.  It is safer,
			// however, to assume that we are under high contention and attempt to
			// spread out retries via random backoff.
			select {
			case <-time.After(s.jitter(baseBackoff * time.Duration(i))):
			case <-ctx.Done():
				return nil, trace.Wrap(ctx.Err())
			}
		}

		// attempt to acquire an existing semaphore
		lease, err := s.acquireSemaphore(ctx, key, leaseID, req)
		switch {
		case err == nil:
			// acquire was successful, return the lease.
			return lease, nil
		case trace.IsNotFound(err):
			// semaphore does not exist, attempt to perform a
			// simultaneous init+acquire.
			lease, err = s.initSemaphore(ctx, key, leaseID, req)
			if err != nil {
				if trace.IsAlreadyExists(err) {
					// semaphore was concurrently created
					continue Acquire
				}
				return nil, trace.Wrap(err)
			}
			return lease, nil
		case trace.IsCompareFailed(err):
			// semaphore was concurrently updated
			continue Acquire
		default:
			// If we get here then we encountered an error other than NotFound or CompareFailed,
			// meaning that contention isn't the issue.  No point in re-attempting.
			return nil, trace.Wrap(err)
		}
	}
	return nil, trace.LimitExceeded("too much contention on semaphore %s/%s", req.SemaphoreKind, req.SemaphoreName)
}

// initSemaphore attempts to initialize/acquire a semaphore which does not yet exist.
// Returns AlreadyExistsError if the semaphore is concurrently created.
func (s *PresenceService) initSemaphore(ctx context.Context, key backend.Key, leaseID string, req types.AcquireSemaphoreRequest) (*types.SemaphoreLease, error) {
	// create a new empty semaphore resource configured to specifically match
	// this acquire request.
	sem, err := req.ConfigureSemaphore()
	if err != nil {
		return nil, trace.Wrap(err)
	}
	lease, err := sem.Acquire(leaseID, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	rev := sem.GetRevision()
	value, err := services.MarshalSemaphore(sem)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	item := backend.Item{
		Key:      key,
		Value:    value,
		Expires:  sem.Expiry(),
		Revision: rev,
	}
	_, err = s.Create(ctx, item)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return lease, nil
}

// acquireSemaphore attempts to acquire an existing semaphore.  Returns NotFoundError if no semaphore exists,
// and CompareFailed if the semaphore was concurrently updated.
func (s *PresenceService) acquireSemaphore(ctx context.Context, key backend.Key, leaseID string, req types.AcquireSemaphoreRequest) (*types.SemaphoreLease, error) {
	item, err := s.Get(ctx, key)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	sem, err := services.UnmarshalSemaphore(item.Value, services.WithRevision(item.Revision))
	if err != nil {
		return nil, trace.Wrap(err)
	}

	sem.RemoveExpiredLeases(s.Clock().Now().UTC())

	lease, err := sem.Acquire(leaseID, req)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	rev := sem.GetRevision()
	newValue, err := services.MarshalSemaphore(sem)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	newItem := backend.Item{
		Key:      key,
		Value:    newValue,
		Expires:  sem.Expiry(),
		Revision: rev,
	}

	if _, err := s.ConditionalUpdate(ctx, newItem); err != nil {
		return nil, trace.Wrap(err)
	}
	return lease, nil
}

// KeepAliveSemaphoreLease updates semaphore lease, if the lease expiry is updated,
// semaphore is renewed
func (s *PresenceService) KeepAliveSemaphoreLease(ctx context.Context, lease types.SemaphoreLease) error {
	if err := lease.CheckAndSetDefaults(); err != nil {
		return trace.Wrap(err)
	}

	if lease.Expires.Before(s.Clock().Now().UTC()) {
		return trace.BadParameter("lease %v has expired at %v", lease.LeaseID, lease.Expires)
	}

	key := backend.NewKey(semaphoresPrefix, lease.SemaphoreKind, lease.SemaphoreName)
	item, err := s.Get(ctx, key)
	if err != nil {
		if trace.IsNotFound(err) {
			return trace.NotFound("cannot keepalive, semaphore not found: %s/%s", lease.SemaphoreKind, lease.SemaphoreName)
		}
		return trace.Wrap(err)
	}

	sem, err := services.UnmarshalSemaphore(item.Value, services.WithRevision(item.Revision))
	if err != nil {
		return trace.Wrap(err)
	}

	sem.RemoveExpiredLeases(s.Clock().Now().UTC())

	if err := sem.KeepAlive(lease); err != nil {
		return trace.Wrap(err)
	}

	rev := sem.GetRevision()
	newValue, err := services.MarshalSemaphore(sem)
	if err != nil {
		return trace.Wrap(err)
	}

	newItem := backend.Item{
		Key:      key,
		Value:    newValue,
		Expires:  sem.Expiry(),
		Revision: rev,
	}

	_, err = s.ConditionalUpdate(ctx, newItem)
	if err != nil {
		if trace.IsCompareFailed(err) {
			return trace.CompareFailed("semaphore %v/%v has been concurrently updated, try again", sem.GetSubKind(), sem.GetName())
		}
		return trace.Wrap(err)
	}
	return nil
}

// CancelSemaphoreLease cancels semaphore lease early.
func (s *PresenceService) CancelSemaphoreLease(ctx context.Context, lease types.SemaphoreLease) error {
	if err := lease.CheckAndSetDefaults(); err != nil {
		return trace.Wrap(err)
	}

	if lease.Expires.Before(s.Clock().Now()) {
		return trace.BadParameter("the lease %v has expired at %v", lease.LeaseID, lease.Expires)
	}

	for i := range leaseRetryAttempts {
		if i > 0 {
			// Not our first attempt, apply backoff. If we knew that we were only in
			// contention with one other cancel attempt we could retry immediately
			// since we got here because some other attempt *succeeded*.  It is safer,
			// however, to assume that we are under high contention and attempt to
			// spread out retries via random backoff.
			select {
			case <-time.After(s.jitter(baseBackoff * time.Duration(i))):
			case <-ctx.Done():
				return trace.Wrap(ctx.Err())
			}
		}

		key := backend.NewKey(semaphoresPrefix, lease.SemaphoreKind, lease.SemaphoreName)
		item, err := s.Get(ctx, key)
		if err != nil {
			return trace.Wrap(err)
		}

		sem, err := services.UnmarshalSemaphore(item.Value, services.WithRevision(item.Revision))
		if err != nil {
			return trace.Wrap(err)
		}

		if err := sem.Cancel(lease); err != nil {
			return trace.Wrap(err)
		}

		rev := sem.GetRevision()
		newValue, err := services.MarshalSemaphore(sem)
		if err != nil {
			return trace.Wrap(err)
		}

		newItem := backend.Item{
			Key:      key,
			Value:    newValue,
			Expires:  sem.Expiry(),
			Revision: rev,
		}

		_, err = s.ConditionalUpdate(ctx, newItem)
		switch {
		case err == nil:
			return nil
		case trace.IsCompareFailed(err):
			// semaphore was concurrently updated
			continue
		default:
			return trace.Wrap(err)
		}
	}

	return trace.LimitExceeded("too much contention on semaphore %s/%s", lease.SemaphoreKind, lease.SemaphoreName)
}

// GetSemaphores returns all semaphores matching the supplied filter.
func (s *PresenceService) GetSemaphores(ctx context.Context, filter types.SemaphoreFilter) ([]types.Semaphore, error) {
	var items []backend.Item
	if filter.SemaphoreKind != "" && filter.SemaphoreName != "" {
		// special case: filter corresponds to a single semaphore
		item, err := s.Get(ctx, backend.NewKey(semaphoresPrefix, filter.SemaphoreKind, filter.SemaphoreName))
		if err != nil {
			if trace.IsNotFound(err) {
				return nil, nil
			}
			return nil, trace.Wrap(err)
		}
		items = append(items, *item)
	} else {
		var startKey backend.Key
		if filter.SemaphoreKind != "" {
			startKey = backend.ExactKey(semaphoresPrefix, filter.SemaphoreKind)
		} else {
			startKey = backend.ExactKey(semaphoresPrefix)
		}
		result, err := s.GetRange(ctx, startKey, backend.RangeEnd(startKey), backend.NoLimit)
		if err != nil {
			if trace.IsNotFound(err) {
				return nil, nil
			}
			return nil, trace.Wrap(err)
		}
		items = result.Items
	}

	sems := make([]types.Semaphore, 0, len(items))

	for _, item := range items {
		sem, err := services.UnmarshalSemaphore(item.Value, services.WithRevision(item.Revision))
		if err != nil {
			return nil, trace.Wrap(err)
		}
		if filter.Match(sem) {
			sems = append(sems, sem)
		}
	}

	return sems, nil
}

func (s *PresenceService) rangeSemaphores(ctx context.Context, start string, filter *types.SemaphoreFilter) iter.Seq2[types.Semaphore, error] {
	mapFn := func(item backend.Item) (types.Semaphore, bool) {
		sem, err := services.UnmarshalSemaphore(item.Value,
			services.WithExpires(item.Expires),
			services.WithRevision(item.Revision))
		if err != nil {
			s.logger.WarnContext(ctx, "Failed to unmarshal semaphore",
				"key", item.Key,
				"error", err,
			)
			return nil, false
		}

		return sem, filter.Match(sem)
	}

	startKey := backend.NewKey(semaphoresPrefix).AppendKey(backend.KeyFromString(start))
	endKey := backend.RangeEnd(backend.NewKey(semaphoresPrefix))

	filterKind := filter.GetSemaphoreKind()
	filterName := filter.GetSemaphoreName()

	// If the filter is set we optimize the ranges to avoid fetching items that will be filtered.
	if filterKind != "" && filterName != "" {
		// Special case when both kind and name are set the result should yield only a single item.
		startKey = backend.NewKey(semaphoresPrefix, filterKind, filterName)
		endKey = startKey
	} else if filterKind != "" {
		// Terminate range early as we know the only kind requested.
		endKey = backend.RangeEnd(backend.NewKey(semaphoresPrefix, filterKind))
		if start == "" {
			// We are not resuming previous list, skip to the start of the correct kind range
			startKey = backend.NewKey(semaphoresPrefix, filterKind)
		}
	}

	return stream.FilterMap(
		s.Backend.Items(ctx, backend.ItemsParams{
			StartKey: startKey,
			EndKey:   endKey,
		}),
		mapFn,
	)
}

func semaphoreToPageToken(sem types.Semaphore) string {
	return sem.GetSubKind() + backend.SeparatorString + sem.GetName()
}

// ListSemaphores returns a page of semaphores matching supplied filter.
func (s *PresenceService) ListSemaphores(ctx context.Context, limit int, start string, filter *types.SemaphoreFilter) ([]types.Semaphore, string, error) {
	return generic.CollectPageAndCursor(s.rangeSemaphores(ctx, start, filter), limit, semaphoreToPageToken)
}

// DeleteSemaphore deletes a semaphore matching the supplied filter
func (s *PresenceService) DeleteSemaphore(ctx context.Context, filter types.SemaphoreFilter) error {
	if filter.SemaphoreKind == "" || filter.SemaphoreName == "" {
		return trace.BadParameter("semaphore kind and name must be specified for deletion")
	}
	return trace.Wrap(s.Delete(ctx, backend.NewKey(semaphoresPrefix, filter.SemaphoreKind, filter.SemaphoreName)))
}

// UpsertKubernetesServer registers an kubernetes server.
func (s *PresenceService) UpsertKubernetesServer(ctx context.Context, server types.KubeServer) (*types.KeepAlive, error) {
	if cluster := server.GetCluster(); cluster != nil {
		server = server.Copy()
		if err := server.SetCluster(cluster.WithoutSecrets().(types.KubeCluster)); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	svc, err := s.kubeServers.WithScopedResourcePrefix(apiscopes.QualifiedName{
		Scope: server.GetScope(),
		Name:  server.GetHostID(),
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}

	upserted, err := svc.UpsertResource(ctx, server)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if upserted.Expiry().IsZero() {
		return &types.KeepAlive{}, nil
	}
	return &types.KeepAlive{
		Type:      types.KeepAlive_KUBERNETES,
		Name:      server.GetName(),
		Namespace: server.GetNamespace(),
		HostID:    server.GetHostID(),
		Expires:   upserted.Expiry(),
		Scope:     server.GetScope(),
	}, nil
}

// DeleteKubeServer removes specified kubernetes server.
func (s *PresenceService) DeleteKubeServer(ctx context.Context, req *presencev1.DeleteKubeServerRequest) error {
	if req.GetName() == "" {
		return trace.BadParameter("no name specified for kubernetes server deletion")
	}
	if req.GetHostId() == "" {
		return trace.BadParameter("no hostID specified for kubernetes server deletion")
	}

	svc, err := kubeServerServiceForHost(s.kubeServers, apiscopes.QualifiedName{
		Scope: req.GetScope(),
		Name:  req.GetHostId(),
	})
	if err != nil {
		return trace.Wrap(err)
	}
	return svc.DeleteResource(ctx, req.GetName())
}

// DeleteAllKubernetesServers removes all registered kubernetes servers.
func (s *PresenceService) DeleteAllKubernetesServers(ctx context.Context) error {
	return s.kubeServers.DeleteAllResources(ctx)
}

// GetKubernetesServers returns all registered kubernetes servers.
func (s *PresenceService) GetKubernetesServers(ctx context.Context) ([]types.KubeServer, error) {
	return stream.Collect(s.kubeServers.Resources(ctx, "", ""))
}

// RangeKubernetesServersWithName returns an iterator over kubernetes servers for a given cluster name.
func (s *PresenceService) RangeKubernetesServersWithName(ctx context.Context, clusterName string) iter.Seq2[types.KubeServer, error] {
	if clusterName == "" {
		return stream.Fail[types.KubeServer](trace.BadParameter("missing kubernetes cluster name"))
	}

	// TODO(wethreetrees): if Metadata.Name == Spec.Cluster.GetName() becomes a
	// CheckAndSetDefaults invariant, this filter could check against the backend
	// key's trailing component before unmarshalling. Currently no such invariant
	// exists, so we unmarshal every item to read the embedded cluster name.
	mapFn := func(server types.KubeServer) (types.KubeServer, bool) {
		cluster := server.GetCluster()
		return server, cluster != nil && cluster.GetName() == clusterName
	}

	return stream.FilterMap(s.kubeServers.Resources(ctx, "", ""), mapFn)
}

// GetDatabaseServers returns all registered database proxy servers.
func (s *PresenceService) GetDatabaseServers(ctx context.Context, namespace string, opts ...services.MarshalOption) ([]types.DatabaseServer, error) {
	if namespace == "" {
		return nil, trace.BadParameter("missing database server namespace")
	}
	startKey := backend.ExactKey(dbServersPrefix, namespace)
	result, err := s.GetRange(ctx, startKey, backend.RangeEnd(startKey), backend.NoLimit)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	servers := make([]types.DatabaseServer, len(result.Items))
	for i, item := range result.Items {
		server, err := services.UnmarshalDatabaseServer(
			item.Value,
			services.AddOptions(opts,
				services.WithExpires(item.Expires),
				services.WithRevision(item.Revision))...)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		servers[i] = server
	}
	return servers, nil
}

// RangeDatabaseServersWithName returns an iterator over database proxy servers for a given database name.
func (s *PresenceService) RangeDatabaseServersWithName(ctx context.Context, databaseName string) iter.Seq2[types.DatabaseServer, error] {
	if databaseName == "" {
		return stream.Fail[types.DatabaseServer](trace.BadParameter("missing database name"))
	}

	// TODO(wethreetrees): if Metadata.Name == Spec.Database.GetName() becomes a
	// CheckAndSetDefaults invariant, this filter could check against the backend
	// key's trailing component before unmarshalling. Currently no such invariant
	// exists, so we unmarshal every item to read the embedded database name.
	mapFn := func(item backend.Item) (types.DatabaseServer, bool) {
		server, err := services.UnmarshalDatabaseServer(
			item.Value,
			services.WithExpires(item.Expires),
			services.WithRevision(item.Revision),
		)
		if err != nil {
			s.logger.WarnContext(ctx, "Failed to unmarshal database server", "key", item.Key, "error", err)
			return nil, false
		}
		return server, server.GetDatabase().GetName() == databaseName
	}

	startKey := backend.ExactKey(dbServersPrefix, apidefaults.Namespace)
	endKey := backend.RangeEnd(startKey)

	return stream.FilterMap(s.Backend.Items(ctx, backend.ItemsParams{StartKey: startKey, EndKey: endKey}), mapFn)
}

// UpsertDatabaseServer registers new database proxy server.
func (s *PresenceService) UpsertDatabaseServer(ctx context.Context, server types.DatabaseServer) (*types.KeepAlive, error) {
	if err := services.CheckAndSetDefaults(server); err != nil {
		return nil, trace.Wrap(err)
	}
	if err := types.ValidateNamespaceDefault(server.GetNamespace()); err != nil {
		return nil, trace.Wrap(err)
	}

	rev := server.GetRevision()
	value, err := services.MarshalDatabaseServer(server)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	// Because there may be multiple database servers on a single host,
	// they are stored under the following path in the backend:
	//   /databaseServers/<namespace>/<host-uuid>/<name>
	_, err = s.Put(ctx, backend.Item{
		Key: backend.NewKey(dbServersPrefix,
			server.GetNamespace(),
			server.GetHostID(),
			server.GetName()),
		Value:    value,
		Expires:  server.Expiry(),
		Revision: rev,
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if server.Expiry().IsZero() {
		return &types.KeepAlive{}, nil
	}
	return &types.KeepAlive{
		Type:      types.KeepAlive_DATABASE,
		Name:      server.GetName(),
		Namespace: server.GetNamespace(),
		HostID:    server.GetHostID(),
		Expires:   server.Expiry(),
	}, nil
}

// DeleteDatabaseServer removes the specified database proxy server.
func (s *PresenceService) DeleteDatabaseServer(ctx context.Context, namespace, hostID, name string) error {
	if namespace == "" {
		return trace.BadParameter("missing database server namespace")
	}
	if hostID == "" {
		return trace.BadParameter("missing database server host ID")
	}
	if name == "" {
		return trace.BadParameter("missing database server name")
	}
	key := backend.NewKey(dbServersPrefix, namespace, hostID, name)
	return s.Delete(ctx, key)
}

// DeleteAllDatabaseServers removes all registered database proxy servers.
func (s *PresenceService) DeleteAllDatabaseServers(ctx context.Context, namespace string) error {
	if namespace == "" {
		return trace.BadParameter("missing database servers namespace")
	}
	startKey := backend.ExactKey(dbServersPrefix, namespace)
	return s.DeleteRange(ctx, startKey, backend.RangeEnd(startKey))
}

// GetApplicationServers returns all registered application servers.
func (s *PresenceService) GetApplicationServers(ctx context.Context, namespace string) ([]types.AppServer, error) {
	if namespace == "" {
		return nil, trace.BadParameter("missing namespace")
	}

	return stream.Collect(s.appServers.Resources(ctx, "", ""))
}

// RangeApplicationServersWithName returns an iterator over application servers for a given app name.
func (s *PresenceService) RangeApplicationServersWithName(ctx context.Context, appName string) iter.Seq2[types.AppServer, error] {
	if appName == "" {
		return stream.Fail[types.AppServer](trace.BadParameter("missing application name"))
	}
	mapFn := func(server types.AppServer) (types.AppServer, bool) {
		app := server.GetApp()
		return server, app != nil && app.GetName() == appName
	}

	return stream.FilterMap(s.appServers.Resources(ctx, "", ""), mapFn)
}

// UpsertApplicationServer registers an application server.
func (s *PresenceService) UpsertApplicationServer(ctx context.Context, server types.AppServer) (*types.KeepAlive, error) {
	if err := services.CheckAndSetDefaults(server); err != nil {
		return nil, trace.Wrap(err)
	}
	if err := types.ValidateNamespaceDefault(server.GetNamespace()); err != nil {
		return nil, trace.Wrap(err)
	}

	svc, err := appServerServiceForHost(s.appServers, appServerServiceParams{Scope: server.GetScope(), Host: server.GetHostID()})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	upserted, err := svc.UpsertResource(ctx, server)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if upserted.Expiry().IsZero() {
		return &types.KeepAlive{}, nil
	}

	return &types.KeepAlive{
		Type:      types.KeepAlive_APP,
		Name:      server.GetName(),
		Namespace: server.GetNamespace(),
		HostID:    server.GetHostID(),
		Expires:   upserted.Expiry(),
		Scope:     server.GetScope(),
	}, nil
}

// UnconditionalUpdateApplicationServer implements [services.PresenceInternal].
func (s *PresenceService) UnconditionalUpdateApplicationServer(ctx context.Context, server types.AppServer) (types.AppServer, error) {
	if err := services.CheckAndSetDefaults(server); err != nil {
		return nil, trace.Wrap(err)
	}
	if err := types.ValidateNamespaceDefault(server.GetNamespace()); err != nil {
		return nil, trace.Wrap(err)
	}

	svc, err := appServerServiceForHost(s.appServers, appServerServiceParams{Scope: server.GetScope(), Host: server.GetHostID()})
	if err != nil {
		return nil, trace.Wrap(err)
	}

	updated, err := svc.UpdateResource(ctx, server)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return updated, nil
}

// DeleteAppServer removes a scoped or unscoped application server.
// Unscoped app servers always use the legacy default namespace and scoped app
// servers have no namespace.
func (s *PresenceService) DeleteAppServer(ctx context.Context, req *presencev1.DeleteAppServerRequest) error {
	svc, err := appServerServiceForHost(s.appServers, appServerServiceParams{Scope: req.GetScope(), Host: req.GetHostId()})
	if err != nil {
		return trace.Wrap(err)
	}
	return trace.Wrap(svc.DeleteResource(ctx, req.GetName()))
}

// ListAppServersForHost returns a page of the scoped or unscoped application servers
// of a single host, and the token for the next page. The request must set the
// host ID.
func (s *PresenceService) ListAppServersForHost(ctx context.Context, req *presencev1.ListAppServersForHostRequest) ([]*types.AppServerV3, string, error) {
	if req.GetHostId() == "" {
		return nil, "", trace.BadParameter("host_id: must be specified")
	}
	svc, err := appServerServiceForHost(s.appServers, appServerServiceParams{Scope: req.GetScope(), Host: req.GetHostId()})
	if err != nil {
		return nil, "", trace.Wrap(err)
	}
	servers, nextToken, err := svc.ListResources(ctx, int(req.GetPageSize()), req.GetPageToken())
	if err != nil {
		return nil, "", trace.Wrap(err)
	}
	serversV3, err := services.AppServersV3(servers)
	return serversV3, nextToken, trace.Wrap(err)
}

// DeleteApplicationServer removes an unscoped application server.
//
// Deprecated: use DeleteAppServer instead. Kept temporarily so
// gravitational/teleport.e compiles across the rename; remove once e
// has migrated.
func (s *PresenceService) DeleteApplicationServer(ctx context.Context, namespace, hostID, name string) error {
	return trace.Wrap(s.DeleteAppServer(ctx, presencev1.DeleteAppServerRequest_builder{
		HostId: hostID,
		Name:   name,
	}.Build()))
}

// DeleteAllApplicationServers removes all registered application servers.
func (s *PresenceService) DeleteAllApplicationServers(ctx context.Context, namespace string) error {
	return trace.Wrap(s.appServers.DeleteAllResources(ctx))
}

// KeepAliveServer updates expiry time of a server resource.
func (s *PresenceService) KeepAliveServer(ctx context.Context, h types.KeepAlive) error {
	if err := h.CheckAndSetDefaults(); err != nil {
		return trace.Wrap(err)
	}

	var encodedScope string
	if h.Scope != "" {
		var err error
		encodedScope, err = scopes.EncodeForKey(h.Scope)
		if err != nil {
			return trace.Wrap(err)
		}
	}
	// Update the prefix off the type information in the keep alive.
	var key backend.Key
	switch h.GetType() {
	case constants.KeepAliveNode:
		if encodedScope == "" {
			key = nodesUnscopedPrefix().AppendKey(backend.NewKey(h.Name))
		} else {
			key = nodesScopedPrefix().AppendKey(backend.NewKey(encodedScope, h.Name))
		}
	case constants.KeepAliveApp:
		if h.HostID != "" {
			key = backend.NewKey(appServersPrefix, h.Namespace, h.HostID, h.Name)
		} else { // DELETE IN 9.0. Legacy app server is heartbeating back.
			key = backend.NewKey(appsPrefix, serversPrefix, h.Namespace, h.Name)
		}
	case constants.KeepAliveDatabase:
		key = backend.NewKey(dbServersPrefix, h.Namespace, h.HostID, h.Name)
	// TODO(wethreetrees): DELETE IN 20 - all supported agents will be using HeartbeatV2
	case constants.KeepAliveWindowsDesktopService:
		key = backend.NewKey(windowsDesktopServicesPrefix, h.Name)
	case constants.KeepAliveKube:
		if encodedScope == "" {
			key = kubeServersUnscopedPrefix().AppendKey(backend.NewKey(h.HostID, h.Name))
		} else {
			key = kubeServersScopedPrefix().AppendKey(backend.NewKey(encodedScope, h.HostID, h.Name))
		}
	case constants.KeepAliveDatabaseService:
		key = backend.NewKey(databaseServicePrefix, h.Name)
	default:
		return trace.BadParameter("unknown keep-alive type %q", h.GetType())
	}

	err := s.KeepAlive(ctx, backend.Lease{
		Key: key,
	}, h.Expires)
	return trace.Wrap(err)
}

// GetWindowsDesktopServices returns all registered Windows desktop services.
func (s *PresenceService) GetWindowsDesktopServices(ctx context.Context) ([]types.WindowsDesktopService, error) {
	startKey := backend.ExactKey(windowsDesktopServicesPrefix)
	result, err := s.GetRange(ctx, startKey, backend.RangeEnd(startKey), backend.NoLimit)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	srvs := make([]types.WindowsDesktopService, len(result.Items))
	for i, item := range result.Items {
		s, err := services.UnmarshalWindowsDesktopService(
			item.Value,
			services.WithExpires(item.Expires),
			services.WithRevision(item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		srvs[i] = s
	}
	return srvs, nil
}

func (s *PresenceService) GetWindowsDesktopService(ctx context.Context, name string) (types.WindowsDesktopService, error) {
	result, err := s.Get(ctx, backend.NewKey(windowsDesktopServicesPrefix, name))
	if err != nil {
		return nil, trace.Wrap(err)
	}
	service, err := services.UnmarshalWindowsDesktopService(
		result.Value,
		services.WithExpires(result.Expires),
		services.WithRevision(result.Revision),
	)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return service, nil
}

// UpsertWindowsDesktopService registers new Windows desktop service.
func (s *PresenceService) UpsertWindowsDesktopService(ctx context.Context, srv types.WindowsDesktopService) (*types.KeepAlive, error) {
	if err := services.CheckAndSetDefaults(srv); err != nil {
		return nil, trace.Wrap(err)
	}
	rev := srv.GetRevision()
	value, err := services.MarshalWindowsDesktopService(srv)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	_, err = s.Put(ctx, backend.Item{
		Key:      backend.NewKey(windowsDesktopServicesPrefix, srv.GetName()),
		Value:    value,
		Expires:  srv.Expiry(),
		Revision: rev,
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if srv.Expiry().IsZero() {
		return &types.KeepAlive{}, nil
	}
	return &types.KeepAlive{
		Type:      types.KeepAlive_WINDOWS_DESKTOP,
		Name:      srv.GetName(),
		Namespace: apidefaults.Namespace,
		Expires:   srv.Expiry(),
	}, nil
}

// DeleteWindowsDesktopService removes the specified Windows desktop service.
func (s *PresenceService) DeleteWindowsDesktopService(ctx context.Context, name string) error {
	if name == "" {
		return trace.BadParameter("missing windows desktop service name")
	}
	key := backend.NewKey(windowsDesktopServicesPrefix, name)
	return s.Delete(ctx, key)
}

// DeleteAllWindowsDesktopServices removes all registered Windows desktop services.
func (s *PresenceService) DeleteAllWindowsDesktopServices(ctx context.Context) error {
	startKey := backend.ExactKey(windowsDesktopServicesPrefix)
	return s.DeleteRange(ctx, startKey, backend.RangeEnd(startKey))
}

// UpsertHostUserInteractionTime upserts a unix user's interaction time
func (s *PresenceService) UpsertHostUserInteractionTime(ctx context.Context, name string, loginTime time.Time) error {
	val, err := utils.FastMarshal(loginTime.UTC())
	if err != nil {
		return err
	}
	_, err = s.Put(ctx, backend.Item{
		Key:   backend.NewKey(loginTimePrefix, name),
		Value: val,
	})
	return trace.Wrap(err)
}

// GetHostUserInteractionTime retrieves a unix user's interaction time
func (s *PresenceService) GetHostUserInteractionTime(ctx context.Context, name string) (time.Time, error) {
	item, err := s.Get(ctx, backend.NewKey(loginTimePrefix, name))
	if err != nil {
		return time.Time{}, trace.Wrap(err)
	}
	var t time.Time
	if err := utils.FastUnmarshal(item.Value, &t); err != nil {
		return time.Time{}, trace.Wrap(err)
	}
	return t, nil
}

// GetUserGroups returns all registered user groups.
func (s *PresenceService) GetUserGroups(ctx context.Context, opts ...services.MarshalOption) ([]types.UserGroup, error) {
	startKey := backend.ExactKey(userGroupPrefix)
	result, err := s.GetRange(ctx, startKey, backend.RangeEnd(startKey), backend.NoLimit)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	userGroups := make([]types.UserGroup, len(result.Items))
	for i, item := range result.Items {
		server, err := services.UnmarshalUserGroup(
			item.Value,
			services.AddOptions(opts,
				services.WithExpires(item.Expires),
				services.WithRevision(item.Revision))...)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		userGroups[i] = server
	}
	return userGroups, nil
}

// GetSAMLIdPServiceProviders returns all registered SAML IdP service providers.
func (s *PresenceService) GetSAMLIdPServiceProviders(ctx context.Context, opts ...services.MarshalOption) ([]types.SAMLIdPServiceProvider, error) {
	startKey := backend.ExactKey(samlIDPServiceProviderPrefix)
	result, err := s.GetRange(ctx, startKey, backend.RangeEnd(startKey), backend.NoLimit)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	serviceProviders := make([]types.SAMLIdPServiceProvider, len(result.Items))
	for i, item := range result.Items {
		serviceProvider, err := services.UnmarshalSAMLIdPServiceProvider(
			item.Value,
			services.AddOptions(opts,
				services.WithExpires(item.Expires),
				services.WithRevision(item.Revision))...)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		serviceProviders[i] = serviceProvider
	}
	return serviceProviders, nil
}

// GetRelayServer implements [services.Presence].
func (s *PresenceService) GetRelayServer(ctx context.Context, name string) (*presencev1.RelayServer, error) {
	return s.relayServers.GetResource(ctx, name)
}

// ListRelayServers implements [services.Presence].
func (s *PresenceService) ListRelayServers(ctx context.Context, pageSize int, pageToken string) (_ []*presencev1.RelayServer, nextPageToken string, _ error) {
	return s.relayServers.ListResources(ctx, pageSize, pageToken)
}

// DeleteRelayServer implements [services.Presence].
func (s *PresenceService) DeleteRelayServer(ctx context.Context, name string) error {
	return s.relayServers.DeleteResource(ctx, name)
}

// UpsertRelayServer implements [services.PresenceInternal].
func (s *PresenceService) UpsertRelayServer(ctx context.Context, relayServer *presencev1.RelayServer) (*presencev1.RelayServer, error) {
	return s.relayServers.UpsertResource(ctx, relayServer)
}

// ListResources returns a paginated list of resources.
// It implements various filtering for scenarios where the call comes directly
// here (without passing through the RBAC).
func (s *PresenceService) ListResources(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	switch {
	case req.RequiresFakePagination():
		return s.listResourcesWithSort(ctx, req)
	default:
		return s.listResources(ctx, req)
	}
}

func (s *PresenceService) listResources(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	if err := req.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	var keyPrefix []string
	var unmarshalItemFunc backendItemToResourceFunc

	switch req.ResourceType {
	case types.KindDatabaseServer:
		keyPrefix = []string{dbServersPrefix, req.Namespace}
		unmarshalItemFunc = backendItemToDatabaseServer
	case types.KindDatabaseService:
		keyPrefix = []string{databaseServicePrefix}
		unmarshalItemFunc = backendItemToDatabaseService
	case types.KindAppServer:
		return s.listAppServers(ctx, req)
	case types.KindNode:
		return s.listSSHServers(ctx, req)
	case types.KindWindowsDesktopService:
		keyPrefix = []string{windowsDesktopServicesPrefix}
		unmarshalItemFunc = backendItemToWindowsDesktopService
	case types.KindWindowsDesktop:
		keyPrefix = []string{windowsDesktopsPrefix}
		unmarshalItemFunc = backendItemToWindowsDesktop
	case types.KindLinuxDesktop:
		keyPrefix = []string{linuxDesktopKey}
		unmarshalItemFunc = backendItemToLinuxDesktop
	case types.KindKubeServer:
		return s.listKubeServers(ctx, req)
	case types.KindUserGroup:
		keyPrefix = []string{userGroupPrefix}
		unmarshalItemFunc = backendItemToUserGroup
	case types.KindIdentityCenterAccount:
		keyPrefix = []string{awsResourcePrefix, awsAccountPrefix}
		unmarshalItemFunc = backendItemToIdentityCenterAccount
	case types.KindIdentityCenterAccountAssignment:
		keyPrefix = []string{awsResourcePrefix, awsAccountAssignmentPrefix}
		unmarshalItemFunc = backendItemToIdentityCenterAccountAssignment
	case types.KindGitServer:
		keyPrefix = []string{gitServerPrefix}
		unmarshalItemFunc = backendItemToServer(types.KindGitServer)
	default:
		return nil, trace.NotImplemented("%s not implemented at ListResources", req.ResourceType)
	}

	rangeStart := backend.NewKey(append(keyPrefix, req.StartKey)...)
	rangeEnd := backend.RangeEnd(backend.ExactKey(keyPrefix...))
	filter := services.MatchResourceFilter{
		ResourceKind:   req.ResourceType,
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
	}

	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		filter.PredicateExpression = expression
	}

	reqLimit := int(req.Limit)
	var resp types.ListResourcesResponse
	for item, err := range s.Backend.Items(ctx, backend.ItemsParams{
		StartKey: rangeStart,
		EndKey:   rangeEnd,
	}) {
		if err != nil {
			return nil, trace.Wrap(err)
		}

		resource, err := unmarshalItemFunc(item)
		if err != nil {
			continue
		}

		switch match, err := services.MatchResourceByFilters(resource, filter, nil /* ignore dup matches */); {
		case err != nil:
			return nil, trace.Wrap(err)
		case match:
			if len(resp.Resources) >= reqLimit {
				resp.NextKey = backend.GetPaginationKey(resource)
				return &resp, nil
			}

			resp.Resources = append(resp.Resources, resource)
		}
	}

	return &resp, nil
}

// listAppServers returns a page of application servers retrieving both the
// unscoped and the scoped backend entries.
func (s *PresenceService) listAppServers(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	filter := services.MatchResourceFilter{
		ResourceKind:   req.ResourceType,
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
	}
	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		filter.PredicateExpression = expression
	}

	var matchErr error
	servers, nextKey, err := s.appServers.ListResourcesWithFilter(ctx, int(req.Limit), req.StartKey, func(server types.AppServer) bool {
		if matchErr != nil {
			return false
		}
		match, err := services.MatchResourceByFilters(server, filter, nil /* ignore dup matches */)
		if err != nil {
			matchErr = err
			return false
		}
		return match
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if matchErr != nil {
		return nil, trace.Wrap(matchErr)
	}

	return &types.ListResourcesResponse{
		Resources: types.AppServers(servers).AsResources(),
		NextKey:   nextKey,
	}, nil
}

// listKubeServers returns a page of kube servers retrieving both the
// unscoped and the scoped backend entries.
func (s *PresenceService) listKubeServers(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	filter := services.MatchResourceFilter{
		ResourceKind:   req.ResourceType,
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
	}
	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		filter.PredicateExpression = expression
	}

	var matchErr error
	servers, nextKey, err := s.kubeServers.ListResourcesWithFilter(ctx, int(req.Limit), req.StartKey, func(server types.KubeServer) bool {
		if matchErr != nil {
			return false
		}
		match, err := services.MatchResourceByFilters(server, filter, nil /* ignore dup matches */)
		if err != nil {
			matchErr = err
			return false
		}
		return match
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if matchErr != nil {
		return nil, trace.Wrap(matchErr)
	}

	return &types.ListResourcesResponse{
		Resources: types.KubeServers(servers).AsResources(),
		NextKey:   nextKey,
	}, nil
}

// listSSHServers returns a page of nodes retrieving both the unscoped and the
// scoped backend entries.
func (s *PresenceService) listSSHServers(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	filter := services.MatchResourceFilter{
		ResourceKind:   req.ResourceType,
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
	}
	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		filter.PredicateExpression = expression
	}

	var matchErr error
	servers, nextKey, err := s.sshServers.ListResourcesWithFilter(ctx, int(req.Limit), req.StartKey, func(server types.Server) bool {
		if matchErr != nil {
			return false
		}
		match, err := services.MatchResourceByFilters(server, filter, nil /* ignore dup matches */)
		if err != nil {
			matchErr = err
			return false
		}
		return match
	})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if matchErr != nil {
		return nil, trace.Wrap(matchErr)
	}

	return &types.ListResourcesResponse{
		Resources: types.Servers(servers).AsResources(),
		NextKey:   nextKey,
	}, nil
}

func getFakePaginationKey(ki backend.KeyedItem) string {
	switch item := ki.(type) {
	case types.KubeCluster:
		return services.GetCursorForKubeCluster(item)
	case types.KubeServer:
		return services.GetCursorForKubeServer(item)
	case types.AppServer:
		return services.GetCursorForAppServer(item)
	case types.Server:
		if item.GetKind() == types.KindNode {
			return services.GetCursorForNode(item)
		}
	}

	return backend.GetPaginationKey(ki)
}

// listResourcesWithSort supports sorting by falling back to retrieving all resources
// with GetXXXs, filter, and then fake pagination.
func (s *PresenceService) listResourcesWithSort(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error) {
	if err := req.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	var resources []types.ResourceWithLabels
	switch req.ResourceType {
	case types.KindNode:
		nodes, err := s.GetNodes(ctx, req.Namespace)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		servers := types.Servers(nodes)
		if err := servers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = servers.AsResources()

	case types.KindAppServer:
		appservers, err := s.GetApplicationServers(ctx, req.Namespace)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		servers := types.AppServers(appservers)
		if err := servers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = servers.AsResources()

	case types.KindDatabaseServer:
		dbservers, err := s.GetDatabaseServers(ctx, req.Namespace)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		servers := types.DatabaseServers(dbservers)
		if err := servers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = servers.AsResources()

	case types.KindKubernetesCluster:
		// GetKubernetesServers returns KubernetesServersV3 and legacy kubernetes services of type ServerV2
		kubeServers, err := s.GetKubernetesServers(ctx)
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
		servers, err := s.GetKubernetesServers(ctx)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		kubeServers := types.KubeServers(servers)
		if err := kubeServers.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = kubeServers.AsResources()
	case types.KindUserGroup:
		userGroups, err := s.GetUserGroups(ctx)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		sortedUserGroups := types.UserGroups(userGroups)
		if err := sortedUserGroups.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = sortedUserGroups.AsResources()
	case types.KindSAMLIdPServiceProvider:
		serviceProviders, err := s.GetSAMLIdPServiceProviders(ctx)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		sortedServiceProviders := types.SAMLIdPServiceProviders(serviceProviders)
		if err := sortedServiceProviders.SortByCustom(req.SortBy); err != nil {
			return nil, trace.Wrap(err)
		}
		resources = sortedServiceProviders.AsResources()
	default:
		return nil, trace.NotImplemented("resource type %q is not supported for ListResourcesWithSort", req.ResourceType)
	}

	params := FakePaginateParams{
		ResourceType:   req.ResourceType,
		Limit:          req.Limit,
		Labels:         req.Labels,
		SearchKeywords: req.SearchKeywords,
		StartKey:       req.StartKey,
	}

	if req.PredicateExpression != "" {
		expression, err := services.NewResourceExpression(req.PredicateExpression)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		params.PredicateExpression = expression
	}

	return FakePaginate(resources, params)
}

// FakePaginateParams is used in FakePaginate to help filter down listing of resources into pages
// and includes required fields to support ListResources and ListUnifiedResources requests
type FakePaginateParams struct {
	// ResourceType is the resource that is going to be retrieved.
	// This only needs to be set explicitly for the `ListResources` rpc.
	ResourceType string
	// Namespace is the namespace of resources.
	Namespace string
	// Limit is the maximum amount of resources to retrieve.
	Limit int32
	// StartKey is used to start listing resources from a specific spot. It
	// should be set to the previous NextKey value if using pagination, or
	// left empty.
	StartKey string
	// Labels is a label-based matcher if non-empty.
	Labels map[string]string
	// PredicateExpression defines boolean conditions that will be matched against the resource.
	PredicateExpression typical.Expression[types.ResourceWithLabels, bool]
	// SearchKeywords is a list of search keywords to match against resource field values.
	SearchKeywords []string
	// SortBy describes which resource field and which direction to sort by.
	SortBy types.SortBy
	// WindowsDesktopFilter specifies windows desktop specific filters.
	WindowsDesktopFilter types.WindowsDesktopFilter
	// Kinds is a list of kinds to match against a resource's kind. This can be used in a
	// unified resource request that can include multiple types.
	Kinds []string
	// NeedTotalCount indicates whether or not the caller also wants the total number of resources after filtering.
	NeedTotalCount bool
	// EnrichResourceFn if provided allows the resource to be enriched with additional
	// information (logins, db names, etc.) before being added to the response.
	EnrichResourceFn func(types.ResourceWithLabels) (types.ResourceWithLabels, error)
}

// GetWindowsDesktopFilter retrieves the WindowsDesktopFilter from params
func (req *FakePaginateParams) GetWindowsDesktopFilter() types.WindowsDesktopFilter {
	if req != nil {
		return req.WindowsDesktopFilter
	}
	return types.WindowsDesktopFilter{}
}

// CheckAndSetDefaults checks and sets default values.
func (req *FakePaginateParams) CheckAndSetDefaults() error {
	if req.Namespace == "" {
		req.Namespace = apidefaults.Namespace
	}
	// If the Limit parameter was not provided instead of returning an error fallback to the default limit.
	if req.Limit == 0 {
		req.Limit = apidefaults.DefaultChunkSize
	}

	if req.Limit < 0 {
		return trace.BadParameter("negative parameter limit")
	}

	return nil
}

// FakePaginate is used when we are working with an entire list of resources upfront but still requires pagination.
// While applying filters, it will also deduplicate matches found.
func FakePaginate(resources []types.ResourceWithLabels, req FakePaginateParams) (*types.ListResourcesResponse, error) {
	if err := req.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	limit := int(req.Limit)
	var filtered []types.ResourceWithLabels
	filter := services.MatchResourceFilter{
		ResourceKind:        req.ResourceType,
		Labels:              req.Labels,
		SearchKeywords:      req.SearchKeywords,
		PredicateExpression: req.PredicateExpression,
		Kinds:               req.Kinds,
	}

	// Iterate and filter every resource, deduplicating while matching.
	seenResourceMap := make(map[services.ResourceSeenKey]struct{})
	for _, resource := range resources {
		switch match, err := services.MatchResourceByFilters(resource, filter, seenResourceMap); {
		case err != nil:
			return nil, trace.Wrap(err)
		case !match:
			continue
		}

		if req.EnrichResourceFn != nil {
			if enriched, err := req.EnrichResourceFn(resource); err == nil {
				resource = enriched
			}
		}

		filtered = append(filtered, resource)
	}

	totalCount := len(filtered)
	pageStart := 0
	pageEnd := limit

	// Trim resources that precede start key.
	if req.StartKey != "" {
		for i, resource := range filtered {
			if getFakePaginationKey(resource) == req.StartKey {
				pageStart = i
				break
			}
		}
		pageEnd = limit + pageStart
	}

	var nextKey string
	if pageEnd >= len(filtered) {
		pageEnd = len(filtered)
	} else {
		nextKey = getFakePaginationKey(filtered[pageEnd])
	}

	return &types.ListResourcesResponse{
		Resources:  filtered[pageStart:pageEnd],
		NextKey:    nextKey,
		TotalCount: totalCount,
	}, nil
}

// backendItemToDatabaseServer unmarshals `backend.Item` into a
// `types.DatabaseServer`, returning it as a `types.ResourceWithLabels`.
func backendItemToDatabaseServer(item backend.Item) (types.ResourceWithLabels, error) {
	return services.UnmarshalDatabaseServer(
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
}

// backendItemToDatabaseService unmarshals `backend.Item` into a
// `types.DatabaseService`, returning it as a `types.ResourceWithLabels`.
func backendItemToDatabaseService(item backend.Item) (types.ResourceWithLabels, error) {
	return services.UnmarshalDatabaseService(
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
}

// backendItemToServer returns `backendItemToResourceFunc` to unmarshal a
// `backend.Item` into a `types.ServerV2` with a specific `kind`, returning it
// as a `types.ResourceWithLabels`.
func backendItemToServer(kind string) backendItemToResourceFunc {
	return func(item backend.Item) (types.ResourceWithLabels, error) {
		return services.UnmarshalServer(
			item.Value, kind,
			services.WithExpires(item.Expires),
			services.WithRevision(item.Revision),
		)
	}
}

// backendItemToWindowsDesktop unmarshals `backend.Item` into a
// `types.WindowsDesktop`, returning it as a `types.ResourceWithLabels`.
func backendItemToWindowsDesktop(item backend.Item) (types.ResourceWithLabels, error) {
	return services.UnmarshalWindowsDesktop(
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
}

// backendItemToLinuxDesktop unmarshals `backend.Item` into a
// `LinuxDesktops`, returning it as a `types.ResourceWithLabels`.
func backendItemToLinuxDesktop(item backend.Item) (types.ResourceWithLabels, error) {
	linuxDesktop, err := services.UnmarshalLinuxDesktop(
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
	return types.Resource153ToResourceWithLabels(linuxDesktop), err
}

// backendItemToWindowsDesktopService unmarshals `backend.Item` into a
// `types.WindowsDesktopService`, returning it as a `types.ResourceWithLabels`.
func backendItemToWindowsDesktopService(item backend.Item) (types.ResourceWithLabels, error) {
	return services.UnmarshalWindowsDesktopService(
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
}

// backendItemToUserGroup unmarshals `backend.Item` into a
// `types.UserGroup`, returning it as a `types.ResourceWithLabels`.
func backendItemToUserGroup(item backend.Item) (types.ResourceWithLabels, error) {
	return services.UnmarshalUserGroup(
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
}

func backendItemToIdentityCenterAccount(item backend.Item) (types.ResourceWithLabels, error) {
	assignment, err := services.UnmarshalProtoResource[*identitycenterv1.Account](
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return types.Resource153ToResourceWithLabels(
		services.IdentityCenterAccount{Account: assignment},
	), nil
}

func backendItemToIdentityCenterAccountAssignment(item backend.Item) (types.ResourceWithLabels, error) {
	assignment, err := services.UnmarshalProtoResource[*identitycenterv1.AccountAssignment](
		item.Value,
		services.WithExpires(item.Expires),
		services.WithRevision(item.Revision),
	)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return types.Resource153ToResourceWithLabels(
		services.IdentityCenterAccountAssignment{AccountAssignment: assignment},
	), nil
}

func newRelayServerParser() resourceParser {
	return relayServerParser{}
}

type relayServerParser struct{}

// parse implements [resourceParser].
func (relayServerParser) parse(event backend.Event) (types.Resource, error) {
	switch event.Type {
	case types.OpDelete:
		return types.Resource153ToLegacy(presencev1.RelayServer_builder{
			Kind:    types.KindRelayServer,
			SubKind: "",
			Version: types.V1,
			Metadata: headerv1.Metadata_builder{
				Name: event.Item.Key.TrimPrefix(backend.ExactKey(relayServersPrefix)).String(),
			}.Build(),
		}.Build()), nil
	case types.OpPut:
		r, err := services.UnmarshalProtoResource[*presencev1.RelayServer](
			event.Item.Value,
			services.WithExpires(event.Item.Expires),
			services.WithRevision(event.Item.Revision),
		)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		return types.Resource153ToLegacy(r), nil
	default:
		return nil, trace.BadParameter("event %v is unknown or not supported (this is a bug)", event.Type)
	}
}

// match implements [resourceParser].
func (relayServerParser) match(key backend.Key) bool {
	return key.HasPrefix(backend.ExactKey(relayServersPrefix))
}

// prefixes implements [resourceParser].
func (relayServerParser) prefixes() []backend.Key {
	return []backend.Key{backend.ExactKey(relayServersPrefix)}
}

func kubeServersUnscopedPrefix() backend.Key {
	return backend.NewKey(kubeServersPrefix)
}

func kubeServersScopedPrefix() backend.Key {
	return backend.NewKey(scopedPrefix, kubeServersPrefix)
}

// nodesUnscopedPrefix returns the backend prefix for unscoped nodes:
//   - /nodes/default/<name>
//
// The legacy default namespace is part of the unscoped backend prefix, as we
// do not support anything other than default.
func nodesUnscopedPrefix() backend.Key {
	return backend.NewKey(nodesPrefix, apidefaults.Namespace)
}

// nodesScopedPrefix returns the backend prefix for scoped nodes:
//   - /scoped/nodes/<encoded-scope>/<name>
func nodesScopedPrefix() backend.Key {
	return backend.NewKey(scopedPrefix, nodesPrefix)
}

const (
	reverseTunnelsPrefix         = "reverseTunnels"
	tunnelConnectionsPrefix      = "tunnelConnections"
	trustedClustersPrefix        = "trustedclusters"
	remoteClustersPrefix         = "remoteClusters"
	nodesPrefix                  = "nodes"
	appsPrefix                   = "apps"
	snowflakePrefix              = "snowflake"
	samlIdPPrefix                = "saml_idp" //nolint:revive // Because we want this to be IdP.
	serversPrefix                = "servers"
	dbServersPrefix              = "databaseServers"
	appServersPrefix             = "appServers"
	namespacesPrefix             = "namespaces"
	authServersPrefix            = "authservers"
	proxiesPrefix                = "proxies"
	semaphoresPrefix             = "semaphores"
	windowsDesktopServicesPrefix = "windowsDesktopServices"
	loginTimePrefix              = "hostuser_interaction_time"
	serverInfoPrefix             = "serverInfos"
	cloudLabelsPrefix            = "cloudLabels"
	relayServersPrefix           = "relay_servers"
	kubeServersPrefix            = "kubeServers"
)

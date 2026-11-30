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

package services

import (
	"context"
	"iter"
	"time"

	"github.com/gravitational/teleport/api/client/proto"
	presencev1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/presence/v1"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/lib/backend"
)

// ProxyGetter is a service that gets proxies.
type ProxyGetter interface {
	// GetProxies returns a list of registered proxies.
	//
	// Deprecated: Prefer paginated variant [ListProxyServers].
	//
	// TODO(kiosion): DELETE IN 21.0.0
	GetProxies() ([]types.Server, error)
	// ListProxyServers returns a paginated list of registered Proxy servers.
	ListProxyServers(ctx context.Context, pageSize int, pageToken string) ([]types.Server, string, error)
}

// NodesGetter is a service that gets nodes.
type NodesGetter interface {
	// GetNodes returns a list of registered servers.
	GetNodes(ctx context.Context, namespace string) ([]types.Server, error)

	// ListSSHServers returns a page of registered nodes with the ability to apply
	// scope filters.
	ListSSHServers(ctx context.Context, req *presencev1.ListSSHServersRequest) ([]types.Server, string, error)

	// RangeSSHServers returns a sequence of nodes filtered by the given
	// scope filter.
	RangeSSHServers(ctx context.Context, req *presencev1.ListSSHServersRequest) iter.Seq2[types.Server, error]
}

// DatabaseServersGetter is a service that gets database servers.
type DatabaseServersGetter interface {
	// GetDatabaseServers returns all registered database proxy servers.
	GetDatabaseServers(ctx context.Context, namespace string, opts ...MarshalOption) ([]types.DatabaseServer, error)
}

// AppServersGetter is a service that gets application servers.
type AppServersGetter interface {
	GetApplicationServers(ctx context.Context, namespace string) ([]types.AppServer, error)
}

// Presence records and reports the presence of all components
// of the cluster - Nodes, Proxies and SSH nodes
type Presence interface {
	// Inventory is a subset of Presence dedicated to tracking the status of all
	// teleport instances independent of any specific service.
	Inventory

	// Semaphores is responsible for semaphore handling
	types.Semaphores

	// GetSSHServer returns a scoped or unscoped node by name.
	GetSSHServer(ctx context.Context, req *presencev1.GetSSHServerRequest) (types.Server, error)

	// NodesGetter gets nodes
	NodesGetter

	// DeleteAllNodes deletes all scoped and unscoped nodes.
	DeleteAllNodes(ctx context.Context, namespace string) error

	// DeleteNode removes a specific scoped or unscoped node.
	DeleteSSHServer(ctx context.Context, req *presencev1.DeleteSSHServerRequest) error

	// UpsertNode registers node presence, permanently if TTL is 0 or for the
	// specified duration with second resolution if it's >= 1 second.
	UpsertNode(ctx context.Context, server types.Server) (*types.KeepAlive, error)

	// GetAuthServers returns a list of registered servers
	//
	// Deprecated: Prefer paginated variant [ListAuthServers].
	//
	// TODO(kiosion): DELETE IN 21.0.0
	GetAuthServers() ([]types.Server, error)

	// ListAuthServers returns a paginated list of registered auth servers.
	ListAuthServers(ctx context.Context, pageSize int, pageToken string) ([]types.Server, string, error)

	// UpsertAuthServer registers auth server presence, permanently if ttl is 0 or
	// for the specified duration with second resolution if it's >= 1 second
	UpsertAuthServer(ctx context.Context, server types.Server) error

	// DeleteAuthServer deletes auth server by name
	DeleteAuthServer(name string) error

	// ProxyGetter gets a list of proxies
	ProxyGetter

	// DeleteProxyServer deletes proxy by name
	DeleteProxyServer(ctx context.Context, name string) error

	// UpsertReverseTunnel upserts reverse tunnel entry temporarily or permanently
	UpsertReverseTunnel(ctx context.Context, tunnel types.ReverseTunnel) (types.ReverseTunnel, error)

	// GetReverseTunnel returns reverse tunnel by name
	GetReverseTunnel(ctx context.Context, name string) (types.ReverseTunnel, error)

	// DeleteReverseTunnel deletes reverse tunnel by its domain name
	DeleteReverseTunnel(ctx context.Context, domainName string) error

	// ListReverseTunnels returns a page of ReverseTunnels.
	ListReverseTunnels(ctx context.Context, pageSize int, pageToken string) ([]types.ReverseTunnel, string, error)

	// GetServerInfos returns a stream of ServerInfos.
	GetServerInfos(ctx context.Context) iter.Seq2[types.ServerInfo, error]

	// GetServerInfo returns a ServerInfo by name.
	GetServerInfo(ctx context.Context, name string) (types.ServerInfo, error)

	// UpsertServerInfo upserts a ServerInfo.
	UpsertServerInfo(ctx context.Context, si types.ServerInfo) error

	// DeleteServerInfo deletes a ServerInfo by name.
	DeleteServerInfo(ctx context.Context, name string) error

	// DeleteAllServerInfos deletes all ServerInfos.
	DeleteAllServerInfos(ctx context.Context) error

	// GetApplicationServers returns all registered application servers.
	GetApplicationServers(context.Context, string) ([]types.AppServer, error)
	// UpsertApplicationServer registers an application server.
	UpsertApplicationServer(context.Context, types.AppServer) (*types.KeepAlive, error)
	// DeleteAppServer removes a scoped or unscoped application server.
	DeleteAppServer(ctx context.Context, req *presencev1.DeleteAppServerRequest) error
	// ListAppServersForHost returns a page of the scoped or unscoped application
	// servers of a single host, and the token for the next page.
	ListAppServersForHost(ctx context.Context, req *presencev1.ListAppServersForHostRequest) ([]*types.AppServerV3, string, error)

	// DeleteApplicationServer removes an unscoped application server.
	//
	// Deprecated: use DeleteAppServer instead. Kept temporarily so
	// gravitational/teleport.e compiles across the rename; remove once e
	// has migrated.
	DeleteApplicationServer(ctx context.Context, namespace, hostID, name string) error
	// DeleteAllApplicationServers removes all registered application servers.
	DeleteAllApplicationServers(context.Context, string) error

	// GetDatabaseServers returns all registered database proxy servers.
	GetDatabaseServers(context.Context, string, ...MarshalOption) ([]types.DatabaseServer, error)
	// UpsertDatabaseServer creates or updates a new database proxy server.
	UpsertDatabaseServer(context.Context, types.DatabaseServer) (*types.KeepAlive, error)
	// DeleteDatabaseServer removes the specified database proxy server.
	DeleteDatabaseServer(ctx context.Context, namespace, hostID, name string) error
	// DeleteAllDatabaseServers removes all database proxy servers.
	DeleteAllDatabaseServers(context.Context, string) error

	// KeepAliveServer updates TTL of the server resource in the backend.
	KeepAliveServer(ctx context.Context, h types.KeepAlive) error

	// GetKubernetesServers returns a list of registered kubernetes servers.
	GetKubernetesServers(context.Context) ([]types.KubeServer, error)

	// DeleteKubeServer deletes a named kubernetes servers.
	DeleteKubeServer(ctx context.Context, req *presencev1.DeleteKubeServerRequest) error

	// DeleteAllKubernetesServers deletes all registered kubernetes servers.
	DeleteAllKubernetesServers(context.Context) error

	// UpsertKubernetesServer registers an kubernetes server.
	UpsertKubernetesServer(context.Context, types.KubeServer) (*types.KeepAlive, error)

	// GetWindowsDesktopServices returns all registered Windows desktop services.
	GetWindowsDesktopServices(context.Context) ([]types.WindowsDesktopService, error)
	// GetWindowsDesktopService returns a Windows desktop service by name
	GetWindowsDesktopService(ctx context.Context, name string) (types.WindowsDesktopService, error)
	// UpsertWindowsDesktopService creates or updates a new Windows desktop service.
	UpsertWindowsDesktopService(context.Context, types.WindowsDesktopService) (*types.KeepAlive, error)
	// DeleteWindowsDesktopService removes the specified Windows desktop service.
	DeleteWindowsDesktopService(ctx context.Context, name string) error
	// DeleteAllWindowsDesktopServices removes all Windows desktop services.
	DeleteAllWindowsDesktopServices(context.Context) error

	// GetRelayServer returns the relay server heartbeat with a given name.
	GetRelayServer(ctx context.Context, name string) (*presencev1.RelayServer, error)
	// ListRelayServers returns a paginated list of relay server heartbeats.
	ListRelayServers(ctx context.Context, pageSize int, pageToken string) (_ []*presencev1.RelayServer, nextPageToken string, _ error)
	// DeleteRelayServer deletes a relay server heartbeat by name.
	DeleteRelayServer(ctx context.Context, name string) error

	// ListResources returns a paginated list of resources.
	ListResources(ctx context.Context, req proto.ListResourcesRequest) (*types.ListResourcesResponse, error)
}

// PresenceInternal extends the Presence interface with auth-specific internal methods.
type PresenceInternal interface {
	Presence
	InventoryInternal

	// UpsertProxyServer registers proxy server presence, permanently if ttl is
	// 0 or for the specified duration with second resolution if it's >= 1
	// second. It returns the upserted server with its revision populated.
	UpsertProxyServer(ctx context.Context, server types.Server) (types.Server, error)

	// UpsertSSHServer registers ssh server presence. It returns the upserted
	// server with its revision populated.
	UpsertSSHServer(ctx context.Context, server types.Server) (types.Server, error)

	// ConditionalDeleteSSHServer removes an ssh server only if its stored
	// revision matches. It returns CompareFailed on a mismatch or if the server
	// does not exist.
	ConditionalDeleteSSHServer(ctx context.Context, req *presencev1.DeleteSSHServerRequest, revision string) error

	UpsertHostUserInteractionTime(ctx context.Context, name string, loginTime time.Time) error
	GetHostUserInteractionTime(ctx context.Context, name string) (time.Time, error)
	UpdateNode(ctx context.Context, server types.Server) (types.Server, error)

	// UpsertRelayServer creates or updates a relay server heartbeat, unconditionally.
	UpsertRelayServer(ctx context.Context, relayServer *presencev1.RelayServer) (*presencev1.RelayServer, error)

	// UnconditionalUpdateApplicationServer writes an app_server if one with the
	// same host ID and name exists in storage, no matter its contents (i.e., it
	// doesn't check the revision of the app_server in storage).
	UnconditionalUpdateApplicationServer(ctx context.Context, server types.AppServer) (types.AppServer, error)

	// RangeApplicationServersWithName returns an iterator over application servers for a given app name.
	RangeApplicationServersWithName(ctx context.Context, appName string) iter.Seq2[types.AppServer, error]

	// AppendPutNodeActions adds conditional actions to an atomic write to create
	// or update a node resource.
	AppendPutNodeActions(
		actions []backend.ConditionalAction,
		server types.Server,
		condition backend.Condition,
	) ([]backend.ConditionalAction, error)

	// AppendDeleteNodeActions adds conditional actions to an atomic write to
	// delete a node resource.
	AppendDeleteNodeActions(
		actions []backend.ConditionalAction,
		namespace string,
		name string,
		condition backend.Condition,
	) ([]backend.ConditionalAction, error)

	// RangeDatabaseServersWithName returns an iterator over database proxy servers for a given database name.
	RangeDatabaseServersWithName(ctx context.Context, databaseName string) iter.Seq2[types.DatabaseServer, error]

	// RangeKubernetesServersWithName returns an iterator over kubernetes servers for a given cluster name.
	RangeKubernetesServersWithName(ctx context.Context, clusterName string) iter.Seq2[types.KubeServer, error]

	// AppendPutAppServerActions adds conditional actions to an atomic
	// write to create or update an app server.
	AppendPutAppServerActions(
		actions []backend.ConditionalAction,
		server types.AppServer,
		condition backend.Condition,
	) ([]backend.ConditionalAction, error)
}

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
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gravitational/roundtrip"
	"github.com/gravitational/trace"

	"github.com/gravitational/teleport"
	"github.com/gravitational/teleport/api/client/webclient"
	tracehttp "github.com/gravitational/teleport/api/observability/tracing/http"
	"github.com/gravitational/teleport/api/types"
	apievents "github.com/gravitational/teleport/api/types/events"
	"github.com/gravitational/teleport/lib/auth/authclient"
	"github.com/gravitational/teleport/lib/authz"
	"github.com/gravitational/teleport/lib/backend"
	"github.com/gravitational/teleport/lib/events"
	"github.com/gravitational/teleport/lib/httplib"
	"github.com/gravitational/teleport/lib/services"
	"github.com/gravitational/teleport/lib/tlsca"
	"github.com/gravitational/teleport/lib/utils"
)

// UpsertTrustedCluster creates or toggles a Trusted Cluster relationship.
// Deprecated: UpsertTrustedClusterV2 should be preferred instead.
func (a *Server) UpsertTrustedCluster(ctx context.Context, tc types.TrustedCluster) (newTrustedCluster types.TrustedCluster, returnErr error) {
	const validateNameFalse = false
	upserted, err := a.upsertTrustedCluster(ctx, tc, validateNameFalse)
	return upserted, trace.Wrap(err)
}

// UpsertTrustedClusterV2 creates or toggles a Trusted Cluster relationship.
// The trusted cluster resource name must match the cluster name.
func (a *Server) UpsertTrustedClusterV2(ctx context.Context, tc types.TrustedCluster) (newTrustedCluster types.TrustedCluster, returnErr error) {
	const validateNameTrue = true
	upserted, err := a.upsertTrustedCluster(ctx, tc, validateNameTrue)
	return upserted, trace.Wrap(err)
}

// CreateTrustedCluster creates a Trusted Cluster relationship.
func (a *Server) CreateTrustedCluster(ctx context.Context, tc types.TrustedCluster) (newTrustedCluster types.TrustedCluster, returnErr error) {
	// verify that trusted cluster role map does not reference non-existent roles
	if err := a.checkLocalRoles(ctx, tc.GetRoleMap()); err != nil {
		return nil, trace.Wrap(err)
	}

	const validateNameTrue = true
	created, err := a.createTrustedCluster(ctx, tc, validateNameTrue)
	return created, trace.Wrap(err)
}

// UpdateTrustedCluster updates a Trusted Cluster relationship.
func (a *Server) UpdateTrustedCluster(ctx context.Context, tc types.TrustedCluster) (newTrustedCluster types.TrustedCluster, returnErr error) {
	// verify that trusted cluster role map does not reference non-existent roles
	if err := a.checkLocalRoles(ctx, tc.GetRoleMap()); err != nil {
		return nil, trace.Wrap(err)
	}

	existingCluster, err := a.GetTrustedCluster(ctx, tc.GetName())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	updated, err := a.updateTrustedCluster(ctx, tc, existingCluster)
	return updated, trace.Wrap(err)
}

// upsertTrustedCluster upserts the trusted cluster.
// If validateName is true, the trusted cluster resource name must be validated
// before the trusted cluster is created.
func (a *Server) upsertTrustedCluster(ctx context.Context, tc types.TrustedCluster, validateName bool) (types.TrustedCluster, error) {
	// verify that trusted cluster role map does not reference non-existent roles
	if err := a.checkLocalRoles(ctx, tc.GetRoleMap()); err != nil {
		return nil, trace.Wrap(err)
	}

	// It is recommended to omit trusted cluster name because the trusted cluster name
	// is updated to the roots cluster name during the handshake with the root cluster.
	var existingCluster types.TrustedCluster
	if tc.GetName() != "" {
		ec, err := a.GetTrustedCluster(ctx, tc.GetName())
		if err != nil && !trace.IsNotFound(err) {
			return nil, trace.Wrap(err)
		}

		if err == nil {
			existingCluster = ec
		}
	}

	// if there is no existing cluster, switch to the create case
	if existingCluster == nil {
		return a.createTrustedCluster(ctx, tc, validateName)
	}

	if err := existingCluster.CanChangeStateTo(tc); err != nil {
		return nil, trace.Wrap(err)
	}

	// always load all current CAs. even if we aren't changing them as part of
	// this function, Services.UpdateTrustedCluster will only correctly activate/deactivate
	// CAs that are explicitly passed to it. note that we pass in the existing cluster state
	// since where CAs are stored depends on the current state of the trusted cluster.
	cas, err := a.getCAsForTrustedCluster(ctx, existingCluster)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// propagate any role map changes to cas
	configureCAsForTrustedCluster(tc, cas)

	// state transition is valid, set the expected revision
	tc.SetRevision(existingCluster.GetRevision())

	revision, err := a.Services.UpdateTrustedCluster(ctx, tc, cas)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	tc.SetRevision(revision)

	if err := a.onTrustedClusterWrite(ctx, tc); err != nil {
		return nil, trace.Wrap(err)
	}

	return tc, nil
}

// createTrustedCluster creates the trusted cluster.
// If validateName is true, the trusted cluster resource name must be validated
// before the trusted cluster is created.
func (a *Server) createTrustedCluster(ctx context.Context, tc types.TrustedCluster, validateName bool) (types.TrustedCluster, error) {
	remoteCAs, err := a.establishTrust(ctx, tc, validateName)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Force name to the name of the trusted cluster.
	if actualName := remoteCAs[0].GetClusterName(); actualName != tc.GetName() {
		a.logger.WarnContext(ctx, "trusted cluster resource name did not match root cluster name. resource will be renamed. this will become an error in future versions, please update your configuration to match the root cluster name", "resource_name", tc.GetName(), "root_cluster_name", actualName)
		tc.SetName(actualName)
	}

	// perform some configuration on the remote CAs
	configureCAsForTrustedCluster(tc, remoteCAs)

	// atomically create trusted cluster and cert authorities
	revision, err := a.Services.CreateTrustedCluster(ctx, tc, remoteCAs)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	tc.SetRevision(revision)

	if err := a.onTrustedClusterWrite(ctx, tc); err != nil {
		return nil, trace.Wrap(err)
	}

	return tc, nil
}

// updateTrustedCluster updates the trusted cluster.
func (a *Server) updateTrustedCluster(ctx context.Context, tc types.TrustedCluster, existingCluster types.TrustedCluster) (types.TrustedCluster, error) {
	if err := existingCluster.CanChangeStateTo(tc); err != nil {
		return nil, trace.Wrap(err)
	}

	// always load all current CAs. even if we aren't changing them as part of
	// this function, Services.UpdateTrustedCluster will only correctly activate/deactivate
	// CAs that are explicitly passed to it. note that we pass in the existing cluster state
	// since where CAs are stored depends on the current state of the trusted cluster.
	cas, err := a.getCAsForTrustedCluster(ctx, existingCluster)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// propagate any role map changes to cas
	configureCAsForTrustedCluster(tc, cas)

	revision, err := a.Services.UpdateTrustedCluster(ctx, tc, cas)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	tc.SetRevision(revision)

	if err := a.onTrustedClusterWrite(ctx, tc); err != nil {
		return nil, trace.Wrap(err)
	}

	return tc, nil
}

// configureCAsForTrustedCluster modifies remote CAs for use as trusted cluster CAs.
func configureCAsForTrustedCluster(tc types.TrustedCluster, cas []types.CertAuthority) {
	// modify the remote CAs for use as tc cas.
	for _, ca := range cas {
		// change the name of the remote ca to the name of the trusted cluster.
		ca.SetName(tc.GetName())

		// wipe out roles sent from the remote cluster and set roles from the trusted cluster
		ca.SetRoles(nil)
		if ca.GetType() == types.UserCA {
			for _, r := range tc.GetRoles() {
				ca.AddRole(r)
			}
			ca.SetRoleMap(tc.GetRoleMap())
		}
	}
}

func (a *Server) onTrustedClusterWrite(ctx context.Context, tc types.TrustedCluster) error {
	var cerr error
	if tc.GetEnabled() {
		cerr = a.createReverseTunnel(ctx, tc)
	} else {
		if err := a.DeleteReverseTunnel(ctx, tc.GetName()); err != nil && !trace.IsNotFound(err) {
			cerr = err
		}
	}

	if err := a.emitter.EmitAuditEvent(ctx, &apievents.TrustedClusterCreate{
		Metadata: apievents.Metadata{
			Type: events.TrustedClusterCreateEvent,
			Code: events.TrustedClusterCreateCode,
		},
		UserMetadata: authz.ClientUserMetadata(ctx),
		ResourceMetadata: apievents.ResourceMetadata{
			Name: tc.GetName(),
		},
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
	}); err != nil {
		a.logger.WarnContext(ctx, "failed to emit trusted cluster create event", "error", err)
	}

	return trace.Wrap(cerr)
}

func (a *Server) checkLocalRoles(ctx context.Context, roleMap types.RoleMap) error {
	for _, mapping := range roleMap {
		for _, localRole := range mapping.Local {
			// expansion means dynamic mapping is in place,
			// so local role is undefined
			if utils.ContainsExpansion(localRole) {
				continue
			}
			_, err := a.GetRole(ctx, localRole)
			if err != nil {
				if trace.IsNotFound(err) {
					return trace.NotFound("a role %q referenced in a mapping %v:%v is not defined", localRole, mapping.Remote, mapping.Local)
				}
				return trace.Wrap(err)
			}
		}
	}
	return nil
}

func (a *Server) getCAsForTrustedCluster(ctx context.Context, tc types.TrustedCluster) ([]types.CertAuthority, error) {
	var cas []types.CertAuthority
	// not all CA types are present for trusted clusters, but there isn't a meaningful downside to
	// just grabbing everything.
	for _, caType := range types.CertAuthTypes {
		var ca types.CertAuthority
		var err error
		if tc.GetEnabled() {
			ca, err = a.GetCertAuthority(ctx, types.CertAuthID{Type: caType, ClusterName: tc.GetName()}, false)
		} else {
			ca, err = a.GetInactiveCertAuthority(ctx, types.CertAuthID{Type: caType, ClusterName: tc.GetName()}, false)
		}
		if err != nil {
			if trace.IsNotFound(err) {
				continue
			}
			return nil, trace.Wrap(err)
		}
		cas = append(cas, ca)
	}
	return cas, nil
}

// DeleteTrustedCluster removes types.CertAuthority, services.ReverseTunnel,
// and services.TrustedCluster resources.
func (a *Server) DeleteTrustedCluster(ctx context.Context, name string) error {
	cn, err := a.GetClusterName(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	// This check ensures users are not deleting their root/own cluster.
	if cn.GetClusterName() == name {
		return trace.BadParameter("trusted cluster %q is the name of this root cluster and cannot be removed.", name)
	}

	// err on the safe side and delete all possible CA types.
	var ids []types.CertAuthID
	for _, caType := range types.CertAuthTypes {
		ids = append(ids, types.CertAuthID{
			Type:        caType,
			ClusterName: name,
		})
	}

	if err := a.Services.DeleteTrustedClusterInternal(ctx, name, ids); err != nil {
		return trace.Wrap(err)
	}

	if err := a.DeleteReverseTunnel(ctx, name); err != nil {
		if !trace.IsNotFound(err) {
			return trace.Wrap(err)
		}
	}

	if err := a.emitter.EmitAuditEvent(ctx, &apievents.TrustedClusterDelete{
		Metadata: apievents.Metadata{
			Type: events.TrustedClusterDeleteEvent,
			Code: events.TrustedClusterDeleteCode,
		},
		UserMetadata: authz.ClientUserMetadata(ctx),
		ResourceMetadata: apievents.ResourceMetadata{
			Name: name,
		},
		ConnectionMetadata: authz.ConnectionMetadata(ctx),
	}); err != nil {
		a.logger.WarnContext(ctx, "Failed to emit trusted cluster delete event", "error", err)
	}

	return nil
}

func (a *Server) establishTrust(ctx context.Context, trustedCluster types.TrustedCluster, validateName bool) ([]types.CertAuthority, error) {
	domainName, err := a.GetDomainName()
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// get a list of certificate authorities for this auth server
	localCertAuthorities, err := a.getLocalDefaultCAs(ctx, domainName, types.HostCA)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// Validate cluster names before establishing trust to avoid unnecessarily
	// creating a remote_cluster resource on the root cluster.
	if validateName {
		if err := a.validateTrustedClusterName(ctx, trustedCluster); err != nil {
			return nil, trace.Wrap(err)
		}
	}

	// create a request to validate a trusted cluster (token and local certificate authorities)
	validateRequest := authclient.ValidateTrustedClusterRequest{
		Token:           trustedCluster.GetToken(),
		CAs:             localCertAuthorities,
		TeleportVersion: teleport.Version,
	}

	// log the local certificate authorities that we are sending
	a.logger.InfoContext(ctx, "Sending validate request",
		"token", backend.MaskKeyName(validateRequest.Token),
		"cas", validateRequest.CAs,
	)

	// send the request to the remote auth server via the proxy
	validateResponse, err := a.sendValidateRequestToProxy(ctx, trustedCluster.GetProxyAddress(), &validateRequest)
	if err != nil {
		a.logger.ErrorContext(ctx, "failed to send validation request", "error", err)
		if strings.Contains(err.Error(), "x509") {
			return nil, trace.AccessDenied("the trusted cluster uses misconfigured HTTP/TLS certificate.")
		}
		return nil, trace.Wrap(err)
	}

	// log the remote certificate authorities we are adding
	a.logger.InfoContext(ctx, "Received validate response", "cas", validateResponse.CAs)

	for _, ca := range validateResponse.CAs {
		for _, keyPair := range ca.GetActiveKeys().TLS {
			cert, err := tlsca.ParseCertificatePEM(keyPair.Cert)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			remoteClusterName, err := tlsca.ClusterName(cert.Subject)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			if remoteClusterName == domainName {
				return nil, trace.BadParameter("remote cluster name can not be the same as local cluster name")
			}
			if validateName && trustedCluster.GetName() != remoteClusterName {
				return nil, trace.BadParameter("trusted cluster resource name must be the same as the remote cluster name. got: %q",
					trustedCluster.GetName())
			}
		}
	}

	return validateResponse.CAs, nil
}

// getLocalDefaultCAs returns all CAs for the cluster matching the type that are also default CAs.
func (a *Server) getLocalDefaultCAs(ctx context.Context, clusterName string, caType types.CertAuthType) ([]types.CertAuthority, error) {
	var localCertAuthorities []types.CertAuthority

	// get a list of certificate authorities for this auth server
	allLocalCAs, err := a.GetCertAuthorities(ctx, caType, false)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	for _, lca := range allLocalCAs {
		if lca.GetClusterName() != clusterName || lca.GetID().IsAdditional() {
			continue
		}

		localCertAuthorities = append(localCertAuthorities, lca)
	}

	return localCertAuthorities, nil
}

// DeleteRemoteCluster deletes remote cluster resource, all certificate authorities
// associated with it
func (a *Server) DeleteRemoteCluster(ctx context.Context, name string) error {
	cn, err := a.GetClusterName(ctx)
	if err != nil {
		return trace.Wrap(err)
	}

	// This check ensures users are not deleting their root/own cluster.
	if cn.GetClusterName() == name {
		return trace.BadParameter("remote cluster %q is the name of this root cluster and cannot be removed.", name)
	}

	// we only expect host CAs to be present for remote clusters, but it doesn't hurt
	// to err on the side of paranoia and delete all CA types.
	var ids []types.CertAuthID
	for _, caType := range types.CertAuthTypes {
		ids = append(ids, types.CertAuthID{
			Type:        caType,
			ClusterName: name,
		})
	}

	return trace.Wrap(a.Services.DeleteRemoteClusterInternal(ctx, name, ids))
}

// GetRemoteCluster returns remote cluster by name
func (a *Server) GetRemoteCluster(ctx context.Context, clusterName string) (types.RemoteCluster, error) {
	// To make sure remote cluster exists - to protect against random
	// clusterName requests (e.g. when clusterName is set to local cluster name)
	remoteCluster, err := a.Services.GetRemoteCluster(ctx, clusterName)
	return remoteCluster, trace.Wrap(err)
}

// updateRemoteClusterStatus determines current connection status of remoteCluster and writes it to the backend
// if there are changes. Returns true if backend was updated or false if update wasn't necessary.
func (a *Server) updateRemoteClusterStatus(ctx context.Context, netConfig types.ClusterNetworkingConfig, remoteCluster types.RemoteCluster) (updated bool, err error) {
	keepAliveCountMax := netConfig.GetKeepAliveCountMax()
	keepAliveInterval := netConfig.GetKeepAliveInterval()

	// fetch tunnel connections for the cluster to update runtime status
	connections, err := a.GetTunnelConnections(ctx, remoteCluster.GetName())
	if err != nil {
		return false, trace.Wrap(err)
	}
	lastConn, err := services.LatestTunnelConnection(connections)
	if err != nil {
		if !trace.IsNotFound(err) {
			return false, trace.Wrap(err)
		}
		// No tunnel connections are known, mark the cluster offline (if it
		// wasn't already).
		if remoteCluster.GetConnectionStatus() != teleport.RemoteClusterStatusOffline {
			remoteCluster.SetConnectionStatus(teleport.RemoteClusterStatusOffline)
			_, err := a.UpdateRemoteCluster(ctx, remoteCluster)
			if err != nil {
				// if the cluster was concurrently updated, ignore the update.  either
				// the update was consistent with our view of the world, in which case
				// retrying would be pointless, or the update was not consistent, in which
				// case we should prioritize presenting our view in an internally-consistent
				// manner rather than competing with another task.
				if !trace.IsCompareFailed(err) {
					return false, trace.Wrap(err)
				}
			}
			return true, nil
		}
		return false, nil
	}

	offlineThreshold := time.Duration(keepAliveCountMax) * keepAliveInterval
	tunnelStatus := services.TunnelConnectionStatus(a.clock, lastConn, offlineThreshold)

	// Update remoteCluster based on lastConn. If anything changed, update it
	// in the backend too.
	prevConnectionStatus := remoteCluster.GetConnectionStatus()
	prevLastHeartbeat := remoteCluster.GetLastHeartbeat()
	remoteCluster.SetConnectionStatus(tunnelStatus)
	// Only bump LastHeartbeat if it's newer.
	if lastConn.GetLastHeartbeat().After(prevLastHeartbeat) {
		remoteCluster.SetLastHeartbeat(lastConn.GetLastHeartbeat().UTC())
	}
	if prevConnectionStatus != remoteCluster.GetConnectionStatus() || !prevLastHeartbeat.Equal(remoteCluster.GetLastHeartbeat()) {
		_, err := a.UpdateRemoteCluster(ctx, remoteCluster)
		if err != nil {
			// if the cluster was concurrently updated, ignore the update.  either
			// the update was consistent with our view of the world, in which case
			// retrying would be pointless, or the update was not consistent, in which
			// case we should prioritize presenting our view in an internally-consistent
			// manner rather than competing with another task.
			if !trace.IsCompareFailed(err) {
				return false, trace.Wrap(err)
			}
		}
		return true, nil
	}

	return false, nil
}

// GetRemoteClusters returns remote clusters with updated statuses
func (a *Server) GetRemoteClusters(ctx context.Context) ([]types.RemoteCluster, error) {
	// To make sure remote cluster exists - to protect against random
	// clusterName requests (e.g. when clusterName is set to local cluster name)
	remoteClusters, err := a.Services.GetRemoteClusters(ctx)
	return remoteClusters, trace.Wrap(err)
}

func (a *Server) validateTrustedCluster(ctx context.Context, validateRequest *authclient.ValidateTrustedClusterRequest) (resp *authclient.ValidateTrustedClusterResponse, err error) {
	defer func() {
		if err != nil {
			a.logger.InfoContext(ctx, "Trusted cluster validation failed", "error", err)
		}
	}()

	a.logger.DebugContext(ctx, "Received validate request",
		"token", backend.MaskKeyName(validateRequest.Token),
		"cas", validateRequest.CAs,
	)

	localClusterName, err := a.GetDomainName()
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// validate that we generated the token
	tokenLabels, err := a.validateTrustedClusterToken(ctx, validateRequest.Token)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if len(validateRequest.CAs) != 1 {
		return nil, trace.AccessDenied("expected exactly one certificate authority, received %v", len(validateRequest.CAs))
	}
	remoteCA := validateRequest.CAs[0]

	if err := services.CheckAndSetDefaults(remoteCA); err != nil {
		return nil, trace.Wrap(err)
	}

	if remoteCA.GetType() != types.HostCA {
		return nil, trace.AccessDenied("expected host certificate authority, received CA with type %q", remoteCA.GetType())
	}

	// a host CA shouldn't have a rolemap or roles in the first place
	remoteCA.SetRoleMap(nil)
	remoteCA.SetRoles(nil)

	remoteClusterName := remoteCA.GetClusterName()
	if remoteClusterName != remoteCA.GetName() {
		return nil, trace.AccessDenied("CA name does not match its cluster name")
	}
	if remoteClusterName == localClusterName {
		return nil, trace.AccessDenied("remote cluster has same name as this cluster: %v", localClusterName)
	}

	// ensure the subjects of the CA certs match what the
	// cluster name of this CA is supposed to be
	for _, keyPair := range remoteCA.GetTrustedTLSKeyPairs() {
		cert, err := tlsca.ParseCertificatePEM(keyPair.Cert)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		certClusterName, err := tlsca.ClusterName(cert.Subject)
		if err != nil {
			return nil, trace.AccessDenied("CA certificate subject organization is invalid")
		}
		if certClusterName != remoteClusterName {
			return nil, trace.AccessDenied("the subject organization of a CA certificate does not match the cluster name of the CA")
		}
	}

	remoteCluster, err := types.NewRemoteCluster(remoteClusterName)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	originLabel, ok := tokenLabels[types.OriginLabel]
	if ok && originLabel == types.OriginConfigFile {
		// static tokens have an OriginLabel of OriginConfigFile and we don't want
		// to propegate that to the trusted cluster
		delete(tokenLabels, types.OriginLabel)
	}
	if len(tokenLabels) != 0 {
		meta := remoteCluster.GetMetadata()
		meta.Labels = maps.Clone(tokenLabels)
		remoteCluster.SetMetadata(meta)
	}
	remoteCluster.SetConnectionStatus(teleport.RemoteClusterStatusOffline)

	_, err = a.CreateRemoteClusterInternal(ctx, remoteCluster, []types.CertAuthority{remoteCA})
	if err != nil {
		if trace.IsAlreadyExists(err) {
			// note that we deliberately suppress the AlreadyExists error here as this situation
			// requires admin intervention and the direct caller is prevented by the trusted cluster
			// security model from taking any corrective action.
			return nil, trace.Errorf("leaf cluster name %q conflicts with an existing cluster or ca registered with root cluster %q, if re-joining remove the existing "+types.KindRemoteCluster+" resource from the root, if attempting to update check that the name of your resource matches the root cluster name", remoteClusterName, localClusterName)
		}
		return nil, trace.Wrap(err)
	}

	// export local cluster certificate authority and return it to the cluster
	validateResponse := authclient.ValidateTrustedClusterResponse{}

	validateResponse.CAs, err = getLeafClusterCAs(ctx, a, localClusterName)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// log the local certificate authorities we are sending
	a.logger.DebugContext(ctx, "Sending validate response", "cas", validateResponse.CAs)

	return &validateResponse, nil
}

var caTypes = []types.CertAuthType{types.HostCA, types.UserCA, types.DatabaseCA, types.OpenSSHCA}

// getLeafClusterCAs returns a slice with Cert Authorities that should be returned.
func getLeafClusterCAs(ctx context.Context, srv *Server, domainName string) ([]types.CertAuthority, error) {
	caCerts := make([]types.CertAuthority, 0, len(caTypes))
	for _, caType := range caTypes {
		certAuthority, err := srv.GetCertAuthority(
			ctx,
			types.CertAuthID{Type: caType, ClusterName: domainName},
			false)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		caCerts = append(caCerts, certAuthority)
	}

	return caCerts, nil
}

func (a *Server) validateTrustedClusterToken(ctx context.Context, tokenName string) (map[string]string, error) {
	provisionToken, err := a.ValidateToken(ctx, tokenName)
	if err != nil {
		return nil, trace.AccessDenied("the remote server denied access: invalid cluster token")
	}

	if !provisionToken.GetRoles().Include(types.RoleTrustedCluster) {
		return nil, trace.AccessDenied("role does not match")
	}

	return provisionToken.GetMetadata().Labels, nil
}

func (a *Server) sendValidateRequestToProxy(ctx context.Context, host string, validateRequest *authclient.ValidateTrustedClusterRequest) (*authclient.ValidateTrustedClusterResponse, error) {
	proxyAddr := url.URL{
		Scheme: "https",
		Host:   host,
	}

	opts := []roundtrip.ClientParam{
		roundtrip.SanitizerEnabled(true),
	}

	if a.insecureMode {
		a.logger.WarnContext(ctx, "The setting insecureSkipVerify is used to communicate with proxy. Make sure you intend to run Teleport in insecure mode!")

		// Get the default transport, this allows picking up proxy from the
		// environment.
		defaultTransport, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, trace.BadParameter("invalid transport type %T", http.DefaultTransport)
		}
		// Clone the transport to not modify the global instance.
		tr := defaultTransport.Clone()
		// Disable certificate checking while in debug mode.
		tlsConfig := utils.TLSConfig(a.cipherSuites)
		tlsConfig.InsecureSkipVerify = true
		tr.TLSClientConfig = tlsConfig

		insecureWebClient := &http.Client{
			Transport: tracehttp.NewTransport(tr),
		}
		opts = append(opts, roundtrip.HTTPClient(insecureWebClient))
	}

	// We do not add the version prefix since web api endpoints will
	// contain differing version prefixes.
	clt, err := roundtrip.NewClient(proxyAddr.String(), "" /* version prefix */, opts...)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	validateRequestRaw, err := validateRequest.ToRaw()
	if err != nil {
		return nil, trace.Wrap(err)
	}

	out, err := httplib.ConvertResponse(clt.PostJSON(ctx, clt.Endpoint("webapi", "trustedclusters", "validate"), validateRequestRaw))
	if err != nil {
		return nil, trace.Wrap(err)
	}

	var validateResponseRaw authclient.ValidateTrustedClusterResponseRaw
	err = json.Unmarshal(out.Bytes(), &validateResponseRaw)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	validateResponse, err := validateResponseRaw.ToNative()
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return validateResponse, nil
}

// validateTrustedClusterName validates that the trusted cluster resource name
// matches the cluster name.
func (a *Server) validateTrustedClusterName(ctx context.Context, trustedCluster types.TrustedCluster) error {
	resp, err := webclient.Find(&webclient.Config{
		Context:   ctx,
		ProxyAddr: trustedCluster.GetProxyAddress(),
		Insecure:  a.insecureMode,
	})
	if err != nil {
		return trace.Wrap(err)
	}
	if trustedCluster.GetName() != resp.ClusterName {
		return trace.BadParameter("trusted cluster resource name must be the same as the remote cluster name. got: %q",
			trustedCluster.GetName())
	}
	return nil
}

// createReverseTunnel will create a services.ReverseTunnel givenin the
// services.TrustedCluster resource.
func (a *Server) createReverseTunnel(ctx context.Context, t types.TrustedCluster) error {
	reverseTunnel, err := types.NewReverseTunnel(
		t.GetName(),
		[]string{t.GetReverseTunnelAddress()},
	)
	if err != nil {
		return trace.Wrap(err)
	}
	_, err = a.UpsertReverseTunnel(ctx, reverseTunnel)
	return trace.Wrap(err)
}

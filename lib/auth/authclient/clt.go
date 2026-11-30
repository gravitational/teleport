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

package authclient

import (
	"context"
	"errors"
	"iter"
	"net"
	"net/url"
	"time"

	gogotypes "github.com/gogo/protobuf/types"
	"github.com/gravitational/roundtrip"
	"github.com/gravitational/trace"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc"

	"github.com/gravitational/teleport/api/client"
	"github.com/gravitational/teleport/api/client/crownjewel"
	"github.com/gravitational/teleport/api/client/databaseobject"
	"github.com/gravitational/teleport/api/client/dynamicwindows"
	"github.com/gravitational/teleport/api/client/externalauditstorage"
	"github.com/gravitational/teleport/api/client/gitserver"
	"github.com/gravitational/teleport/api/client/linuxdesktop"
	"github.com/gravitational/teleport/api/client/proto"
	"github.com/gravitational/teleport/api/client/secreport"
	"github.com/gravitational/teleport/api/client/usertask"
	apidefaults "github.com/gravitational/teleport/api/defaults"
	accessgraphsecretsv1pb "github.com/gravitational/teleport/api/gen/proto/go/teleport/accessgraph/v1"
	appv1pb "github.com/gravitational/teleport/api/gen/proto/go/teleport/app/v1"
	auditlogpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/auditlog/v1"
	beamsv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/beams/v1"
	clientiprestrictionv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/clientiprestriction/v1"
	clusterconfigpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/clusterconfig/v1"
	dbobjectimportrulev1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/dbobjectimportrule/v1"
	delegationv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/delegation/v1"
	devicepb "github.com/gravitational/teleport/api/gen/proto/go/teleport/devicetrust/v1"
	integrationv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/integration/v1"
	inventoryv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/inventory/v1"
	linuxdesktopv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/linuxdesktop/v1"
	loginrulepb "github.com/gravitational/teleport/api/gen/proto/go/teleport/loginrule/v1"
	machineidv1pb "github.com/gravitational/teleport/api/gen/proto/go/teleport/machineid/v1"
	mfav1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/mfa/v1"
	mfav2 "github.com/gravitational/teleport/api/gen/proto/go/teleport/mfa/v2"
	notificationsv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/notifications/v1"
	pluginspb "github.com/gravitational/teleport/api/gen/proto/go/teleport/plugins/v1"
	recordingmetadatav1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/recordingmetadata/v1"
	resourceusagepb "github.com/gravitational/teleport/api/gen/proto/go/teleport/resourceusage/v1"
	samlidppb "github.com/gravitational/teleport/api/gen/proto/go/teleport/samlidp/v1"
	sessionsearchv1pb "github.com/gravitational/teleport/api/gen/proto/go/teleport/sessionsearch/v1"
	stableunixusersv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/stableunixusers/v1"
	summarizerv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/summarizer/v1"
	trustpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/trust/v1"
	usercredpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/userexternalcredentials/v1"
	userspb "github.com/gravitational/teleport/api/gen/proto/go/teleport/users/v1"
	"github.com/gravitational/teleport/api/gen/proto/go/teleport/vnet/v1"
	workloadidentityv1pb "github.com/gravitational/teleport/api/gen/proto/go/teleport/workloadidentity/v1"
	userpreferencesv1 "github.com/gravitational/teleport/api/gen/proto/go/userpreferences/v1"
	"github.com/gravitational/teleport/api/mfa"
	"github.com/gravitational/teleport/api/types"
	apievents "github.com/gravitational/teleport/api/types/events"
	"github.com/gravitational/teleport/api/types/wrappers"
	"github.com/gravitational/teleport/api/utils/keys/hardwarekey"
	accessgraphstatsv1 "github.com/gravitational/teleport/gen/proto/go/accessgraph/v1"
	accessgraphv1 "github.com/gravitational/teleport/gen/proto/go/accessgraph/v1alpha"
	"github.com/gravitational/teleport/lib/agentusage"
	wantypes "github.com/gravitational/teleport/lib/auth/webauthntypes"
	"github.com/gravitational/teleport/lib/defaults"
	"github.com/gravitational/teleport/lib/events"
	"github.com/gravitational/teleport/lib/services"
	"github.com/gravitational/teleport/lib/session"
	"github.com/gravitational/teleport/lib/utils"
)

const (
	// CurrentVersion is a current API version
	CurrentVersion = types.V2

	// MissingNamespaceError indicates that the client failed to
	// provide the namespace in the request.
	MissingNamespaceError = "missing required parameter: namespace"
)

var (
	// ErrNoMFADevices is returned when an MFA ceremony is performed without possible devices to
	// complete the challenge with.
	ErrNoMFADevices = &trace.AccessDeniedError{
		Message: "Multi-factor authentication (MFA) is required to access this resource but the current user has no supported MFA devices enrolled; see Account Settings in the Web UI or use 'tsh mfa add' to register an MFA device",
	}
	// InvalidUserPassError is the error for when either the provided username or
	// password is incorrect.
	InvalidUserPassError = &trace.AccessDeniedError{Message: "invalid username or password"}
	// InvalidUserPass2FError is the error for when either the provided username,
	// password, or second factor is incorrect.
	InvalidUserPass2FError = &trace.AccessDeniedError{Message: "invalid username, password or second factor"}
)

// IsInvalidLocalCredentialError checks if an error resulted from an incorrect username,
// password, or second factor.
func IsInvalidLocalCredentialError(err error) bool {
	return errors.Is(err, InvalidUserPassError) || errors.Is(err, InvalidUserPass2FError)
}

// APIClient is aliased here so that it can be embedded in Client.
type APIClient = client.Client

// Client is the Auth API client. It works by connecting to auth servers
// via gRPC and HTTP.
//
// When Teleport servers connect to auth API, they usually establish an SSH
// tunnel first, and then do HTTP-over-SSH. This client is wrapped by auth.TunClient
// in lib/auth/tun.go
//
// NOTE: This client is being deprecated in favor of the gRPC Client in
// teleport/api/client. This Client should only be used internally, or for
// functionality that hasn't been ported to the new client yet.
type Client struct {
	// APIClient is used to make gRPC requests to the server
	*APIClient
	// HTTPClient is used to make http requests to the server
	*HTTPClient
}

// Make sure Client implements all the necessary methods.
var _ ClientI = &Client{}

// NewClient creates a new API client with a connection to a Teleport server.
//
// The client will use the first credentials and the given dialer. If
// no dialer is given, the first address will be used. This address must
// be an auth server address.
//
// NOTE: This client is being deprecated in favor of the gRPC Client in
// teleport/api/client. This Client should only be used internally, or for
// functionality that hasn't been ported to the new client yet.
func NewClient(cfg client.Config, params ...roundtrip.ClientParam) (*Client, error) {
	cfg.DialInBackground = true

	cfg.CircuitBreakerConfig.TrippedErrorMessage = "Unable to communicate with the Teleport Auth Service"

	cfg.DialOpts = append(cfg.DialOpts,
		grpc.WithChainUnaryInterceptor(agentusage.UnaryClientInterceptor()),
		grpc.WithChainStreamInterceptor(agentusage.StreamClientInterceptor()),
	)

	if err := cfg.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	apiClient, err := client.New(cfg.Context, cfg)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	// apiClient configures the tls.Config, so we clone it and reuse it for http.
	httpTLS := apiClient.Config().Clone()
	httpDialer := cfg.Dialer
	if httpDialer == nil {
		if len(cfg.Addrs) == 0 {
			return nil, trace.BadParameter("no addresses to dial")
		}
		httpDialer = client.ContextDialerFunc(func(ctx context.Context, network, _ string) (conn net.Conn, err error) {
			for _, addr := range cfg.Addrs {
				contextDialer := client.NewDialer(cfg.Context, cfg.KeepAlivePeriod, cfg.DialTimeout,
					client.WithInsecureSkipVerify(cfg.InsecureAddressDiscovery),
					client.WithALPNConnUpgrade(cfg.ALPNConnUpgradeRequired),
					client.WithPROXYHeaderGetter(cfg.PROXYHeaderGetter),
				)
				conn, err = contextDialer.DialContext(ctx, network, addr)
				if err == nil {
					return conn, nil
				}
			}
			// not wrapping on purpose to preserve the original error
			return nil, err
		})
	}
	httpClientCfg := &HTTPClientConfig{
		TLS:                        httpTLS,
		Dialer:                     httpDialer,
		ALPNSNIAuthDialClusterName: cfg.ALPNSNIAuthDialClusterName,
		// we are ok with the HTTP client using a separate circuit breaker with
		// the same configuration, since there's so few auth API calls using
		// HTTP and most of them are used by the Proxy, which is going to have a
		// no-op circuit breaker to begin with
		CircuitBreakerConfig: cfg.CircuitBreakerConfig,
	}
	httpClient, err := NewHTTPClient(httpClientCfg, params...)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	return &Client{
		APIClient:  apiClient,
		HTTPClient: httpClient,
	}, nil
}

func (c *Client) Close() error {
	c.HTTPClient.Close()
	return c.APIClient.Close()
}

// notImplementedMessage is the message to return for endpoints that are not
// implemented. This is due to how service interfaces are used with Teleport.
const notImplementedMessage = "not implemented: can only be called by auth locally"

// CreateAuthPreference not implemented: can only be called locally.
func (c *Client) CreateAuthPreference(context.Context, types.AuthPreference) (types.AuthPreference, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// CreateSessionRecordingConfig not implemented: can only be called locally.
func (c *Client) CreateSessionRecordingConfig(context.Context, types.SessionRecordingConfig) (types.SessionRecordingConfig, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// CreateClusterAuditConfig not implemented: can only be called locally.
func (c *Client) CreateClusterAuditConfig(context.Context, types.ClusterAuditConfig) (types.ClusterAuditConfig, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

func (c *Client) UpdateClusterAuditConfig(context.Context, types.ClusterAuditConfig) (types.ClusterAuditConfig, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

func (c *Client) UpsertClusterAuditConfig(context.Context, types.ClusterAuditConfig) (types.ClusterAuditConfig, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

func (c *Client) CreateClusterNetworkingConfig(context.Context, types.ClusterNetworkingConfig) (types.ClusterNetworkingConfig, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// CreateCertAuthority not implemented: can only be called locally.
func (c *Client) CreateCertAuthority(ctx context.Context, ca types.CertAuthority) error {
	return trace.NotImplemented(notImplementedMessage)
}

// UpsertCertAuthority updates or inserts new cert authority
func (c *Client) UpsertCertAuthority(ctx context.Context, ca types.CertAuthority) error {
	if err := services.ValidateCertAuthority(ca); err != nil {
		return trace.Wrap(err)
	}

	_, err := c.APIClient.UpsertCertAuthority(ctx, ca)
	return trace.Wrap(err)
}

// CompareAndSwapCertAuthority updates existing cert authority if the existing cert authority
// value matches the value stored in the backend.
func (c *Client) CompareAndSwapCertAuthority(new, existing types.CertAuthority) error {
	return trace.BadParameter("this function is not supported on the client")
}

// GetCertAuthorities returns a list of certificate authorities
func (c *Client) GetCertAuthorities(ctx context.Context, caType types.CertAuthType, loadKeys bool) ([]types.CertAuthority, error) {
	if err := caType.Check(); err != nil {
		return nil, trace.Wrap(err)
	}

	cas, err := c.APIClient.GetCertAuthorities(ctx, caType, loadKeys)
	return cas, trace.Wrap(err)
}

// GetCertAuthority returns certificate authority by given id. Parameter loadSigningKeys
// controls if signing keys are loaded
func (c *Client) GetCertAuthority(ctx context.Context, id types.CertAuthID, loadSigningKeys bool) (types.CertAuthority, error) {
	if err := id.Check(); err != nil {
		return nil, trace.Wrap(err)
	}

	ca, err := c.APIClient.GetCertAuthority(ctx, id, loadSigningKeys)
	return ca, trace.Wrap(err)
}

// DeleteCertAuthority deletes cert authority by ID
func (c *Client) DeleteCertAuthority(ctx context.Context, id types.CertAuthID) error {
	if err := id.Check(); err != nil {
		return trace.Wrap(err)
	}

	err := c.APIClient.DeleteCertAuthority(ctx, id)
	return trace.Wrap(err)
}

// ActivateCertAuthority not implemented: can only be called locally.
func (c *Client) ActivateCertAuthority(id types.CertAuthID) error {
	return trace.NotImplemented(notImplementedMessage)
}

// DeactivateCertAuthority not implemented: can only be called locally.
func (c *Client) DeactivateCertAuthority(id types.CertAuthID) error {
	return trace.NotImplemented(notImplementedMessage)
}

// UpdateUserCARoleMap not implemented: can only be called locally.
func (c *Client) UpdateUserCARoleMap(ctx context.Context, name string, roleMap types.RoleMap, activated bool) error {
	return trace.NotImplemented(notImplementedMessage)
}

// KeepAliveServer not implemented: can only be called locally.
func (c *Client) KeepAliveServer(ctx context.Context, keepAlive types.KeepAlive) error {
	return trace.BadParameter("not implemented, use StreamKeepAlives instead")
}

// GetReverseTunnel not implemented: can only be called locally.
func (c *Client) GetReverseTunnel(ctx context.Context, name string) (types.ReverseTunnel, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// PatchToken not implemented: can only be called locally
func (c *Client) PatchToken(
	ctx context.Context,
	token string,
	updateFn func(types.ProvisionToken) (types.ProvisionToken, error),
) (types.ProvisionToken, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// AddUserLoginAttempt logs user login attempt
func (c *Client) AddUserLoginAttempt(user string, attempt services.LoginAttempt, ttl time.Duration) error {
	panic("not implemented")
}

// GetUserLoginAttempts returns user login attempts
func (c *Client) GetUserLoginAttempts(user string) ([]services.LoginAttempt, error) {
	panic("not implemented")
}

// DeleteAuthServer not implemented: can only be called locally.
func (c *Client) DeleteAuthServer(name string) error {
	return trace.NotImplemented(notImplementedMessage)
}

// UpdateAndSwapUser not implemented: can only be called locally.
func (c *Client) UpdateAndSwapUser(ctx context.Context, user string, withSecrets bool, fn func(types.User) (bool, error)) (types.User, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// CompareAndSwapUser not implemented: can only be called locally
func (c *Client) CompareAndSwapUser(ctx context.Context, new, expected types.User) error {
	return trace.NotImplemented(notImplementedMessage)
}

// StreamSessionEvents streams all events from a given session recording. An error is returned on the first
// channel if one is encountered. Otherwise the event channel is closed when the stream ends.
// The event channel is not closed on error to prevent race conditions in downstream select statements.
func (c *Client) StreamSessionEvents(ctx context.Context, sessionID session.ID, startIndex int64) (chan apievents.AuditEvent, chan error) {
	return c.APIClient.StreamSessionEvents(ctx, string(sessionID), startIndex)
}

// SearchEvents allows searching for audit events with pagination support.
func (c *Client) SearchEvents(ctx context.Context, req events.SearchEventsRequest) ([]apievents.AuditEvent, string, error) {
	events, lastKey, err := c.APIClient.SearchEvents(ctx, req.From, req.To, apidefaults.Namespace, req.EventTypes, req.Limit, req.Order, req.StartKey, req.Search)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}

	return events, lastKey, nil
}

// SearchSessionEvents returns session related events to find completed sessions.
func (c *Client) SearchSessionEvents(ctx context.Context, req events.SearchSessionEventsRequest) ([]apievents.AuditEvent, string, error) {
	events, lastKey, err := c.APIClient.SearchSessionEvents(ctx, req.From, req.To, req.Limit, req.Order, req.StartKey, req.EventTypes)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}

	return events, lastKey, nil
}

// SearchUnstructuredEvents allows searching for audit events with pagination support and returns unstructured events.
func (c *Client) SearchUnstructuredEvents(ctx context.Context, req events.SearchEventsRequest) ([]*auditlogpb.EventUnstructured, string, error) {
	events, lastKey, err := c.APIClient.SearchUnstructuredEvents(
		ctx,
		req.From,
		req.To,
		apidefaults.Namespace,
		req.EventTypes,
		req.Limit,
		req.Order,
		req.StartKey,
	)
	if err != nil {
		return nil, "", trace.Wrap(err)
	}
	return events, lastKey, nil
}

// UpsertClusterName not implemented: can only be called locally.
func (c *Client) UpsertClusterName(cn types.ClusterName) error {
	return trace.NotImplemented(notImplementedMessage)
}

// DeleteClusterName not implemented: can only be called locally.
func (c *Client) DeleteClusterName() error {
	return trace.NotImplemented(notImplementedMessage)
}

// CreateRemoteCluster not implemented: can only be called locally.
func (c *Client) CreateRemoteCluster(ctx context.Context, rc types.RemoteCluster) (types.RemoteCluster, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// PatchRemoteCluster not implemented: can only be called locally.
func (c *Client) PatchRemoteCluster(ctx context.Context, name string, updateFn func(rc types.RemoteCluster) (types.RemoteCluster, error)) (types.RemoteCluster, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

const (
	// UserTokenTypeResetPasswordInvite is a token type used for the UI invite flow that
	// allows users to change their password and set second factor (if enabled).
	UserTokenTypeResetPasswordInvite = "invite"
	// UserTokenTypeResetPassword is a token type used for the UI flow where user
	// re-sets their password and second factor (if enabled).
	UserTokenTypeResetPassword = "password"
	// UserTokenTypeRecoveryStart describes a recovery token issued to users who
	// successfully verified their recovery code.
	UserTokenTypeRecoveryStart = "recovery_start"
	// UserTokenTypeRecoveryApproved describes a recovery token issued to users who
	// successfully verified their second auth credential (either password or a second factor) and
	// can now start changing their password or add a new second factor device.
	// This token is also used to allow users to delete exisiting second factor devices
	// and retrieve their new set of recovery codes as part of the recovery flow.
	UserTokenTypeRecoveryApproved = "recovery_approved"
	// UserTokenTypePrivilege describes a token type that grants access to a privileged action
	// that requires users to re-authenticate with their second factor while looged in. This
	// token is issued to users who has successfully re-authenticated.
	UserTokenTypePrivilege = "privilege"
	// UserTokenTypePrivilegeException describes a token type that allowed a user to bypass
	// second factor re-authentication which in other cases would be required eg:
	// allowing user to add a mfa device if they don't have any registered.
	UserTokenTypePrivilegeException = "privilege_exception"

	// userTokenTypePrivilegeOTP is used to hold OTP data during (otherwise)
	// token-less registrations.
	// This kind of token is an internal artifact of Teleport and should only be
	// allowed for OTP device registrations.
	userTokenTypePrivilegeOTP = "privilege_otp"
)

// CreateUserTokenRequest is a request to create a new user token.
type CreateUserTokenRequest struct {
	// Name is the user name for token.
	Name string `json:"name"`
	// TTL specifies how long the generated token is valid for.
	TTL time.Duration `json:"ttl"`
	// Type is the token type.
	Type string `json:"type"`
}

// CheckAndSetDefaults checks and sets the defaults.
func (r *CreateUserTokenRequest) CheckAndSetDefaults() error {
	if r.Name == "" {
		return trace.BadParameter("user name can't be empty")
	}

	if r.TTL < 0 {
		return trace.BadParameter("TTL can't be negative")
	}

	if r.Type == "" {
		r.Type = UserTokenTypeResetPassword
	}

	switch r.Type {
	case UserTokenTypeResetPasswordInvite:
		if r.TTL == 0 {
			r.TTL = defaults.SignupTokenTTL
		}

		if r.TTL > defaults.MaxSignupTokenTTL {
			return trace.BadParameter(
				"failed to create user token for reset password invite: maximum token TTL is %v hours",
				defaults.MaxSignupTokenTTL)
		}

	case UserTokenTypeResetPassword:
		if r.TTL == 0 {
			r.TTL = defaults.ChangePasswordTokenTTL
		}

		if r.TTL > defaults.MaxChangePasswordTokenTTL {
			return trace.BadParameter(
				"failed to create user token for reset password: maximum token TTL is %v hours",
				defaults.MaxChangePasswordTokenTTL)
		}

	case UserTokenTypeRecoveryStart:
		r.TTL = defaults.RecoveryStartTokenTTL

	case UserTokenTypeRecoveryApproved:
		r.TTL = defaults.RecoveryApprovedTokenTTL

	case UserTokenTypePrivilege, UserTokenTypePrivilegeException, userTokenTypePrivilegeOTP:
		r.TTL = defaults.PrivilegeTokenTTL

	default:
		return trace.BadParameter("unknown user token request type(%v)", r.Type)
	}

	return nil
}

// CreateResetPasswordToken creates reset password token
func (c *Client) CreateResetPasswordToken(ctx context.Context, req CreateUserTokenRequest) (types.UserToken, error) {
	//nolint:staticcheck // SA1019
	return c.APIClient.CreateResetPasswordToken(ctx, &proto.CreateResetPasswordTokenRequest{
		Name: req.Name,
		TTL:  proto.Duration(req.TTL),
		Type: req.Type,
	})
}

// GetDatabaseServers returns all registered database proxy servers.
func (c *Client) GetDatabaseServers(ctx context.Context, namespace string, opts ...services.MarshalOption) ([]types.DatabaseServer, error) {
	return c.APIClient.GetDatabaseServers(ctx, namespace)
}

// UpsertSnowflakeSession not implemented: can only be called locally.
func (c *Client) UpsertSnowflakeSession(_ context.Context, _ types.WebSession) error {
	return trace.NotImplemented(notImplementedMessage)
}

// ResumeAuditStream resumes existing audit stream.
func (c *Client) ResumeAuditStream(ctx context.Context, sid session.ID, uploadID string) (apievents.Stream, error) {
	return c.APIClient.ResumeAuditStream(ctx, string(sid), uploadID)
}

// CreateAuditStream creates new audit stream.
func (c *Client) CreateAuditStream(ctx context.Context, sid session.ID) (apievents.Stream, error) {
	return c.APIClient.CreateAuditStream(ctx, string(sid))
}

// GetClusterAuditConfig gets cluster audit configuration.
func (c *Client) GetClusterAuditConfig(ctx context.Context) (types.ClusterAuditConfig, error) {
	return c.APIClient.GetClusterAuditConfig(ctx)
}

// GetClusterNetworkingConfig gets cluster networking configuration.
func (c *Client) GetClusterNetworkingConfig(ctx context.Context) (types.ClusterNetworkingConfig, error) {
	return c.APIClient.GetClusterNetworkingConfig(ctx)
}

// GetSessionRecordingConfig gets session recording configuration.
func (c *Client) GetSessionRecordingConfig(ctx context.Context) (types.SessionRecordingConfig, error) {
	return c.APIClient.GetSessionRecordingConfig(ctx)
}

// GenerateCertAuthorityCRL generates an empty CRL for a CA.
func (c *Client) GenerateCertAuthorityCRL(ctx context.Context, caType types.CertAuthType) ([]byte, error) {
	resp, err := c.APIClient.GenerateCertAuthorityCRL(ctx, &proto.CertAuthorityRequest{Type: caType})
	if err != nil {
		return nil, trace.Wrap(err)
	}
	return resp.CRL, nil
}

// DeleteClusterNetworkingConfig not implemented: can only be called locally.
func (c *Client) DeleteClusterNetworkingConfig(ctx context.Context) error {
	return trace.NotImplemented(notImplementedMessage)
}

// DeleteSessionRecordingConfig not implemented: can only be called locally.
func (c *Client) DeleteSessionRecordingConfig(ctx context.Context) error {
	return trace.NotImplemented(notImplementedMessage)
}

// DeleteAuthPreference not implemented: can only be called locally.
func (c *Client) DeleteAuthPreference(context.Context) error {
	return trace.NotImplemented(notImplementedMessage)
}

// SetClusterAuditConfig not implemented: can only be called locally.
func (c *Client) SetClusterAuditConfig(ctx context.Context, auditConfig types.ClusterAuditConfig) error {
	return trace.NotImplemented(notImplementedMessage)
}

// DeleteClusterAuditConfig not implemented: can only be called locally.
func (c *Client) DeleteClusterAuditConfig(ctx context.Context) error {
	return trace.NotImplemented(notImplementedMessage)
}

func (c *Client) UpdatePresence(ctx context.Context, _, _, _ string) error {
	return trace.NotImplemented(notImplementedMessage)
}

func (c *Client) GetLicense(ctx context.Context) (string, error) {
	return c.APIClient.GetLicense(ctx)
}

func (c *Client) ListReleases(ctx context.Context) ([]*types.Release, error) {
	return c.APIClient.ListReleases(ctx, &proto.ListReleasesRequest{})
}

func (c *Client) OktaClient() services.Okta {
	return c.APIClient.OktaClient()
}

func (c *Client) SCIMClient() services.SCIM {
	return c.APIClient.SCIMClient()
}

// SecReportsClient returns a client for security reports.
func (c *Client) SecReportsClient() *secreport.Client {
	return c.APIClient.SecReportsClient()
}

func (c *Client) AccessListClient() services.AccessLists {
	return c.APIClient.AccessListClient()
}

// AccessMonitoringRuleClient returns the access monitoring rules client.
func (c *Client) AccessMonitoringRuleClient() services.AccessMonitoringRules {
	return c.APIClient.AccessMonitoringRulesClient()
}

// ClientIPRestrictionClient returns the client IP restriction client.
func (c *Client) ClientIPRestrictionClient() clientiprestrictionv1.ClientIPRestrictionServiceClient {
	return c.APIClient.ClientIPRestrictionClient()
}

// MCPOAuthClientSecretClient returns the MCP OAuth client secret client.
func (c *Client) MCPOAuthClientSecretClient() appv1pb.MCPOAuthClientSecretServiceClient {
	return c.APIClient.MCPOAuthClientSecretClient()
}

func (c *Client) ExternalAuditStorageClient() *externalauditstorage.Client {
	return c.APIClient.ExternalAuditStorageClient()
}

func (c *Client) UserLoginStateClient() services.UserLoginStates {
	return c.APIClient.UserLoginStateClient()
}

// ResourceStatsClient returns the authenticated read-only statistics relay.
func (c *Client) ResourceStatsClient() accessgraphstatsv1.SessionRecordingServiceClient {
	return accessgraphstatsv1.NewSessionRecordingServiceClient(c.APIClient.GetConnection())
}

func (c *Client) AccessGraphClient() accessgraphv1.AccessGraphServiceClient {
	return accessgraphv1.NewAccessGraphServiceClient(c.APIClient.GetConnection())
}

func (c *Client) AccessGraphSecretsScannerClient() accessgraphsecretsv1pb.SecretsScannerServiceClient {
	return accessgraphsecretsv1pb.NewSecretsScannerServiceClient(c.APIClient.GetConnection())
}

func (c *Client) IntegrationAWSOIDCClient() integrationv1.AWSOIDCServiceClient {
	return integrationv1.NewAWSOIDCServiceClient(c.APIClient.GetConnection())
}

func (c *Client) IntegrationAWSRolesAnywhereClient() integrationv1.AWSRolesAnywhereServiceClient {
	return integrationv1.NewAWSRolesAnywhereServiceClient(c.APIClient.GetConnection())
}

// GetIntegration returns the specified scoped or unscoped integration. It shadows the embedded api
// client's name-based GetIntegration, which only resolves unscoped integrations and stays for
// external callers of the api module.
func (c *Client) GetIntegration(ctx context.Context, req *integrationv1.GetIntegrationRequest) (types.Integration, error) {
	return c.APIClient.GetIntegrationV2(ctx, req)
}

// ListIntegrations returns a page of integrations respecting scope filters. It shadows the embedded
// api client's unscoped-only ListIntegrations.
func (c *Client) ListIntegrations(ctx context.Context, req *integrationv1.ListIntegrationsRequest) ([]types.Integration, string, error) {
	return c.APIClient.ListIntegrationsV2(ctx, req)
}

// DeleteIntegration removes the specified scoped or unscoped integration. It shadows the embedded
// api client's name-based DeleteIntegration.
func (c *Client) DeleteIntegration(ctx context.Context, req *integrationv1.DeleteIntegrationRequest) error {
	return c.APIClient.DeleteIntegrationV2(ctx, req)
}

// GenerateAWSOIDCToken generates a token to be used to execute an AWS OIDC Integration action.
func (c *Client) GenerateAWSOIDCToken(ctx context.Context, req *integrationv1.GenerateAWSOIDCTokenRequest) (string, error) {
	return c.APIClient.GenerateAWSOIDCTokenV2(ctx, req)
}

// UserTasksClient returns a client for managing User Task resources.
func (c *Client) UserTasksClient() services.UserTasks {
	return c.APIClient.UserTasksServiceClient()
}

func (c *Client) NotificationServiceClient() notificationsv1.NotificationServiceClient {
	return notificationsv1.NewNotificationServiceClient(c.APIClient.GetConnection())
}

// MFAServiceClient returns a client for the MFA v1 service.
//
// Deprecated: Use MFAServiceClientV2 for new code.
func (c *Client) MFAServiceClient() mfav1.MFAServiceClient { //nolint:staticcheck // TODO(danielashare): Remove once all clients have migrated to MFAServiceClientV2.
	return mfav1.NewMFAServiceClient(c.APIClient.GetConnection())
}

// MFAServiceClientV2 returns a client for the MFA v2 service.
func (c *Client) MFAServiceClientV2() mfav2.MFAServiceClient {
	return mfav2.NewMFAServiceClient(c.APIClient.GetConnection())
}

// DatabaseObjectsClient returns a client for managing the DatabaseObject resource.
func (c *Client) DatabaseObjectsClient() *databaseobject.Client {
	return databaseobject.NewClient(c.APIClient.DatabaseObjectClient())
}

// DiscoveryConfigClient returns a client for managing the DiscoveryConfig resource.
func (c *Client) DiscoveryConfigClient() services.DiscoveryConfigWithStatusUpdater {
	return c.APIClient.DiscoveryConfigClient()
}

// CrownJewelsClient returns a client for managing Crown Jewel resources.
func (c *Client) CrownJewelsClient() services.CrownJewels {
	return c.APIClient.CrownJewelServiceClient()
}

// DeleteStaticTokens deletes static tokens
func (c *Client) DeleteStaticTokens() error {
	return trace.NotImplemented(notImplementedMessage)
}

// GetStaticTokens returns a list of static register tokens
func (c *Client) GetStaticTokens(ctx context.Context) (types.StaticTokens, error) {
	return c.APIClient.GetStaticTokens(ctx)
}

// SetStaticTokens sets a list of static register tokens
func (c *Client) SetStaticTokens(st types.StaticTokens) error {
	return trace.NotImplemented(notImplementedMessage)
}

// ScopedRoleReader returns a read-only scoped role client. Having this method lets us reduce the surface
// are of the scoped access API available in agent access points to only what is necessary.
func (c *Client) ScopedRoleReader() services.ScopedRoleReader {
	return c.APIClient.ScopedAccessServiceClient()
}

// UpsertUserNotificationState creates or updates a user notification state which records whether the user has clicked on or dismissed a notification.
func (c *Client) UpsertUserNotificationState(ctx context.Context, username string, uns *notificationsv1.UserNotificationState) (*notificationsv1.UserNotificationState, error) {
	return c.APIClient.UpsertUserNotificationState(ctx, notificationsv1.UpsertUserNotificationStateRequest_builder{
		Username:              username,
		UserNotificationState: uns,
	}.Build())
}

// UpsertUserLastSeenNotification creates or updates a user's last seen notification item.
func (c *Client) UpsertUserLastSeenNotification(ctx context.Context, username string, ulsn *notificationsv1.UserLastSeenNotification) (*notificationsv1.UserLastSeenNotification, error) {
	return c.APIClient.UpsertUserLastSeenNotification(ctx, notificationsv1.UpsertUserLastSeenNotificationRequest_builder{
		Username:                 username,
		UserLastSeenNotification: ulsn,
	}.Build())
}

// CreateGlobalNotification creates a global notification.
func (c *Client) CreateGlobalNotification(ctx context.Context, gn *notificationsv1.GlobalNotification) (*notificationsv1.GlobalNotification, error) {
	rsp, err := c.APIClient.CreateGlobalNotification(ctx, notificationsv1.CreateGlobalNotificationRequest_builder{
		GlobalNotification: gn,
	}.Build())
	return rsp, trace.Wrap(err)
}

// CreateUserNotification creates a user-specific notification.
func (c *Client) CreateUserNotification(ctx context.Context, notification *notificationsv1.Notification) (*notificationsv1.Notification, error) {
	rsp, err := c.APIClient.CreateUserNotification(ctx, notificationsv1.CreateUserNotificationRequest_builder{
		Notification: notification,
	}.Build())
	return rsp, trace.Wrap(err)
}

// DeleteGlobalNotification deletes a global notification.
func (c *Client) DeleteGlobalNotification(ctx context.Context, notificationId string) error {
	err := c.APIClient.DeleteGlobalNotification(ctx, notificationsv1.DeleteGlobalNotificationRequest_builder{
		NotificationId: notificationId,
	}.Build())
	return trace.Wrap(err)
}

// DeleteUserNotification not implemented: can only be called locally.
func (c *Client) DeleteUserNotification(ctx context.Context, username string, notificationId string) error {
	err := c.APIClient.DeleteUserNotification(ctx, notificationsv1.DeleteUserNotificationRequest_builder{
		Username:       username,
		NotificationId: notificationId,
	}.Build())
	return trace.Wrap(err)
}

// DeleteUserLastSeenNotification not implemented: can only be called locally.
func (c *Client) DeleteUserLastSeenNotification(ctx context.Context, username string) error {
	return trace.NotImplemented(notImplementedMessage)
}

// DeleteUserNotificationState not implemented: can only be called locally.
func (c *Client) DeleteUserNotificationState(ctx context.Context, username string, notificationId string) error {
	return trace.NotImplemented(notImplementedMessage)
}

// GetUserLastSeenNotification not implemented: can only be called locally.
func (c *Client) GetUserLastSeenNotification(ctx context.Context, username string) (*notificationsv1.UserLastSeenNotification, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// ListGlobalNotifications not implemented: can only be called locally.
func (c *Client) ListGlobalNotifications(ctx context.Context, pageSize int, startKey string) ([]*notificationsv1.GlobalNotification, string, error) {
	return nil, "", trace.NotImplemented(notImplementedMessage)
}

// ListUserNotifications not implemented: can only be called locally.
func (c *Client) ListUserNotifications(ctx context.Context, pageSize int, startKey string) ([]*notificationsv1.Notification, string, error) {
	return nil, "", trace.NotImplemented(notImplementedMessage)
}

// ListUserNotificationStates not implemented: can only be called locally.
func (c *Client) ListUserNotificationStates(ctx context.Context, username string, pageSize int, nextToken string) ([]*notificationsv1.UserNotificationState, string, error) {
	return nil, "", trace.NotImplemented(notImplementedMessage)
}

// UpsertGlobalNotification not implemented: can only be called locally.
func (c *Client) UpsertGlobalNotification(ctx context.Context, globalNotification *notificationsv1.GlobalNotification) (*notificationsv1.GlobalNotification, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// UpsertUserNotification not implemented: can only be called locally.
func (c *Client) UpsertUserNotification(ctx context.Context, notification *notificationsv1.Notification) (*notificationsv1.Notification, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// ListUserNotificationStatesForAllUsers not implemented: can only be called locally.
func (c *Client) ListNotificationStatesForAllUsers(ctx context.Context, pageSize int, nextToken string) ([]*notificationsv1.UserNotificationState, string, error) {
	return nil, "", trace.NotImplemented(notImplementedMessage)
}

// CreateUniqueNotificationIdentifier not implemented: can only be called locally.
func (c *Client) CreateUniqueNotificationIdentifier(ctx context.Context, prefix string, identifier string) (*notificationsv1.UniqueNotificationIdentifier, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// GetUniqueNotificationIdentifier not implemented: can only be called locally.
func (c *Client) GetUniqueNotificationIdentifier(ctx context.Context, prefix string, identifier string) (*notificationsv1.UniqueNotificationIdentifier, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// DeleteUniqueNotificationIdentifier not implemented: can only be called locally.
func (c *Client) DeleteUniqueNotificationIdentifier(ctx context.Context, prefix string, identifier string) error {
	return trace.NotImplemented(notImplementedMessage)
}

// ListUniqueNotificationIdentifiersForPrefix not implemented: can only be called locally.
func (c *Client) ListUniqueNotificationIdentifiersForPrefix(ctx context.Context, prefix string, pageSize int, startKey string) ([]*notificationsv1.UniqueNotificationIdentifier, string, error) {
	return nil, "", trace.NotImplemented(notImplementedMessage)
}

// GetAccessGraphSettings gets the access graph settings from the backend.
func (c *Client) GetAccessGraphSettings(context.Context) (*clusterconfigpb.AccessGraphSettings, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// CreateAccessGraphSettings creates the access graph settings in the backend.
func (c *Client) CreateAccessGraphSettings(context.Context, *clusterconfigpb.AccessGraphSettings) (*clusterconfigpb.AccessGraphSettings, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// UpdateAccessGraphSettings updates the access graph settings in the backend.
func (c *Client) UpdateAccessGraphSettings(context.Context, *clusterconfigpb.AccessGraphSettings) (*clusterconfigpb.AccessGraphSettings, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// UpsertAccessGraphSettings creates or updates the access graph settings in the backend.
func (c *Client) UpsertAccessGraphSettings(context.Context, *clusterconfigpb.AccessGraphSettings) (*clusterconfigpb.AccessGraphSettings, error) {
	return nil, trace.NotImplemented(notImplementedMessage)
}

// DeleteAccessGraphSettings deletes the access graph settings from the backend.
func (c *Client) DeleteAccessGraphSettings(context.Context) error {
	return trace.NotImplemented(notImplementedMessage)
}

// UpsertAuthServer is used by auth servers to report their presence.
func (c *Client) UpsertAuthServer(ctx context.Context, s types.Server) error {
	return trace.NotImplemented(notImplementedMessage)
}

type WebSessionReq struct {
	// User is the user name associated with the session id.
	User string `json:"user"`
	// PrevSessionID is the id of current session.
	PrevSessionID string `json:"prev_session_id"`
	// AccessRequestID is an optional field that holds the id of an approved access request.
	AccessRequestID string `json:"access_request_id"`
	// Switchback is a flag to indicate if user is wanting to switchback from an assumed role
	// back to their default role.
	Switchback bool `json:"switchback"`
	// ReloadUser is a flag to indicate if user needs to be refetched from the backend
	// to apply new user changes e.g. user traits were updated.
	ReloadUser bool `json:"reload_user"`
}

// WebService implements features used by Web UI clients
type WebService interface {
	// ExtendWebSession creates a new web session for a user based on another
	// valid web session
	ExtendWebSession(ctx context.Context, req WebSessionReq) (types.WebSession, error)

	// AppSessionReader defines application session features available to remote clients.
	services.AppSessionReader
	// SnowflakeSession defines Snowflake session features.
	services.SnowflakeSession

	// SetAppSessionDBSCPublicKey verifies a browser DBSC response and binds the
	// resulting public key to an application web session.
	SetAppSessionDBSCPublicKey(ctx context.Context, sessionID string, responseJWT []byte) error
	// SignDBSCChallenge signs a DBSC challenge for app-session registration or refresh.
	SignDBSCChallenge(ctx context.Context, sessionID string) (string, error)
}

// OIDCAuthResponse is returned when auth server validated callback parameters
// returned from OIDC provider
type OIDCAuthResponse struct {
	// Username is authenticated teleport username
	Username string `json:"username"`
	// Identity contains validated OIDC identity
	Identity types.ExternalIdentity `json:"identity"`
	// Web session will be generated by auth server if requested in OIDCAuthRequest
	Session types.WebSession `json:"session,omitempty"`
	// Cert will be generated by certificate authority
	Cert []byte `json:"cert,omitempty"`
	// TLSCert is PEM encoded TLS certificate
	TLSCert []byte `json:"tls_cert,omitempty"`
	// Req is original oidc auth request
	Req OIDCAuthRequest `json:"req"`
	// HostSigners is a list of signing host public keys
	// trusted by proxy, used in console login
	HostSigners []types.CertAuthority `json:"host_signers"`
	// MFAToken is an SSO MFA token.
	MFAToken string `json:"mfa_token"`
	// ClientOptions contains some options that the cluster wants the client to
	// use.
	ClientOptions ClientOptions `json:"client_options"`
}

// OIDCAuthRequest is an OIDC auth request that supports standard json marshaling.
type OIDCAuthRequest struct {
	// ConnectorID is ID of OIDC connector this request uses
	ConnectorID string `json:"connector_id"`
	// CSRFToken is associated with user web session token
	CSRFToken string `json:"csrf_token"`
	// PublicKey is a public key the user wants as the subject of their SSH and TLS
	// certificates. It must be in SSH authorized_keys format.
	//
	// Deprecated: prefer SSHPubKey and/or TLSPubKey.
	PublicKey []byte `json:"public_key,omitempty"`
	// SSHPubKey is an SSH public key the user wants as the subject of their SSH
	// certificate. It must be in SSH authorized_keys format.
	SSHPubKey []byte `json:"ssh_pub_key,omitempty"`
	// TLSPubKey is a TLS public key the user wants as the subject of their TLS
	// certificate. It must be in PEM-encoded PKCS#1 or PKIX format.
	TLSPubKey []byte `json:"tls_pub_key,omitempty"`
	// CreateWebSession indicates if user wants to generate a web
	// session after successful authentication
	CreateWebSession bool `json:"create_web_session"`
	// ClientRedirectURL is a URL client wants to be redirected
	// after successful authentication
	ClientRedirectURL string `json:"client_redirect_url"`
}

// ValidateOIDCAuthCallbackRequestToProto converts an OIDC provider callback
// query to its proto representation.
func ValidateOIDCAuthCallbackRequestToProto(q url.Values) *proto.ValidateOIDCAuthCallbackRequest {
	query := make(map[string]*wrappers.StringValues, len(q))
	for k, v := range q {
		query[k] = &wrappers.StringValues{Values: v}
	}
	return &proto.ValidateOIDCAuthCallbackRequest{Query: query}
}

// ValidateOIDCAuthCallbackRequestFromProto converts the proto representation
// of an OIDC provider callback query to its native representation.
func ValidateOIDCAuthCallbackRequestFromProto(req *proto.ValidateOIDCAuthCallbackRequest) url.Values {
	q := make(url.Values, len(req.Query))
	for k, v := range req.Query {
		if v != nil {
			q[k] = v.Values
		}
	}
	return q
}

// ToProto converts OIDCAuthResponse to its proto representation.
func (r *OIDCAuthResponse) ToProto() (*proto.ValidateOIDCAuthCallbackResponse, error) {
	resp := &proto.ValidateOIDCAuthCallbackResponse{
		Username: r.Username,
		Identity: &r.Identity,
		Cert:     r.Cert,
		TlsCert:  r.TLSCert,
		Req: &proto.ValidateOIDCAuthCallbackResponse_RequestInfo{
			ConnectorId:       r.Req.ConnectorID,
			CsrfToken:         r.Req.CSRFToken,
			SshPubKey:         r.Req.SSHPubKey,
			TlsPubKey:         r.Req.TLSPubKey,
			CreateWebSession:  r.Req.CreateWebSession,
			ClientRedirectUrl: r.Req.ClientRedirectURL,
		},
		ClientOptions: &proto.LoginClientOptions{
			DefaultRelayAddr: r.ClientOptions.DefaultRelayAddr,
		},
		MfaToken: r.MFAToken,
	}
	if r.Session != nil {
		session, ok := r.Session.(*types.WebSessionV2)
		if !ok {
			return nil, trace.BadParameter("expected web session to be of type types.WebSessionV2, got %T", r.Session)
		}
		resp.Session = session
	}
	resp.HostSigners = make([]*types.CertAuthorityV2, 0, len(r.HostSigners))
	for _, certAuthority := range r.HostSigners {
		cast, ok := certAuthority.(*types.CertAuthorityV2)
		if !ok {
			return nil, trace.BadParameter("expected certificate authority to be of type types.CertAuthorityV2, got %T", certAuthority)
		}
		resp.HostSigners = append(resp.HostSigners, cast)
	}
	return resp, nil
}

// OIDCAuthResponseFromProto converts the proto representation of
// OIDCAuthResponse to its native representation.
func OIDCAuthResponseFromProto(resp *proto.ValidateOIDCAuthCallbackResponse) *OIDCAuthResponse {
	r := &OIDCAuthResponse{
		Username: resp.Username,
		Cert:     resp.Cert,
		TLSCert:  resp.TlsCert,
		MFAToken: resp.MfaToken,
	}
	if resp.Identity != nil {
		r.Identity = *resp.Identity
	}
	if resp.Session != nil {
		r.Session = resp.Session
	}
	if resp.Req != nil {
		r.Req = OIDCAuthRequest{
			ConnectorID:       resp.Req.ConnectorId,
			CSRFToken:         resp.Req.CsrfToken,
			SSHPubKey:         resp.Req.SshPubKey,
			TLSPubKey:         resp.Req.TlsPubKey,
			CreateWebSession:  resp.Req.CreateWebSession,
			ClientRedirectURL: resp.Req.ClientRedirectUrl,
		}
	}
	if resp.ClientOptions != nil {
		r.ClientOptions = ClientOptions{
			DefaultRelayAddr: resp.ClientOptions.DefaultRelayAddr,
		}
	}
	r.HostSigners = make([]types.CertAuthority, 0, len(resp.HostSigners))
	for _, certAuthority := range resp.HostSigners {
		r.HostSigners = append(r.HostSigners, certAuthority)
	}
	return r
}

// SAMLAuthResponse is returned when auth server validated callback parameters
// returned from SAML identity provider
type SAMLAuthResponse struct {
	// Username is an authenticated teleport username
	Username string `json:"username"`
	// Identity contains validated SAML identity
	Identity types.ExternalIdentity `json:"identity"`
	// Web session will be generated by auth server if requested in SAMLAuthRequest
	Session types.WebSession `json:"session,omitempty"`
	// Cert will be generated by certificate authority
	Cert []byte `json:"cert,omitempty"`
	// TLSCert is a PEM encoded TLS certificate
	TLSCert []byte `json:"tls_cert,omitempty"`
	// Req is an original SAML auth request
	Req SAMLAuthRequest `json:"req"`
	// HostSigners is a list of signing host public keys
	// trusted by proxy, used in console login
	HostSigners []types.CertAuthority `json:"host_signers"`
	// MFAToken is an SSO MFA token.
	MFAToken string `json:"mfa_token"`
	// ClientOptions contains some options that the cluster wants the client to
	// use.
	ClientOptions ClientOptions `json:"client_options"`
}

// SAMLAuthRequest is a SAML auth request that supports standard json marshaling.
type SAMLAuthRequest struct {
	// ID is a unique request ID.
	ID string `json:"id"`
	// SSHPubKey is an SSH public key the user wants as the subject of their SSH
	// certificate. It must be in SSH authorized_keys format.
	SSHPubKey []byte `json:"ssh_pub_key,omitempty"`
	// TLSPubKey is a TLS public key the user wants as the subject of their TLS
	// certificate. It must be in PEM-encoded PKCS#1 or PKIX format.
	TLSPubKey []byte `json:"tls_pub_key,omitempty"`
	// CSRFToken is associated with user web session token.
	CSRFToken string `json:"csrf_token"`
	// CreateWebSession indicates if user wants to generate a web
	// session after successful authentication.
	CreateWebSession bool `json:"create_web_session"`
	// ClientRedirectURL is a URL client wants to be redirected
	// after successful authentication.
	ClientRedirectURL string `json:"client_redirect_url"`
}

// ToProto converts SAMLAuthResponse to its proto representation.
func (r *SAMLAuthResponse) ToProto() (*proto.ValidateSAMLResponseResponse, error) {
	resp := &proto.ValidateSAMLResponseResponse{
		Username: r.Username,
		Identity: &r.Identity,
		Cert:     r.Cert,
		TlsCert:  r.TLSCert,
		Req: &proto.ValidateSAMLResponseResponse_RequestInfo{
			Id:                r.Req.ID,
			SshPubKey:         r.Req.SSHPubKey,
			TlsPubKey:         r.Req.TLSPubKey,
			CsrfToken:         r.Req.CSRFToken,
			CreateWebSession:  r.Req.CreateWebSession,
			ClientRedirectUrl: r.Req.ClientRedirectURL,
		},
		ClientOptions: &proto.LoginClientOptions{
			DefaultRelayAddr: r.ClientOptions.DefaultRelayAddr,
		},
		MfaToken: r.MFAToken,
	}
	if r.Session != nil {
		session, ok := r.Session.(*types.WebSessionV2)
		if !ok {
			return nil, trace.BadParameter("expected web session to be of type types.WebSessionV2, got %T", r.Session)
		}
		resp.Session = session
	}
	resp.HostSigners = make([]*types.CertAuthorityV2, 0, len(r.HostSigners))
	for _, certAuthority := range r.HostSigners {
		cast, ok := certAuthority.(*types.CertAuthorityV2)
		if !ok {
			return nil, trace.BadParameter("expected certificate authority to be of type types.CertAuthorityV2, got %T", certAuthority)
		}
		resp.HostSigners = append(resp.HostSigners, cast)
	}
	return resp, nil
}

// SAMLAuthResponseFromProto converts the proto representation of
// SAMLAuthResponse to its native representation.
func SAMLAuthResponseFromProto(resp *proto.ValidateSAMLResponseResponse) *SAMLAuthResponse {
	r := &SAMLAuthResponse{
		Username: resp.Username,
		Cert:     resp.Cert,
		TLSCert:  resp.TlsCert,
		MFAToken: resp.MfaToken,
	}
	if resp.Identity != nil {
		r.Identity = *resp.Identity
	}
	if resp.Session != nil {
		r.Session = resp.Session
	}
	if resp.Req != nil {
		r.Req = SAMLAuthRequest{
			ID:                resp.Req.Id,
			SSHPubKey:         resp.Req.SshPubKey,
			TLSPubKey:         resp.Req.TlsPubKey,
			CSRFToken:         resp.Req.CsrfToken,
			CreateWebSession:  resp.Req.CreateWebSession,
			ClientRedirectURL: resp.Req.ClientRedirectUrl,
		}
	}
	if resp.ClientOptions != nil {
		r.ClientOptions = ClientOptions{
			DefaultRelayAddr: resp.ClientOptions.DefaultRelayAddr,
		}
	}
	r.HostSigners = make([]types.CertAuthority, 0, len(resp.HostSigners))
	for _, certAuthority := range resp.HostSigners {
		r.HostSigners = append(r.HostSigners, certAuthority)
	}
	return r
}

// GithubAuthResponse represents Github auth callback validation response
//
// TODO(strideynet): once the legacy HTTP fallback is deleted in v20.0.0,
// consider replacing GithubAuthResponse and GithubAuthRequest with the proto
// representation throughout.
type GithubAuthResponse struct {
	// Username is the name of authenticated user
	Username string `json:"username"`
	// Identity is the external identity
	Identity types.ExternalIdentity `json:"identity"`
	// Session is the created web session
	Session types.WebSession `json:"session,omitempty"`
	// Cert is the generated SSH client certificate
	Cert []byte `json:"cert,omitempty"`
	// TLSCert is PEM encoded TLS client certificate
	TLSCert []byte `json:"tls_cert,omitempty"`
	// Req is the original auth request
	Req GithubAuthRequest `json:"req"`
	// HostSigners is a list of signing host public keys
	// trusted by proxy, used in console login
	HostSigners []types.CertAuthority `json:"host_signers"`
	// ClientOptions contains some options that the cluster wants the client to
	// use.
	ClientOptions ClientOptions `json:"client_options"`
}

// GithubAuthRequest is an Github auth request that supports standard json marshaling
type GithubAuthRequest struct {
	// ConnectorID is the name of the connector to use.
	ConnectorID string `json:"connector_id"`
	// CSRFToken is used to protect against CSRF attacks.
	CSRFToken string `json:"csrf_token"`
	// PublicKey is a public key the user wants as the subject of their SSH and TLS
	// certificates. It must be in SSH authorized_keys format.
	//
	// Deprecated: prefer SSHPubKey and/or TLSPubKey.
	PublicKey []byte `json:"public_key,omitempty"`
	// SSHPubKey is an SSH public key the user wants as the subject of their SSH
	// certificate. It must be in SSH authorized_keys format.
	SSHPubKey []byte `json:"ssh_pub_key,omitempty"`
	// TLSPubKey is a TLS public key the user wants as the subject of their TLS
	// certificate. It must be in PEM-encoded PKCS#1 or PKIX format.
	TLSPubKey []byte `json:"tls_pub_key,omitempty"`
	// CreateWebSession indicates that a user wants to generate a web session
	// after successful authentication.
	CreateWebSession bool `json:"create_web_session"`
	// ClientRedirectURL is the URL where client will be redirected after
	// successful auth.
	ClientRedirectURL string `json:"client_redirect_url"`
	// SSOTestFlow indicates this is a test flow.
	SSOTestFlow bool `json:"sso_test_flow,omitempty"`
	// AuthenticatedUser is the Teleport user who initiated the GitHub
	// integration OAuth flow.
	AuthenticatedUser string `json:"authenticated_user,omitempty"`
}

// ValidateGithubAuthCallbackRequestToProto converts a GitHub OAuth2 callback
// query to its proto representation.
func ValidateGithubAuthCallbackRequestToProto(q url.Values) *proto.ValidateGithubAuthCallbackRequest {
	query := make(map[string]*wrappers.StringValues, len(q))
	for k, v := range q {
		query[k] = &wrappers.StringValues{Values: v}
	}
	return &proto.ValidateGithubAuthCallbackRequest{Query: query}
}

// ValidateGithubAuthCallbackRequestFromProto converts the proto representation
// of a GitHub OAuth2 callback query to its native representation.
func ValidateGithubAuthCallbackRequestFromProto(req *proto.ValidateGithubAuthCallbackRequest) url.Values {
	q := make(url.Values, len(req.Query))
	for k, v := range req.Query {
		if v != nil {
			q[k] = v.Values
		}
	}
	return q
}

// ToProto converts GithubAuthResponse to its proto representation.
func (r *GithubAuthResponse) ToProto() (*proto.ValidateGithubAuthCallbackResponse, error) {
	resp := &proto.ValidateGithubAuthCallbackResponse{
		Username: r.Username,
		Identity: &r.Identity,
		Cert:     r.Cert,
		TLSCert:  r.TLSCert,
		Req: &proto.ValidateGithubAuthCallbackResponse_RequestInfo{
			ConnectorID:       r.Req.ConnectorID,
			CSRFToken:         r.Req.CSRFToken,
			SSHPubKey:         r.Req.SSHPubKey,
			TLSPubKey:         r.Req.TLSPubKey,
			CreateWebSession:  r.Req.CreateWebSession,
			ClientRedirectURL: r.Req.ClientRedirectURL,
			SSOTestFlow:       r.Req.SSOTestFlow,
			AuthenticatedUser: r.Req.AuthenticatedUser,
		},
		ClientOptions: &proto.LoginClientOptions{
			DefaultRelayAddr: r.ClientOptions.DefaultRelayAddr,
		},
	}
	if r.Session != nil {
		session, ok := r.Session.(*types.WebSessionV2)
		if !ok {
			return nil, trace.BadParameter("expected web session to be of type types.WebSessionV2, got %T", r.Session)
		}
		resp.Session = session
	}
	resp.HostSigners = make([]*types.CertAuthorityV2, 0, len(r.HostSigners))
	for _, certAuthority := range r.HostSigners {
		cast, ok := certAuthority.(*types.CertAuthorityV2)
		if !ok {
			return nil, trace.BadParameter("expected certificate authority to be of type types.CertAuthorityV2, got %T", certAuthority)
		}
		resp.HostSigners = append(resp.HostSigners, cast)
	}
	return resp, nil
}

// GithubAuthResponseFromProto converts the proto representation of
// GithubAuthResponse to its native representation.
func GithubAuthResponseFromProto(resp *proto.ValidateGithubAuthCallbackResponse) *GithubAuthResponse {
	r := &GithubAuthResponse{
		Username: resp.Username,
		Cert:     resp.Cert,
		TLSCert:  resp.TLSCert,
	}
	if resp.Identity != nil {
		r.Identity = *resp.Identity
	}
	if resp.Session != nil {
		r.Session = resp.Session
	}
	if resp.Req != nil {
		r.Req = GithubAuthRequest{
			ConnectorID:       resp.Req.ConnectorID,
			CSRFToken:         resp.Req.CSRFToken,
			SSHPubKey:         resp.Req.SSHPubKey,
			TLSPubKey:         resp.Req.TLSPubKey,
			CreateWebSession:  resp.Req.CreateWebSession,
			ClientRedirectURL: resp.Req.ClientRedirectURL,
			SSOTestFlow:       resp.Req.SSOTestFlow,
			AuthenticatedUser: resp.Req.AuthenticatedUser,
		}
	}
	if resp.ClientOptions != nil {
		r.ClientOptions = ClientOptions{
			DefaultRelayAddr: resp.ClientOptions.DefaultRelayAddr,
		}
	}
	r.HostSigners = make([]types.CertAuthority, 0, len(resp.HostSigners))
	for _, certAuthority := range resp.HostSigners {
		r.HostSigners = append(r.HostSigners, certAuthority)
	}
	return r
}

// IdentityService manages identities and users
type IdentityService interface {
	// CreateOIDCConnector creates a new OIDC connector.
	CreateOIDCConnector(ctx context.Context, connector types.OIDCConnector) (types.OIDCConnector, error)
	// UpdateOIDCConnector updates an existing OIDC connector.
	UpdateOIDCConnector(ctx context.Context, connector types.OIDCConnector) (types.OIDCConnector, error)
	// UpsertOIDCConnector updates or creates an OIDC connector.
	UpsertOIDCConnector(ctx context.Context, connector types.OIDCConnector) (types.OIDCConnector, error)
	// GetOIDCConnector returns OIDC connector information by id
	GetOIDCConnector(ctx context.Context, id string, withSecrets bool) (types.OIDCConnector, error)
	// GetOIDCConnectors gets valid OIDC connectors list
	GetOIDCConnectors(ctx context.Context, withSecrets bool) ([]types.OIDCConnector, error)
	// ListOIDCConnectors returns a page of valid registered connectors.
	// withSecrets adds or removes client secret from return results.
	ListOIDCConnectors(ctx context.Context, limit int, start string, withSecrets bool) ([]types.OIDCConnector, string, error)
	// RangeOIDCConnectors returns valid registered connectors within the range [start, end).
	// withSecrets adds or removes client secret from return results.
	RangeOIDCConnectors(ctx context.Context, start, end string, withSecrets bool) iter.Seq2[types.OIDCConnector, error]
	// DeleteOIDCConnector deletes OIDC connector by ID
	DeleteOIDCConnector(ctx context.Context, connectorID string) error
	// CreateOIDCAuthRequest creates OIDCAuthRequest
	CreateOIDCAuthRequest(ctx context.Context, req types.OIDCAuthRequest) (*types.OIDCAuthRequest, error)
	// GetOIDCAuthRequest returns OIDC auth request if found
	GetOIDCAuthRequest(ctx context.Context, id string) (*types.OIDCAuthRequest, error)
	// ValidateOIDCAuthCallback validates OIDC auth callback returned from redirect
	ValidateOIDCAuthCallback(ctx context.Context, q url.Values) (*OIDCAuthResponse, error)

	// CreateSAMLConnector creates a new SAML connector.
	CreateSAMLConnector(ctx context.Context, connector types.SAMLConnector) (types.SAMLConnector, error)
	// UpdateSAMLConnector updates an existing SAML connector
	UpdateSAMLConnector(ctx context.Context, connector types.SAMLConnector) (types.SAMLConnector, error)
	// UpsertSAMLConnector updates or creates a SAML connector
	UpsertSAMLConnector(ctx context.Context, connector types.SAMLConnector) (types.SAMLConnector, error)
	// GetSAMLConnector returns SAML connector information by id
	GetSAMLConnector(ctx context.Context, id string, withSecrets bool) (types.SAMLConnector, error)
	// GetSAMLConnectorWithValidationOptions returns SAML connector information
	GetSAMLConnectorWithValidationOptions(ctx context.Context, id string, withSecrets bool, opts ...types.SAMLConnectorValidationOption) (types.SAMLConnector, error)
	// GetSAMLConnectors gets valid SAML connectors list
	GetSAMLConnectors(ctx context.Context, withSecrets bool) ([]types.SAMLConnector, error)
	// GetSAMLConnectorsWithValidationOptions gets valid SAML connectors list
	GetSAMLConnectorsWithValidationOptions(ctx context.Context, withSecrets bool, opts ...types.SAMLConnectorValidationOption) ([]types.SAMLConnector, error)
	// ListSAMLConnectorsWithOptions returns a page of valid registered SAML connectors.
	// withSecrets adds or removes client secret from return results.
	ListSAMLConnectorsWithOptions(ctx context.Context, limit int, start string, withSecrets bool, opts ...types.SAMLConnectorValidationOption) ([]types.SAMLConnector, string, error)
	// RangeSAMLConnectorsWithOptions returns valid registered SAML connectors within the range [start, end).
	// withSecrets adds or removes client secret from return results.
	RangeSAMLConnectorsWithOptions(ctx context.Context, start, end string, withSecrets bool, opts ...types.SAMLConnectorValidationOption) iter.Seq2[types.SAMLConnector, error]

	// DeleteSAMLConnector deletes SAML connector by ID
	DeleteSAMLConnector(ctx context.Context, connectorID string) error
	// CreateSAMLAuthRequest creates SAML AuthnRequest
	CreateSAMLAuthRequest(ctx context.Context, req types.SAMLAuthRequest) (*types.SAMLAuthRequest, error)
	// ValidateSAMLResponse validates SAML auth response
	ValidateSAMLResponse(ctx context.Context, samlResponse, connectorID, clientIP string) (*SAMLAuthResponse, error)
	// GetSAMLAuthRequest returns SAML auth request if found
	GetSAMLAuthRequest(ctx context.Context, authRequestID string) (*types.SAMLAuthRequest, error)

	// CreateGithubConnector creates a new Github connector.
	CreateGithubConnector(ctx context.Context, connector types.GithubConnector) (types.GithubConnector, error)
	// UpdateGithubConnector updates an existing Github connector.
	UpdateGithubConnector(ctx context.Context, connector types.GithubConnector) (types.GithubConnector, error)
	// UpsertGithubConnector creates or updates a Github connector.
	UpsertGithubConnector(ctx context.Context, connector types.GithubConnector) (types.GithubConnector, error)
	// GetGithubConnectors returns valid Github connectors
	GetGithubConnectors(ctx context.Context, withSecrets bool) ([]types.GithubConnector, error)
	// ListGithubConnectors returns a page of valid registered Github connectors.
	// withSecrets adds or removes client secret from return results.
	ListGithubConnectors(ctx context.Context, limit int, start string, withSecrets bool) ([]types.GithubConnector, string, error)
	// RangeGithubConnectors returns valid registered Github connectors within the range [start, end).
	// withSecrets adds or removes client secret from return results.
	RangeGithubConnectors(ctx context.Context, start, end string, withSecrets bool) iter.Seq2[types.GithubConnector, error]
	// GetGithubConnector returns the specified Github connector
	GetGithubConnector(ctx context.Context, id string, withSecrets bool) (types.GithubConnector, error)
	// DeleteGithubConnector deletes the specified Github connector
	DeleteGithubConnector(ctx context.Context, id string) error
	// CreateGithubAuthRequest creates a new request for Github OAuth2 flow
	CreateGithubAuthRequest(ctx context.Context, req types.GithubAuthRequest) (*types.GithubAuthRequest, error)
	// GetGithubAuthRequest returns Github auth request if found
	GetGithubAuthRequest(ctx context.Context, id string) (*types.GithubAuthRequest, error)
	// ValidateGithubAuthCallback validates Github auth callback
	ValidateGithubAuthCallback(ctx context.Context, q url.Values) (*GithubAuthResponse, error)

	// GetSSODiagnosticInfo returns SSO diagnostic info records.
	GetSSODiagnosticInfo(ctx context.Context, authKind string, authRequestID string) (*types.SSODiagnosticInfo, error)

	// GetUser returns user by name
	GetUser(ctx context.Context, name string, withSecrets bool) (types.User, error)

	// GetCurrentUser returns current user as seen by the server.
	// Useful especially in the context of remote clusters which perform role and trait mapping.
	GetCurrentUser(ctx context.Context) (types.User, error)

	// GetCurrentUserRoles returns current user's roles.
	GetCurrentUserRoles(ctx context.Context) ([]types.Role, error)

	// CreateUser inserts a new entry in a backend.
	CreateUser(ctx context.Context, user types.User) (types.User, error)

	// UpdateUser updates an existing user in a backend.
	UpdateUser(ctx context.Context, user types.User) (types.User, error)

	// UpdateAndSwapUser reads an existing user, runs `fn` against it and writes
	// the result to storage. Return `false` from `fn` to avoid storage changes.
	// Roughly equivalent to [GetUser] followed by [CompareAndSwapUser].
	// Returns the storage user.
	UpdateAndSwapUser(ctx context.Context, user string, withSecrets bool, fn func(types.User) (changed bool, err error)) (types.User, error)

	// UpsertUser user updates or inserts user entry
	UpsertUser(ctx context.Context, user types.User) (types.User, error)

	// CompareAndSwapUser updates an existing user in a backend, but fails if
	// the user in the backend does not match the expected value.
	CompareAndSwapUser(ctx context.Context, new, expected types.User) error

	// DeleteUser deletes an existng user in a backend by username.
	DeleteUser(ctx context.Context, user string) error

	// GetUsers returns a list of usernames registered in the system
	GetUsers(ctx context.Context, withSecrets bool) ([]types.User, error)

	// ListUsers returns a page of users.
	ListUsers(ctx context.Context, req *userspb.ListUsersRequest) (*userspb.ListUsersResponse, error)

	// ChangePassword changes user password
	ChangePassword(ctx context.Context, req *proto.ChangePasswordRequest) error

	// GenerateUserCerts takes the public key in the OpenSSH `authorized_keys` plain
	// text format, signs it using User Certificate Authority signing key and
	// returns the resulting certificates.
	GenerateUserCerts(ctx context.Context, req proto.UserCertsRequest) (*proto.Certs, error)

	// IsMFARequired is a request to check whether MFA is required to
	// access the Target.
	IsMFARequired(ctx context.Context, req *proto.IsMFARequiredRequest) (*proto.IsMFARequiredResponse, error)

	// CreateResetPasswordToken creates a new user reset token
	CreateResetPasswordToken(ctx context.Context, req CreateUserTokenRequest) (types.UserToken, error)

	// ResetUser resets a user's password (if applicable) and MFA devices.
	ResetUser(ctx context.Context, req *userspb.ResetUserRequest) (*userspb.ResetUserResponse, error)

	// ChangeUserAuthentication allows a user with a reset or invite token to change their password and if enabled also adds a new mfa device.
	// Upon success, creates new web session and creates new set of recovery codes (if user meets requirements).
	ChangeUserAuthentication(ctx context.Context, req *proto.ChangeUserAuthenticationRequest) (*proto.ChangeUserAuthenticationResponse, error)

	// GetResetPasswordToken returns a reset password token.
	GetResetPasswordToken(ctx context.Context, username string) (types.UserToken, error)
	// ListResetPasswordTokens returns a page of user tokens.
	ListResetPasswordTokens(ctx context.Context, pageSize int, nextKey string) ([]types.UserToken, string, error)

	// GetMFADevices fetches all MFA devices registered for the calling user.
	GetMFADevices(ctx context.Context, in *proto.GetMFADevicesRequest) (*proto.GetMFADevicesResponse, error)
	// AddMFADeviceSync adds a new MFA device (nonstream).
	AddMFADeviceSync(ctx context.Context, req *proto.AddMFADeviceSyncRequest) (*proto.AddMFADeviceSyncResponse, error)
	// DeleteMFADeviceSync deletes a users MFA device (nonstream).
	DeleteMFADeviceSync(ctx context.Context, req *proto.DeleteMFADeviceSyncRequest) error
	// CreateAuthenticateChallenge creates and returns MFA challenges for a users registered MFA devices.
	CreateAuthenticateChallenge(ctx context.Context, req *proto.CreateAuthenticateChallengeRequest) (*proto.MFAAuthenticateChallenge, error)
	// CreateRegisterChallenge creates and returns MFA register challenge for a new MFA device.
	CreateRegisterChallenge(ctx context.Context, req *proto.CreateRegisterChallengeRequest) (*proto.MFARegisterChallenge, error)

	// MaintainSessionPresence establishes a channel used to continuously verify the presence for a session.
	MaintainSessionPresence(ctx context.Context) (proto.AuthService_MaintainSessionPresenceClient, error)

	// StartAccountRecovery creates a recovery start token for a user who successfully verified their username and their recovery code.
	// This token is used as part of a URL that will be emailed to the user (not done in this request).
	// Represents step 1 of the account recovery process.
	StartAccountRecovery(ctx context.Context, req *proto.StartAccountRecoveryRequest) (types.UserToken, error)
	// VerifyAccountRecovery creates a recovery approved token after successful verification of users password or second factor
	// (authn depending on what user needed to recover). This token will allow users to perform protected actions while not logged in.
	// Represents step 2 of the account recovery process after RPC StartAccountRecovery.
	VerifyAccountRecovery(ctx context.Context, req *proto.VerifyAccountRecoveryRequest) (types.UserToken, error)
	// CompleteAccountRecovery sets a new password or adds a new mfa device,
	// allowing user to regain access to their account using the new credentials.
	// Represents the last step in the account recovery process after RPC's StartAccountRecovery and VerifyAccountRecovery.
	CompleteAccountRecovery(ctx context.Context, req *proto.CompleteAccountRecoveryRequest) error

	// CreateAccountRecoveryCodes creates new set of recovery codes for a user, replacing and invalidating any previously owned codes.
	CreateAccountRecoveryCodes(ctx context.Context, req *proto.CreateAccountRecoveryCodesRequest) (*proto.RecoveryCodes, error)
	// GetAccountRecoveryToken returns a user token resource after verifying the token in
	// request is not expired and is of the correct recovery type.
	GetAccountRecoveryToken(ctx context.Context, req *proto.GetAccountRecoveryTokenRequest) (types.UserToken, error)
	// GetAccountRecoveryCodes returns the user in context their recovery codes resource without any secrets.
	GetAccountRecoveryCodes(ctx context.Context, req *proto.GetAccountRecoveryCodesRequest) (*proto.RecoveryCodes, error)

	// CreatePrivilegeToken creates a privilege token for the logged in user who has successfully re-authenticated with their second factor.
	// A privilege token allows users to perform privileged action eg: add/delete their MFA device.
	CreatePrivilegeToken(ctx context.Context, req *proto.CreatePrivilegeTokenRequest) (*types.UserTokenV3, error)

	// UpdateHeadlessAuthenticationState updates a headless authentication state.
	UpdateHeadlessAuthenticationState(ctx context.Context, id string, state types.HeadlessAuthenticationState, mfaResponse *proto.MFAAuthenticateResponse) error
	// GetHeadlessAuthentication retrieves a headless authentication by id.
	GetHeadlessAuthentication(ctx context.Context, id string) (*types.HeadlessAuthentication, error)
	// WatchPendingHeadlessAuthentications creates a watcher for pending headless authentication for the current user.
	WatchPendingHeadlessAuthentications(ctx context.Context) (types.Watcher, error)
}

// ProvisioningService is a service in control
// of adding new nodes, auth servers and proxies to the cluster
type ProvisioningService interface {
	// GetToken returns provisioning token
	GetToken(ctx context.Context, token string) (types.ProvisionToken, error)

	// DeleteToken deletes a given provisioning token on the auth server (CA). It
	// could be a reset password token or a machine token
	DeleteToken(ctx context.Context, token string) error

	// UpsertToken adds provisioning tokens for the auth server
	UpsertToken(ctx context.Context, token types.ProvisionToken) error

	// CreateToken creates a new provision token for the auth server
	CreateToken(ctx context.Context, token types.ProvisionToken) error

	// PatchToken performs a conditional update on the named token using
	// `updateFn`, retrying internally if a comparison failure occurs.
	PatchToken(
		ctx context.Context,
		token string,
		updateFn func(types.ProvisionToken) (types.ProvisionToken, error),
	) (types.ProvisionToken, error)

	// RegisterUsingToken calls the auth service API to register a new node via registration token
	// which has been previously issued via GenerateToken
	RegisterUsingToken(ctx context.Context, req *types.RegisterUsingTokenRequest) (*proto.Certs, error)

	// ListProvisionTokens retrieves a paginated list of provision tokens.
	ListProvisionTokens(ctx context.Context, pageSize int, pageToken string, anyRoles types.SystemRoles, botName string) ([]types.ProvisionToken, string, error)
}

type ValidateTrustedClusterRequest struct {
	Token           string                `json:"token"`
	CAs             []types.CertAuthority `json:"certificate_authorities"`
	TeleportVersion string                `json:"teleport_version"`
}

func (v *ValidateTrustedClusterRequest) ToRaw() (*ValidateTrustedClusterRequestRaw, error) {
	var cas [][]byte

	for _, certAuthority := range v.CAs {
		data, err := services.MarshalCertAuthority(certAuthority)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		cas = append(cas, data)
	}

	return &ValidateTrustedClusterRequestRaw{
		Token:           v.Token,
		CAs:             cas,
		TeleportVersion: v.TeleportVersion,
	}, nil
}

func (v *ValidateTrustedClusterRequest) ToProto() (*proto.ValidateTrustedClusterRequest, error) {
	// Convert from interface type.
	cas := make([]*types.CertAuthorityV2, 0, len(v.CAs))
	for _, certAuthority := range v.CAs {
		cast, ok := certAuthority.(*types.CertAuthorityV2)
		if !ok {
			return nil, trace.BadParameter(
				"expected certificate authority to be of type types.CertAuthorityV2, got %T",
				certAuthority,
			)
		}
		cas = append(cas, cast)
	}

	return &proto.ValidateTrustedClusterRequest{
		Token:           v.Token,
		TeleportVersion: v.TeleportVersion,
		CertAuthorities: cas,
	}, nil
}

func ValidateTrustedClusterRequestFromProto(
	req *proto.ValidateTrustedClusterRequest,
) *ValidateTrustedClusterRequest {
	cas := make([]types.CertAuthority, 0, len(req.CertAuthorities))
	for _, certAuthority := range req.CertAuthorities {
		cas = append(cas, certAuthority)
	}
	return &ValidateTrustedClusterRequest{
		Token:           req.Token,
		CAs:             cas,
		TeleportVersion: req.TeleportVersion,
	}
}

type ValidateTrustedClusterRequestRaw struct {
	Token           string   `json:"token"`
	CAs             [][]byte `json:"certificate_authorities"`
	TeleportVersion string   `json:"teleport_version"`
}

func (v *ValidateTrustedClusterRequestRaw) ToNative() (*ValidateTrustedClusterRequest, error) {
	var cas []types.CertAuthority

	for _, rawCertAuthority := range v.CAs {
		certAuthority, err := services.UnmarshalCertAuthority(rawCertAuthority)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		cas = append(cas, certAuthority)
	}

	return &ValidateTrustedClusterRequest{
		Token:           v.Token,
		CAs:             cas,
		TeleportVersion: v.TeleportVersion,
	}, nil
}

type ValidateTrustedClusterResponse struct {
	CAs []types.CertAuthority `json:"certificate_authorities"`
}

func (v *ValidateTrustedClusterResponse) ToRaw() (*ValidateTrustedClusterResponseRaw, error) {
	var cas [][]byte

	for _, certAuthority := range v.CAs {
		data, err := services.MarshalCertAuthority(certAuthority)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		cas = append(cas, data)
	}

	return &ValidateTrustedClusterResponseRaw{
		CAs: cas,
	}, nil
}

// ToProto converts ValidateTrustedClusterResponse to its proto representation.
func (v *ValidateTrustedClusterResponse) ToProto() (*proto.ValidateTrustedClusterResponse, error) {
	// Cast interface to underlying type.
	cas := make([]*types.CertAuthorityV2, 0, len(v.CAs))
	for _, certAuthority := range v.CAs {
		cast, ok := certAuthority.(*types.CertAuthorityV2)
		if !ok {
			return nil, trace.BadParameter(
				"expected certificate authority to be of type types.CertAuthorityV2, got %T",
				certAuthority,
			)
		}
		cas = append(cas, cast)
	}
	return &proto.ValidateTrustedClusterResponse{
		CertAuthorities: cas,
	}, nil
}

// ValidateTrustedClusterResponseFromProto converts the proto representation of
// ValidateTrustedClusterResponse to its native representation.
func ValidateTrustedClusterResponseFromProto(
	resp *proto.ValidateTrustedClusterResponse,
) *ValidateTrustedClusterResponse {
	cas := make([]types.CertAuthority, 0, len(resp.CertAuthorities))
	for _, certAuthority := range resp.CertAuthorities {
		cas = append(cas, certAuthority)
	}
	return &ValidateTrustedClusterResponse{
		CAs: cas,
	}
}

type ValidateTrustedClusterResponseRaw struct {
	CAs [][]byte `json:"certificate_authorities"`
}

func (v *ValidateTrustedClusterResponseRaw) ToNative() (*ValidateTrustedClusterResponse, error) {
	var cas []types.CertAuthority

	for _, rawCertAuthority := range v.CAs {
		certAuthority, err := services.UnmarshalCertAuthority(rawCertAuthority)
		if err != nil {
			return nil, trace.Wrap(err)
		}

		cas = append(cas, certAuthority)
	}

	return &ValidateTrustedClusterResponse{
		CAs: cas,
	}, nil
}

// AuthenticateUserRequest is a request to authenticate interactive user
type AuthenticateUserRequest struct {
	// Username is a username
	Username string `json:"username"`

	// Scope, if non-empty, makes the authentication scoped. Scoping does not change core authentication
	// behavior, but results in a more limited (scoped) set of credentials being issued upon successful
	// authentication and some differences in locking behavior.
	Scope string `json:"scope,omitempty"`

	// SSHPublicKey is a public key in ssh authorized_keys format.
	SSHPublicKey []byte `json:"ssh_public_key,omitempty"`
	// TLSPublicKey is a public key in PEM-encoded PKCS#1 or PKIX format.
	TLSPublicKey []byte `json:"tls_public_key,omitempty"`

	// Pass is a password used in local authentication schemes
	Pass *PassCreds `json:"pass,omitempty"`
	// Webauthn is a signed credential assertion, used in MFA authentication
	Webauthn *wantypes.CredentialAssertionResponse `json:"webauthn,omitempty"`
	// OTP is a password and second factor, used for MFA authentication
	OTP *OTPCreds `json:"otp,omitempty"`
	// BrowserMFA is a Browser MFA message that a CLI client has sent to the proxy
	// containing a WebAuthn response for auth
	BrowserMFA *proto.BrowserMFAResponse `json:"browser,omitempty"`
	// Session is a web session credential used to authenticate web sessions
	Session *SessionCreds `json:"session,omitempty"`
	// ClientMetadata includes forwarded information about a client
	ClientMetadata *ForwardedClientMetadata `json:"client_metadata,omitempty"`
	// HeadlessAuthenticationID is the ID for a headless authentication resource.
	HeadlessAuthenticationID string `json:"headless_authentication_id"`
	// ExtendHeadlessLoginWriteDeadline extends the write deadline of the
	// transport the request arrived on. When set, the underlying logic for
	// headlessLogins invokes this to extend the write deadline beyond the normal
	// value. This is only necessary for the HTTP transport, as for gRPC, the default
	// deadline is already long enough.
	//
	// This should only be set by the legacy HTTP handler for AUthenticateSSHUser.
	//
	// TODO(strideynet): DELETE IN v20.0.0 - only the legacy HTTP handler needs this.
	ExtendHeadlessLoginWriteDeadline func(time.Time) error `json:"-"`
}

// ForwardedClientMetadata can be used by the proxy web API to forward information about
// the client to the auth service.
type ForwardedClientMetadata struct {
	UserAgent string `json:"user_agent,omitempty"`
	// RemoteAddr is the IP address of the end user. This IP address is derived
	// either from a direct client connection, or from a PROXY protocol header
	// if the connection is forwarded through a load balancer.
	RemoteAddr string `json:"remote_addr,omitempty"`
	// ProxyGroupID is reverse tunnel group ID, used by reverse tunnel agents
	// in proxy peering mode.
	ProxyGroupID string `json:"proxy_group_id,omitempty"`
	// MaxTouchPoints indicates whether the client device supports touch controls. It is reported by
	// JavaScript in the browser and sent by the frontend app through the Max-Touch-Points header. It
	// differentiates iPadOS from macOS since they both use the same user agent otherwise. This
	// information is needed to decide whether to show the Device Trust prompt in the Web UI after a
	// successful login.
	//
	// Available only in select endpoints which lead to the Device Trust prompt in the Web UI.
	MaxTouchPoints int `json:"max_touch_points,omitempty"`
}

// CheckAndSetDefaults checks and sets defaults
func (a *AuthenticateUserRequest) CheckAndSetDefaults() error {
	switch {
	case a.Username == "" && a.Webauthn != nil: // OK, passwordless.
	case a.Username == "":
		return trace.BadParameter("missing parameter 'username'")
	case a.Pass == nil && a.Webauthn == nil && a.OTP == nil && a.Session == nil && a.HeadlessAuthenticationID == "" && a.BrowserMFA == nil:
		return trace.BadParameter("at least one authentication method is required")
	}
	return nil
}

// PassCreds is a password credential
type PassCreds struct {
	// Password is a user password
	Password []byte `json:"password"`
}

// OTPCreds is a two-factor authentication credentials
type OTPCreds struct {
	// Password is a user password
	Password []byte `json:"password"`
	// Token is a user second factor token
	Token string `json:"token"`
}

// SessionCreds is a web session credentials
type SessionCreds struct {
	// ID is a web session id
	ID string `json:"id"`
}

// ToProto converts AuthenticateUserRequest to its proto representation.
func (a *AuthenticateUserRequest) ToProto() *proto.AuthenticateUserRequest {
	req := &proto.AuthenticateUserRequest{
		Username:                 a.Username,
		Scope:                    a.Scope,
		SSHPublicKey:             a.SSHPublicKey,
		TLSPublicKey:             a.TLSPublicKey,
		Webauthn:                 wantypes.CredentialAssertionResponseToProto(a.Webauthn),
		BrowserMFA:               a.BrowserMFA,
		HeadlessAuthenticationID: a.HeadlessAuthenticationID,
	}
	if a.Pass != nil {
		req.Pass = &proto.AuthenticateUserRequest_PassCreds{Password: a.Pass.Password}
	}
	if a.OTP != nil {
		req.OTP = &proto.AuthenticateUserRequest_OTPCreds{Password: a.OTP.Password, Token: a.OTP.Token}
	}
	if a.Session != nil {
		req.Session = &proto.AuthenticateUserRequest_SessionCreds{ID: a.Session.ID}
	}
	if a.ClientMetadata != nil {
		req.ClientMetadata = &proto.AuthenticateUserRequest_ForwardedClientMetadata{
			UserAgent:      a.ClientMetadata.UserAgent,
			RemoteAddr:     a.ClientMetadata.RemoteAddr,
			ProxyGroupID:   a.ClientMetadata.ProxyGroupID,
			MaxTouchPoints: int32(a.ClientMetadata.MaxTouchPoints),
		}
	}
	return req
}

// AuthenticateUserRequestFromProto converts the proto representation of
// AuthenticateUserRequest to its native representation.
func AuthenticateUserRequestFromProto(req *proto.AuthenticateUserRequest) AuthenticateUserRequest {
	a := AuthenticateUserRequest{
		Username:                 req.Username,
		Scope:                    req.Scope,
		SSHPublicKey:             req.SSHPublicKey,
		TLSPublicKey:             req.TLSPublicKey,
		Webauthn:                 wantypes.CredentialAssertionResponseFromProto(req.Webauthn),
		BrowserMFA:               req.BrowserMFA,
		HeadlessAuthenticationID: req.HeadlessAuthenticationID,
	}
	if req.Pass != nil {
		a.Pass = &PassCreds{Password: req.Pass.Password}
	}
	if req.OTP != nil {
		a.OTP = &OTPCreds{Password: req.OTP.Password, Token: req.OTP.Token}
	}
	if req.Session != nil {
		a.Session = &SessionCreds{ID: req.Session.ID}
	}
	if req.ClientMetadata != nil {
		a.ClientMetadata = &ForwardedClientMetadata{
			UserAgent:      req.ClientMetadata.UserAgent,
			RemoteAddr:     req.ClientMetadata.RemoteAddr,
			ProxyGroupID:   req.ClientMetadata.ProxyGroupID,
			MaxTouchPoints: int(req.ClientMetadata.MaxTouchPoints),
		}
	}
	return a
}

// AuthenticateSSHRequest is a request to authenticate SSH client user via CLI
type AuthenticateSSHRequest struct {
	// AuthenticateUserRequest is a request with credentials
	AuthenticateUserRequest
	// TTL is a requested TTL for certificates to be issues
	TTL time.Duration `json:"ttl"`
	// CompatibilityMode sets certificate compatibility mode with old SSH clients
	CompatibilityMode string `json:"compatibility_mode"`
	RouteToCluster    string `json:"route_to_cluster"`
	// KubernetesCluster sets the target kubernetes cluster for the TLS
	// certificate. This can be empty on older clients.
	KubernetesCluster string `json:"kubernetes_cluster"`

	// SSHAttestationStatement is an attestation statement associated with the
	// given SSH public key.
	SSHAttestationStatement *hardwarekey.AttestationStatement `json:"ssh_attestation_statement,omitempty"`
	// TLSAttestationStatement is an attestation statement associated with the
	// given TLS public key.
	TLSAttestationStatement *hardwarekey.AttestationStatement `json:"tls_attestation_statement,omitempty"`
	// EncryptionPublicKey is the DER-encoded user-session-owned encryption
	// public key.
	EncryptionPublicKey []byte `json:"encryption_public_key,omitempty"`
}

// CheckAndSetDefaults checks and sets default certificate values
func (a *AuthenticateSSHRequest) CheckAndSetDefaults() error {
	if err := a.AuthenticateUserRequest.CheckAndSetDefaults(); err != nil {
		return trace.Wrap(err)
	}
	if len(a.SSHPublicKey) == 0 && len(a.TLSPublicKey) == 0 {
		return trace.BadParameter("'ssh_public_key' or 'tls_public_key' must be set")
	}
	certificateFormat, err := utils.CheckCertificateFormatFlag(a.CompatibilityMode)
	if err != nil {
		return trace.Wrap(err)
	}
	a.CompatibilityMode = certificateFormat
	return nil
}

// ToProto converts the request to its protobuf representation.
func (a *AuthenticateSSHRequest) ToProto() *proto.AuthenticateSSHUserRequest {
	return &proto.AuthenticateSSHUserRequest{
		Request:                 a.AuthenticateUserRequest.ToProto(),
		Ttl:                     gogotypes.DurationProto(a.TTL),
		CompatibilityMode:       a.CompatibilityMode,
		RouteToCluster:          a.RouteToCluster,
		KubernetesCluster:       a.KubernetesCluster,
		SshAttestationStatement: a.SSHAttestationStatement.ToProto(),
		TlsAttestationStatement: a.TLSAttestationStatement.ToProto(),
		EncryptionPublicKey:     a.EncryptionPublicKey,
	}
}

// AuthenticateSSHRequestFromProto converts the request from its protobuf
// representation.
func AuthenticateSSHRequestFromProto(req *proto.AuthenticateSSHUserRequest) (AuthenticateSSHRequest, error) {
	var ttl time.Duration
	if req.Ttl != nil {
		var err error
		ttl, err = gogotypes.DurationFromProto(req.Ttl)
		if err != nil {
			return AuthenticateSSHRequest{}, trace.Wrap(err, "invalid ttl")
		}
	}
	return AuthenticateSSHRequest{
		AuthenticateUserRequest: AuthenticateUserRequestFromProto(req.Request),
		TTL:                     ttl,
		CompatibilityMode:       req.CompatibilityMode,
		RouteToCluster:          req.RouteToCluster,
		KubernetesCluster:       req.KubernetesCluster,
		SSHAttestationStatement: hardwarekey.AttestationStatementFromProto(req.SshAttestationStatement),
		TLSAttestationStatement: hardwarekey.AttestationStatementFromProto(req.TlsAttestationStatement),
		EncryptionPublicKey:     req.EncryptionPublicKey,
	}, nil
}

// CLILoginResponse is a response returned by web proxy, it preserves backwards compatibility
// on the wire, which is the primary reason for non-matching json tags
type CLILoginResponse struct {
	// User contains a logged-in user information
	Username string `json:"username"`
	// Cert is a PEM encoded  signed certificate
	Cert []byte `json:"cert"`
	// TLSCertPEM is a PEM encoded TLS certificate signed by TLS certificate authority
	TLSCert []byte `json:"tls_cert"`
	// HostSigners is a list of signing host public keys trusted by proxy
	HostSigners []TrustedCerts `json:"host_signers"`
	// SAMLSingleLogoutEnabled is whether SAML SLO (single logout) is enabled for the SAML auth connector being used, if applicable.
	SAMLSingleLogoutEnabled bool `json:"samlSingleLogoutEnabled"`
	// MFAToken is an SSO MFA token.
	MFAToken string `json:"mfa_token"`
	// ClientOptions contains some options that the cluster wants the client to
	// use.
	ClientOptions ClientOptions `json:"client_options"`
	// BrowserMFAWebauthnResponse is a webauthn response for the browser MFA flow
	// Exists in SSHLoginResponse as this is the payload used by the SSO redirector
	// (lib/client/sso/redirector.go).
	BrowserMFAWebauthnResponse *wantypes.CredentialAssertionResponse `json:"browser_mfa_webauthn_response,omitempty"`
}

// TODO(danielashare): Remove this alias once e no longer references it
type SSHLoginResponse = CLILoginResponse

// ClientOptions contains options passed from the control plane to the client at
// login time.
type ClientOptions struct {
	// DefaultRelayAddr is the cluster-specified address of the relay in use, to
	// be used if the client does not otherwise specify a relay.
	DefaultRelayAddr string `json:"default_relay_addr"`
}

// TrustedCerts contains host certificates, it preserves backwards compatibility
// on the wire, which is the primary reason for non-matching json tags
type TrustedCerts struct {
	// ClusterName identifies teleport cluster name this authority serves,
	// for host authorities that means base hostname of all servers,
	// for user authorities that means organization name
	ClusterName string `json:"domain_name"`
	// AuthorizedKeys is a list of SSH public keys in authorized_keys format
	// that can be used to check host key signatures.
	AuthorizedKeys [][]byte `json:"checking_keys"`
	// TLSCertificates is a list of TLS certificates of the certificate authority
	// of the authentication server
	TLSCertificates [][]byte `json:"tls_certs"`
}

// SSHCertPublicKeys returns a list of trusted host SSH certificate authority public keys
func (c *TrustedCerts) SSHCertPublicKeys() ([]ssh.PublicKey, error) {
	out := make([]ssh.PublicKey, 0, len(c.AuthorizedKeys))
	for _, keyBytes := range c.AuthorizedKeys {
		publicKey, _, _, _, err := ssh.ParseAuthorizedKey(keyBytes)
		if err != nil {
			return nil, trace.Wrap(err)
		}
		out = append(out, publicKey)
	}
	return out, nil
}

// AuthoritiesToTrustedCerts serializes authorities to TrustedCerts data structure
func AuthoritiesToTrustedCerts(authorities []types.CertAuthority) []TrustedCerts {
	out := make([]TrustedCerts, len(authorities))
	for i, ca := range authorities {
		out[i] = TrustedCerts{
			ClusterName:     ca.GetClusterName(),
			AuthorizedKeys:  services.GetSSHCheckingKeys(ca),
			TLSCertificates: services.GetTLSCerts(ca),
		}
	}
	return out
}

// ToProto converts the response to its protobuf representation.
func (r *CLILoginResponse) ToProto() *proto.AuthenticateSSHUserResponse {
	resp := &proto.AuthenticateSSHUserResponse{
		Username:                r.Username,
		Cert:                    r.Cert,
		TlsCert:                 r.TLSCert,
		SamlSingleLogoutEnabled: r.SAMLSingleLogoutEnabled,
		MfaToken:                r.MFAToken,
		ClientOptions: &proto.LoginClientOptions{
			DefaultRelayAddr: r.ClientOptions.DefaultRelayAddr,
		},
		BrowserMfaWebauthnResponse: wantypes.CredentialAssertionResponseToProto(r.BrowserMFAWebauthnResponse),
	}
	resp.HostSigners = make([]*proto.AuthenticateSSHUserResponse_TrustedCerts, 0, len(r.HostSigners))
	for _, signer := range r.HostSigners {
		resp.HostSigners = append(resp.HostSigners, &proto.AuthenticateSSHUserResponse_TrustedCerts{
			ClusterName:     signer.ClusterName,
			AuthorizedKeys:  signer.AuthorizedKeys,
			TlsCertificates: signer.TLSCertificates,
		})
	}
	return resp
}

// CLILoginResponseFromProto converts the proto representation of
// CLILoginResponse to its native representation.
func CLILoginResponseFromProto(resp *proto.AuthenticateSSHUserResponse) *CLILoginResponse {
	r := &CLILoginResponse{
		Username:                   resp.Username,
		Cert:                       resp.Cert,
		TLSCert:                    resp.TlsCert,
		SAMLSingleLogoutEnabled:    resp.SamlSingleLogoutEnabled,
		MFAToken:                   resp.MfaToken,
		BrowserMFAWebauthnResponse: wantypes.CredentialAssertionResponseFromProto(resp.BrowserMfaWebauthnResponse),
	}
	if resp.ClientOptions != nil {
		r.ClientOptions = ClientOptions{
			DefaultRelayAddr: resp.ClientOptions.DefaultRelayAddr,
		}
	}
	r.HostSigners = make([]TrustedCerts, 0, len(resp.HostSigners))
	for _, signer := range resp.HostSigners {
		r.HostSigners = append(r.HostSigners, TrustedCerts{
			ClusterName:     signer.ClusterName,
			AuthorizedKeys:  signer.AuthorizedKeys,
			TLSCertificates: signer.TlsCertificates,
		})
	}
	return r
}

// ClientI is a client to Auth service
type ClientI interface {
	IdentityService
	ProvisioningService
	services.Trust
	events.AuditLogSessionStreamer
	events.Streamer
	apievents.Emitter
	services.Presence
	services.Access
	services.DynamicAccess
	services.DynamicAccessOracle
	services.Restrictions
	services.Applications
	services.Databases
	services.DatabaseServices
	services.Kubernetes
	services.WindowsDesktops
	services.SAMLIdPServiceProviders
	services.UserGroups
	WebService
	services.Status
	services.ClusterConfiguration
	services.AutoUpdateServiceGetter
	services.SessionTrackerService
	services.ConnectionsDiagnostic
	services.Integrations
	services.KubeWaitingContainer
	services.Notifications
	services.VnetConfigGetter
	services.HealthCheckConfig
	types.Events
	services.ScopedAccessClientGetter
	services.SubCAServiceGetter
	services.StaticHostUser
	services.ScopedTokenUpstream

	// ListUnifiedInstances returns a paginated list of unified instances (teleport instances and bot instances).
	ListUnifiedInstances(ctx context.Context, req *inventoryv1.ListUnifiedInstancesRequest) (*inventoryv1.ListUnifiedInstancesResponse, error)

	// UpsertProxyServerWithoutReturn registers a proxy server heartbeat.
	// The upserted server is not returned because the HTTP fallback path
	// cannot provide it.
	//
	// TODO(noah): DELETE IN v20.0.0 — replace with a returning variant once
	// the HTTP fallback is removed.
	UpsertProxyServerWithoutReturn(ctx context.Context, s types.Server) error

	types.WebSessionsGetter
	services.WebToken

	DynamicDesktopClient() *dynamicwindows.Client
	GetDynamicWindowsDesktop(ctx context.Context, name string) (types.DynamicWindowsDesktop, error)
	ListDynamicWindowsDesktops(ctx context.Context, pageSize int, pageToken string) ([]types.DynamicWindowsDesktop, string, error)

	LinuxDesktopClient() *linuxdesktop.Client
	GetLinuxDesktop(ctx context.Context, name string) (*linuxdesktopv1.LinuxDesktop, error)

	// TrustClient returns a client to the Trust service.
	TrustClient() trustpb.TrustServiceClient

	// DevicesClient returns a Device Trust client.
	// Clients connecting to non-Enterprise clusters, or older Teleport versions,
	// still get a client when calling this method, but all RPCs will return
	// "not implemented" errors (as per the default gRPC behavior).
	DevicesClient() devicepb.DeviceTrustServiceClient

	// LoginRuleClient returns a client to the Login Rule gRPC service.
	// Clients connecting to non-Enterprise clusters, or older Teleport versions,
	// still get a client when calling this method, but all RPCs will return
	// "not implemented" errors (as per the default gRPC behavior).
	LoginRuleClient() loginrulepb.LoginRuleServiceClient

	// AccessGraphClient returns a client to the Access Graph gRPC service.
	AccessGraphClient() accessgraphv1.AccessGraphServiceClient
	ResourceStatsClient() accessgraphstatsv1.SessionRecordingServiceClient

	AccessGraphSecretsScannerClient() accessgraphsecretsv1pb.SecretsScannerServiceClient

	// IntegrationAWSOIDCClient returns a client to the Integration AWS OIDC gRPC service.
	IntegrationAWSOIDCClient() integrationv1.AWSOIDCServiceClient

	// IntegrationAWSRolesAnywhereClient returns a client to the Integration AWS OIDC gRPC service.
	IntegrationAWSRolesAnywhereClient() integrationv1.AWSRolesAnywhereServiceClient

	// UserTasksServiceClient returns an User Task service client.
	UserTasksServiceClient() *usertask.Client

	// NewKeepAliver returns a new instance of keep aliver
	NewKeepAliver(ctx context.Context) (types.KeepAliver, error)

	// RotateCertAuthority starts or restarts certificate authority rotation process.
	RotateCertAuthority(ctx context.Context, req types.RotateRequest) error

	// RotateExternalCertAuthority rotates external certificate authority,
	// this method is used to update only public keys and certificates of the
	// the certificate authorities of trusted clusters.
	RotateExternalCertAuthority(ctx context.Context, ca types.CertAuthority) error

	// ValidateTrustedCluster validates trusted cluster token with
	// main cluster, in case if validation is successful, main cluster
	// adds remote cluster
	ValidateTrustedCluster(context.Context, *ValidateTrustedClusterRequest) (*ValidateTrustedClusterResponse, error)

	// GetDomainName returns auth server cluster name
	GetDomainName(ctx context.Context) (string, error)

	// GetClusterCACert returns the PEM-encoded TLS certs for the local cluster.
	// If the cluster has multiple TLS certs, they will all be concatenated.
	GetClusterCACert(ctx context.Context) (*proto.GetClusterCACertResponse, error)

	// GenerateHostCerts generates new host certificates (signed
	// by the host certificate authority) for a node
	GenerateHostCerts(context.Context, *proto.HostCertsRequest) (*proto.Certs, error)
	// GenerateOpenSSHCert signs a SSH certificate with OpenSSH CA that
	// can be used to connect to Agentless nodes.
	GenerateOpenSSHCert(ctx context.Context, req *proto.OpenSSHCertRequest) (*proto.OpenSSHCert, error)
	// AuthenticateWebUser authenticates web user, creates and  returns web session
	// in case if authentication is successful
	AuthenticateWebUser(ctx context.Context, req AuthenticateUserRequest) (types.WebSession, error)
	// AuthenticateSSHUser authenticates SSH console user, creates and  returns a pair of signed TLS and SSH
	// short-lived certificates as a result
	AuthenticateSSHUser(ctx context.Context, req AuthenticateSSHRequest) (*CLILoginResponse, error)

	// Ping gets basic info about the auth server.
	Ping(ctx context.Context) (proto.PingResponse, error)

	// CreateAppSession creates an application web session. Application web
	// sessions represent a browser session the client holds.
	CreateAppSession(context.Context, *proto.CreateAppSessionRequest) (types.WebSession, error)

	// CreateSnowflakeSession creates a Snowflake web session. Snowflake web
	// sessions represent Database Access Snowflake session the client holds.
	CreateSnowflakeSession(context.Context, types.CreateSnowflakeSessionRequest) (types.WebSession, error)

	// GenerateDatabaseCert generates a client certificate used by a database
	// service to authenticate with the database instance, or a server certificate
	// for configuring a self-hosted database, depending on the requester_name.
	GenerateDatabaseCert(context.Context, *proto.DatabaseCertRequest) (*proto.DatabaseCertResponse, error)

	// GetWebSession queries the existing web session described with req.
	// Implements ReadAccessPoint.
	GetWebSession(ctx context.Context, req types.GetWebSessionRequest) (types.WebSession, error)

	// GetWebToken queries the existing web token described with req.
	// Implements ReadAccessPoint.
	GetWebToken(ctx context.Context, req types.GetWebTokenRequest) (types.WebToken, error)

	// GenerateAWSOIDCToken generates a token to be used to execute an AWS OIDC Integration action
	// with the scoped or unscoped integration named in the request.
	GenerateAWSOIDCToken(ctx context.Context, req *integrationv1.GenerateAWSOIDCTokenRequest) (string, error)

	// RangeApplicationServersWithName returns an iterator over the scoped and
	// unscoped application servers of the application with the given name.
	RangeApplicationServersWithName(ctx context.Context, appName string) iter.Seq2[types.AppServer, error]

	// GenerateAzureOIDCToken generates a token to be used to execute an Azure OIDC Integration action.
	GenerateAzureOIDCToken(ctx context.Context, integration string) (string, error)

	// ResetAuthPreference resets cluster auth preference to defaults.
	ResetAuthPreference(ctx context.Context) error

	// ResetClusterNetworkingConfig resets cluster networking configuration to defaults.
	ResetClusterNetworkingConfig(ctx context.Context) error

	// ResetSessionRecordingConfig resets session recording configuration to defaults.
	ResetSessionRecordingConfig(ctx context.Context) error

	// GenerateWindowsDesktopCert generates client smartcard certificate used
	// by an RDP client to authenticate with Windows.
	GenerateWindowsDesktopCert(context.Context, *proto.WindowsDesktopCertRequest) (*proto.WindowsDesktopCertResponse, error)
	// GenerateCertAuthorityCRL generates an empty CRL for a CA.
	GenerateCertAuthorityCRL(context.Context, types.CertAuthType) ([]byte, error)

	// GetInventoryStatus gets basic status info about instance inventory.
	GetInventoryStatus(ctx context.Context, req *proto.InventoryStatusRequest) (*proto.InventoryStatusSummary, error)

	// PingInventory attempts to trigger a downstream ping against a connected instance.
	PingInventory(ctx context.Context, req proto.InventoryPingRequest) (proto.InventoryPingResponse, error)

	// SubmitUsageEvent submits an external usage event.
	SubmitUsageEvent(ctx context.Context, req *proto.SubmitUsageEventRequest) error

	// GetLicense returns the license used to start Teleport Enterprise
	GetLicense(ctx context.Context) (string, error)

	// ListReleases returns a list of Teleport Enterprise releases
	ListReleases(ctx context.Context) ([]*types.Release, error)

	// PluginsClient returns a Plugins client.
	// Clients connecting to non-Enterprise clusters, or older Teleport versions,
	// still get a plugins client when calling this method, but all RPCs will return
	// "not implemented" errors (as per the default gRPC behavior).
	PluginsClient() pluginspb.PluginServiceClient

	// SAMLIdPClient returns a SAML IdP client.
	// Clients connecting to non-Enterprise clusters, or older Teleport versions,
	// still get a SAML IdP client when calling this method, but all RPCs will return
	// "not implemented" errors (as per the default gRPC behavior).
	SAMLIdPClient() samlidppb.SAMLIdPServiceClient

	// OktaClient returns an Okta client.
	// Clients connecting to non-Enterprise clusters, or older Teleport versions,
	// still get an Okta client when calling this method, but all RPCs will return
	// "not implemented" errors (as per the default gRPC behavior).
	OktaClient() services.Okta

	// SCIMClient returns a client for the SCIM provisioning service. Clients
	// connecting to OSS clusters will still get a client when calling this method,
	// but the back-end service will fail all requests with "Not Implemented" as per the
	// default GRPC behavior.
	SCIMClient() services.SCIM

	// AccessListClient returns an access list client.
	// Clients connecting to older Teleport versions still get an access list client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	AccessListClient() services.AccessLists

	// AccessMonitoringRuleClient returns an access monitoring rule client.
	// Clients connecting to older Teleport versions still get an access list client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	AccessMonitoringRuleClient() services.AccessMonitoringRules

	// ClientIPRestrictionClient returns a client IP restriction client.
	// Clients connecting to older Teleport versions still get a client when calling
	// this method, but all RPCs will return "not implemented" errors (as per the
	// default gRPC behavior).
	ClientIPRestrictionClient() clientiprestrictionv1.ClientIPRestrictionServiceClient

	// MCPOAuthClientSecretClient returns an MCP OAuth client secret client.
	MCPOAuthClientSecretClient() appv1pb.MCPOAuthClientSecretServiceClient

	// DatabaseObjectImportRuleClient returns a database object import rule client.
	DatabaseObjectImportRuleClient() dbobjectimportrulev1.DatabaseObjectImportRuleServiceClient

	// DatabaseObjectsClient returns a database object client.
	DatabaseObjectsClient() *databaseobject.Client

	// SecReportsClient returns a client for security reports.
	// Clients connecting to  older Teleport versions, still get an access list client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	SecReportsClient() *secreport.Client

	// BotServiceClient returns a client for the Machine ID Bot Service.
	// Clients connecting to older Teleport versions, still get a bot service client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	BotServiceClient() machineidv1pb.BotServiceClient

	// BotInstanceServiceClient returns a client for interacting with Machine ID
	// Bot Instances.
	// Clients connecting to older Teleport versions, still get a bot service client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	BotInstanceServiceClient() machineidv1pb.BotInstanceServiceClient

	// WorkloadIdentityResourceServiceClient returns a client for interacting
	// with workload identity resources.
	// Clients connecting to  older Teleport versions, still get an access list
	// client when calling this method, but all RPCs will return "not
	// implemented" errors (as per the default gRPC behavior).
	WorkloadIdentityResourceServiceClient() workloadidentityv1pb.WorkloadIdentityResourceServiceClient

	// UserLoginStateClient returns a user login state client.
	// Clients connecting to older Teleport versions still get a user login state client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	UserLoginStateClient() services.UserLoginStates

	// DiscoveryConfigClient returns a DiscoveryConfig client.
	// Clients connecting to older Teleport versions, still get an DiscoveryConfig client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	DiscoveryConfigClient() services.DiscoveryConfigWithStatusUpdater

	// CrownJewelServiceClient returns a Crown Jewel service client.
	CrownJewelServiceClient() *crownjewel.Client

	// ResourceUsageClient returns a resource usage service client.
	// Clients connecting to non-Enterprise clusters, or older Teleport versions,
	// still get a client when calling this method, but all RPCs will return
	// "not implemented" errors (as per the default gRPC behavior).
	ResourceUsageClient() resourceusagepb.ResourceUsageServiceClient

	// ExternalAuditStorageClient returns an External Audit Storage client.
	// Clients connecting to non-Enterprise clusters, or older Teleport versions,
	// still get a client when calling this method, but all RPCs will return
	// "not implemented" errors (as per the default gRPC behavior).
	ExternalAuditStorageClient() *externalauditstorage.Client

	// WorkloadIdentityIssuanceClient returns a workload identity issuance service client.
	// Clients connecting to  older Teleport versions, still get a client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	WorkloadIdentityIssuanceClient() workloadidentityv1pb.WorkloadIdentityIssuanceServiceClient

	// AppIssuanceClient returns an app issuance service client.
	AppIssuanceClient() appv1pb.AppIssuanceServiceClient

	// NotificationServiceClient returns a notification service client.
	// Clients connecting to  older Teleport versions, still get a client
	// when calling this method, but all RPCs will return "not implemented" errors
	// (as per the default gRPC behavior).
	NotificationServiceClient() notificationsv1.NotificationServiceClient

	// ClusterConfigClient returns a Cluster Configuration client.
	// Clients connecting to non-Enterprise clusters, or older Teleport versions,
	// still get a client when calling this method, but all RPCs will return
	// "not implemented" errors (as per the default gRPC behavior).
	ClusterConfigClient() clusterconfigpb.ClusterConfigServiceClient

	// VnetConfigServiceClient returns a VnetConfig service client.
	// Clients connecting to older Teleport versions still get a client when calling this method, but all RPCs
	// will return "not implemented" errors (as per the default gRPC behavior).
	VnetConfigServiceClient() vnet.VnetConfigServiceClient

	// StableUNIXUsersClient returns a client for the stable UNIX users API.
	StableUNIXUsersClient() stableunixusersv1.StableUNIXUsersServiceClient

	// MFAServiceClient returns a client for the MFA service.
	MFAServiceClient() mfav1.MFAServiceClient //nolint:staticcheck // TODO(danielashare): Remove once all clients have migrated to MFAServiceClientV2.

	// MFAServiceClientV2 returns a client for the MFA v2 service.
	MFAServiceClientV2() mfav2.MFAServiceClient

	// CloneHTTPClient creates a new HTTP client with the same configuration.
	CloneHTTPClient(params ...roundtrip.ClientParam) (*HTTPClient, error)

	// GetResources returns a paginated list of resources.
	GetResources(ctx context.Context, req *proto.ListResourcesRequest) (*proto.ListResourcesResponse, error)

	// GetUserPreferences returns the user preferences for a given user.
	GetUserPreferences(ctx context.Context, req *userpreferencesv1.GetUserPreferencesRequest) (*userpreferencesv1.GetUserPreferencesResponse, error)

	// UpsertUserPreferences creates or updates user preferences for a given username.
	UpsertUserPreferences(ctx context.Context, req *userpreferencesv1.UpsertUserPreferencesRequest) error

	// ListAllAccessRequests is a helper for using the ListAccessRequests API's additional sort order/index features without
	// mucking about with pagination. It also implements backwards-comatibility with older control planes that only
	// support GetAccessRequests.
	ListAllAccessRequests(ctx context.Context, req *proto.ListAccessRequestsRequest) ([]*types.AccessRequestV3, error)

	// ListUnifiedResources returns a paginated list of unified resources.
	ListUnifiedResources(ctx context.Context, req *proto.ListUnifiedResourcesRequest) (*proto.ListUnifiedResourcesResponse, error)

	// GetSSHTargets gets all servers that would match an equivalent ssh dial request. Note that this method
	// returns all resources directly accessible to the user *and* all resources available via 'SearchAsRoles',
	// which is what we want when handling things like ambiguous host errors and resource-based access requests,
	// but may result in confusing behavior if it is used outside of those contexts.
	GetSSHTargets(ctx context.Context, req *proto.GetSSHTargetsRequest) (*proto.GetSSHTargetsResponse, error)

	// ResolveSSHTarget returns the server that would be resolved in an equivalent ssh dial request.
	ResolveSSHTarget(ctx context.Context, req *proto.ResolveSSHTargetRequest) (*proto.ResolveSSHTargetResponse, error)

	// PerformMFACeremony retrieves an MFA challenge from the server with the given challenge extensions
	// and prompts the user to answer the challenge with the given promptOpts, and ultimately returning
	// an MFA challenge response for the user.
	PerformMFACeremony(ctx context.Context, challengeRequest *proto.CreateAuthenticateChallengeRequest, promptOpts ...mfa.PromptOpt) (*proto.MFAAuthenticateResponse, error)

	// GetClusterAccessGraphConfig retrieves the cluster Access Graph configuration from Auth server.
	GetClusterAccessGraphConfig(ctx context.Context) (*clusterconfigpb.AccessGraphConfig, error)

	// GenerateAppToken creates a JWT token with application access.
	GenerateAppToken(ctx context.Context, req types.GenerateAppTokenRequest) (string, error)

	// IntegrationsClient returns integrations client.
	IntegrationsClient() integrationv1.IntegrationServiceClient

	// GitServerClient returns git server client.
	GitServerClient() *gitserver.Client

	// GitServerReadOnlyClient returns the read-only client for Git servers.
	GitServerReadOnlyClient() gitserver.ReadOnlyClient

	// ListRequestableRoles is a paginated requestable role getter.
	ListRequestableRoles(ctx context.Context, req *proto.ListRequestableRolesRequest) (*proto.ListRequestableRolesResponse, error)

	// RecordingMetadataServiceClient returns a client for the session recording
	// metadata service.
	RecordingMetadataServiceClient() recordingmetadatav1.RecordingMetadataServiceClient

	// SummarizerServiceClient returns a client for the session recording
	// summarizer service.
	SummarizerServiceClient() summarizerv1.SummarizerServiceClient

	// ScopedRoleReader returns a read-only scoped role client. Having this method lets us reduce the surface
	// are of the scoped access API available in agent access points to only what is necessary.
	ScopedRoleReader() services.ScopedRoleReader

	// DelegationSessionServiceClient returns a client for the delegation
	// session service.
	DelegationSessionServiceClient() delegationv1.DelegationSessionServiceClient

	// SessionSearchServiceClient returns a client for the session search
	// service.
	SessionSearchServiceClient() sessionsearchv1pb.SessionSearchServiceClient

	// BeamServiceClient returns a client for the beam service.
	BeamServiceClient() beamsv1.BeamServiceClient

	// PhaseServiceClient returns a client for the Phase service.
	PhaseServiceClient() beamsv1.PhaseServiceClient

	// BeamReplayServiceClient returns a client for the beam replay service.
	BeamReplayServiceClient() beamsv1.BeamReplayServiceClient

	// LLMUsageClient returns a client for the LLM usage service.
	LLMUsageClient() *client.LLMUsageClient

	// UserExternalCredentialClient returns a client for the user external
	// credential service.
	UserExternalCredentialClient() usercredpb.UserExternalCredentialServiceClient
}

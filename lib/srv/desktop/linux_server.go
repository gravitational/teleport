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

package desktop

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gravitational/trace"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/jonboulle/clockwork"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/gravitational/teleport"
	apidefaults "github.com/gravitational/teleport/api/defaults"
	tdpbv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/desktop/v1"
	linuxdesktopv1pb "github.com/gravitational/teleport/api/gen/proto/go/teleport/linuxdesktop/v1"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/api/types/events"
	"github.com/gravitational/teleport/lib/auth"
	"github.com/gravitational/teleport/lib/auth/authclient"
	"github.com/gravitational/teleport/lib/auth/linuxdesktop/linuxdesktopv1"
	"github.com/gravitational/teleport/lib/authz"
	"github.com/gravitational/teleport/lib/defaults"
	libevents "github.com/gravitational/teleport/lib/events"
	"github.com/gravitational/teleport/lib/events/recorder"
	"github.com/gravitational/teleport/lib/inventory"
	"github.com/gravitational/teleport/lib/limiter"
	"github.com/gravitational/teleport/lib/reversetunnel"
	"github.com/gravitational/teleport/lib/services"
	"github.com/gravitational/teleport/lib/session"
	"github.com/gravitational/teleport/lib/srv"
	"github.com/gravitational/teleport/lib/srv/desktop/rdp/rdpclient"
	"github.com/gravitational/teleport/lib/srv/desktop/tdp"
	"github.com/gravitational/teleport/lib/srv/desktop/tdp/protocol/tdpb"
	"github.com/gravitational/teleport/lib/srv/desktop/x11"
	"github.com/gravitational/teleport/lib/tlsca"
	"github.com/gravitational/teleport/lib/utils"
	logutils "github.com/gravitational/teleport/lib/utils/log"
	hostuser "github.com/gravitational/teleport/session/host/user"
	"github.com/gravitational/teleport/session/reexec"
)

// LinuxService implements the Linux desktop access service.
//
// This service accepts mTLS connections from the proxy, starts X11 backend
// and translates X11 protocol messages to TDPB.
type LinuxService struct {
	cfg        LinuxServiceConfig
	middleware *auth.Middleware

	// clusterName is the cached local cluster name, to avoid calling
	// cfg.AccessPoint.GetClusterName multiple times.
	clusterName string

	// auditCache caches information from shared directory
	// TDP messages that are needed for
	// creating shared directory audit events.
	auditCache sharedDirectoryAuditCache

	closeCtx context.Context
	close    func()

	heartbeat *srv.HeartbeatV2
}

// LinuxServiceConfig contains all necessary configuration values for a
// LinuxService.
type LinuxServiceConfig struct {
	// Logger is the logger for the service.
	Logger *slog.Logger
	// Clock provides current time.
	Clock        clockwork.Clock
	DataDir      string
	LicenseStore rdpclient.LicenseStore
	// Authorizer is used to authorize requests.
	Authorizer authz.Authorizer
	// LockWatcher is used to monitor for new locks.
	LockWatcher *services.LockWatcher
	// Emitter emits audit log events.
	Emitter events.Emitter
	// TLS is the TLS server configuration.
	TLS *tls.Config
	// AccessPoint is the Auth API client (with caching).
	AccessPoint authclient.LinuxDesktopAccessPoint
	// AuthClient is the Auth API client (without caching).
	AuthClient authclient.ClientI
	// InventoryHandle is used to send linux desktop heartbeats via the inventory control stream.
	InventoryHandle inventory.DownstreamHandle
	// ConnLimiter limits the number of active connections per client IP.
	ConnLimiter *limiter.ConnectionsLimiter
	// Heartbeat contains configuration for service heartbeats.
	Heartbeat HeartbeatConfig
	// Hostname of the Linux desktop service
	Hostname string
	// ConnectedProxyGetter gets the proxies teleport is connected to.
	ConnectedProxyGetter *reversetunnel.ConnectedProxyGetter
	Labels               map[string]string
	ChildLogConfig       *srv.ChildLogConfig

	// Filters used to limit available sessions
	IncludedSessions *regexp.Regexp
	ExcludedSessions *regexp.Regexp

	// SessionWrapper is an optional path to the X session wrapper script used to
	// launch sessions (e.g. /etc/X11/Xsession). When empty, a set of well-known
	// wrapper paths is probed.
	SessionWrapper string
}

func (cfg *LinuxServiceConfig) CheckAndSetDefaults() error {
	if cfg.Authorizer == nil {
		return trace.BadParameter("LinuxServiceConfig is missing Authorizer")
	}
	if cfg.LockWatcher == nil {
		return trace.BadParameter("LinuxServiceConfig is missing LockWatcher")
	}
	if cfg.Emitter == nil {
		return trace.BadParameter("LinuxServiceConfig is missing Emitter")
	}
	if cfg.TLS == nil {
		return trace.BadParameter("LinuxServiceConfig is missing TLS")
	}
	if cfg.AccessPoint == nil {
		return trace.BadParameter("LinuxServiceConfig is missing AccessPoint")
	}
	if cfg.AuthClient == nil {
		return trace.BadParameter("LinuxServiceConfig is missing AuthClient")
	}
	if cfg.InventoryHandle == nil {
		return trace.BadParameter("LinuxServiceConfig is missing InventoryHandle")
	}
	if cfg.ConnLimiter == nil {
		return trace.BadParameter("LinuxServiceConfig is missing ConnLimiter")
	}
	if cfg.ConnectedProxyGetter == nil {
		return trace.BadParameter("LinuxServiceConfig is missing ConnectedProxyGetter")
	}
	if cfg.ChildLogConfig == nil {
		return trace.BadParameter("LinuxServiceConfig is missing ChildLogConfig")
	}

	cfg.Logger = cmp.Or(cfg.Logger, slog.With(teleport.ComponentKey, teleport.ComponentLinuxDesktop))
	cfg.Clock = cmp.Or(cfg.Clock, clockwork.NewRealClock())

	return nil
}

// NewLinuxService initializes a new LinuxService.
//
// To start serving connections, call Serve.
// When done serving connections, call Close.
func NewLinuxService(cfg LinuxServiceConfig) (*LinuxService, error) {
	if os.Geteuid() != 0 {
		cfg.Logger.WarnContext(context.Background(), "Teleport is not running as root. Starting Linux desktop session as different user will fail")
	}
	if !rdpclient.EncodeQOIZAvailable() {
		return nil, trace.BadParameter("Teleport was built without required desktop_access_rdp tag")
	}
	if !x11.IsBackendPresent() {
		cfg.Logger.WarnContext(context.Background(), "Backend is not installed, Linux desktops sessions will fail to start until it's fixed", "backend", x11.BackendName())
	}
	if err := cfg.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	clusterName, err := cfg.AccessPoint.GetClusterName(context.TODO())
	if err != nil {
		return nil, trace.Wrap(err, "fetching cluster name")
	}

	ctx, close := context.WithCancel(context.Background())
	s := &LinuxService{
		cfg: cfg,
		middleware: &auth.Middleware{
			ClusterName:   clusterName.GetClusterName(),
			AcceptedUsage: []string{teleport.UsageLinuxDesktopOnly},
		},
		clusterName: clusterName.GetClusterName(),
		closeCtx:    ctx,
		close:       close,
		auditCache:  newSharedDirectoryAuditCache(),
	}

	if err := s.startServiceHeartbeat(); err != nil {
		return nil, trace.Wrap(err)
	}

	xgb.Logger = slog.NewLogLogger(cfg.Logger.Handler(), logutils.TraceLevel)

	return s, nil
}

func (s *LinuxService) startServiceHeartbeat() error {
	heartbeat, err := srv.NewLinuxDesktopHeartbeat(srv.HeartbeatV2Config[*linuxdesktopv1pb.LinuxDesktop]{
		InventoryHandle: s.cfg.InventoryHandle,
		Announcer:       s.cfg.AccessPoint,
		GetResource: func(ctx context.Context) (*linuxdesktopv1pb.LinuxDesktop, error) {
			desktop, err := linuxdesktopv1.NewLinuxDesktop(s.cfg.Heartbeat.HostUUID, linuxdesktopv1pb.LinuxDesktopSpec_builder{
				Addr:     s.cfg.Heartbeat.PublicAddr,
				Hostname: s.cfg.Hostname,
				ProxyIds: s.cfg.ConnectedProxyGetter.GetProxyIDs(),
			}.Build())
			if err != nil {
				return nil, trace.Wrap(err)
			}
			desktop.GetMetadata().SetExpires(timestamppb.New(s.cfg.Clock.Now().Add(5 * time.Minute)))
			desktop.GetMetadata().SetLabels(s.cfg.Labels)
			return desktop, nil
		},
		AnnounceInterval: apidefaults.ServerAnnounceTTL/2 + utils.RandomDuration(apidefaults.ServerAnnounceTTL/10),
		PollInterval:     defaults.HeartbeatCheckPeriod,
		OnHeartbeat:      s.cfg.Heartbeat.OnHeartbeat,
	})
	if err != nil {
		return trace.Wrap(err)
	}

	s.heartbeat = heartbeat

	go func() {
		if err := heartbeat.Run(); err != nil {
			s.cfg.Logger.ErrorContext(s.closeCtx, "service heartbeat ended", "error", err)
		}
	}()
	return nil
}

// Close instructs the server to stop accepting new connections and abort all
// established ones. Close does not wait for the connections to be finished.
func (s *LinuxService) Close() error {
	s.close()

	if s.heartbeat != nil {
		s.heartbeat.Close()
	}

	return nil
}

type tracker struct {
	mu           sync.Mutex
	lastActivity time.Time
	clock        clockwork.Clock
}

func (t *tracker) GetClientLastActive() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastActivity
}

func (t *tracker) UpdateClientActivity() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastActivity = t.clock.Now()
}

// linuxSession encapsulates all state for a single Linux desktop session.
type linuxSession struct {
	service     *LinuxService
	log         *slog.Logger
	ctx         context.Context
	errGroup    *errgroup.Group
	tdpConn     *tdp.Conn
	auditedConn tdp.MessageReadWriteCloser
	sessionID   session.ID
	authCtx     *authz.Context
	identity    tlsca.Identity
	desktop     *linuxdesktopv1pb.LinuxDesktop
	netConfig   types.ClusterNetworkingConfig
	authPref    types.AuthPreference

	backend       *x11.Backend
	xsessions     map[string]string
	recorder      libevents.SessionPreparerRecorder
	recordSession bool
	audit         *desktopSessionAuditor
	track         tracker
	cmd           *reexec.CommandExecutor

	resizeMu       sync.Mutex
	screenSize     xproto.Rectangle
	sendFullScreen bool

	sessionStarted bool
	username       string
	allowClipboard bool

	loginMetrics *metricRecorder
}

func (sess *linuxSession) handleClipboardData(data []byte) {
	if !sess.allowClipboard {
		return
	}
	sess.auditedConn.WriteMessage(&tdpb.ClipboardData{
		Data: data,
	})
}

// Serve starts serving TLS connections for plainLis. plainLis should be a TCP
// listener and Serve will handle TLS internally.
func (s *LinuxService) Serve(plainLis net.Listener) error {
	lis := tls.NewListener(plainLis, s.cfg.TLS)
	defer lis.Close()
	for {
		select {
		case <-s.closeCtx.Done():
			return trace.Wrap(s.closeCtx.Err())
		default:
		}
		conn, err := lis.Accept()
		if err != nil {
			if utils.IsOKNetworkError(err) || trace.IsConnectionProblem(err) {
				return nil
			}
			return trace.Wrap(err)
		}
		proxyConn, ok := conn.(*tls.Conn)
		if !ok {
			conn.Close()
			return trace.ConnectionProblem(nil, "Got %T from TLS listener, expected *tls.Conn", conn)
		}

		go s.handleConnection(proxyConn)
	}
}

func (s *LinuxService) handleConnection(proxyConn *tls.Conn) {
	log := s.cfg.Logger

	login := newLinuxMetricRecorder(s.cfg.Clock, s.cfg.Heartbeat.HostUUID)

	// Ensure TLS handshake is complete so that we can the read ALPN result.
	if err := proxyConn.Handshake(); err != nil {
		login.failure()
		log.ErrorContext(context.Background(), "Failed to complete TLS handshake")
		return
	}

	ctx, cancel := context.WithCancel(s.closeCtx)
	defer cancel()

	tdpConn := tdp.NewConn(proxyConn, tdp.DecoderAdapter(tdpb.DecodePermissive), tdpb.WarningConstructor)
	defer tdpConn.Close()

	// Inline function to enforce that we are centralizing TDP Error sending in this function.
	sendTDPError := func(message string) {
		if err := tdpConn.WriteMessage(&tdpb.Alert{Message: message, Severity: tdpbv1.AlertSeverity_ALERT_SEVERITY_ERROR}); err != nil && !utils.IsOKNetworkError(err) && !trace.IsConnectionProblem(err) {
			log.ErrorContext(ctx, "Failed to send TDPB error message", "error", err, "message", message)
		}
	}

	netConfig, err := s.cfg.AccessPoint.GetClusterNetworkingConfig(ctx)
	if err != nil {
		login.failure()
		log.ErrorContext(ctx, "Failed to get cluster networking config", "error", err)
		sendTDPError("Failed to get cluster networking config")
		return
	}

	// Check connection limits.
	remoteAddr, _, err := net.SplitHostPort(proxyConn.RemoteAddr().String())
	if err != nil {
		login.failure()
		log.ErrorContext(ctx, "Could not parse client IP", "addr", proxyConn.RemoteAddr().String(), "error", err)
		sendTDPError("Internal error.")
		return
	}
	log = log.With("client_ip", remoteAddr)

	sessionID := session.NewID()
	log = log.With("session_id", sessionID)

	if err := s.cfg.ConnLimiter.AcquireConnection(remoteAddr); err != nil {
		login.failure()
		log.WarnContext(ctx, "Connection limit exceeded, rejecting connection")
		sendTDPError("Connection limit exceeded.")
		return
	}
	defer s.cfg.ConnLimiter.ReleaseConnection(remoteAddr)

	// Authenticate the client.
	ctx, err = s.middleware.WrapContextWithUser(ctx, proxyConn)
	if err != nil {
		login.failure()
		log.WarnContext(ctx, "mTLS authentication failed for incoming connection", "error", err)
		sendTDPError("Connection authentication failed.")
		return
	}
	log.DebugContext(ctx, "Authenticated Linux desktop connection")

	authCtx, err := s.cfg.Authorizer.Authorize(ctx)
	if err != nil {
		login.failure()
		log.WarnContext(ctx, "authorization failed for Linux desktop connection", "error", err)
		sendTDPError("Connection authorization failed.")
		return
	}

	authPref, err := s.cfg.AccessPoint.GetAuthPreference(ctx)
	if err != nil {
		login.failure()
		log.ErrorContext(ctx, "failed to get auth preference", "error", err)
		sendTDPError("Failed to get auth preference.")
		return
	}

	desktop, err := s.cfg.AccessPoint.GetLinuxDesktop(ctx, s.cfg.Heartbeat.HostUUID)
	if err != nil {
		login.failure()
		log.ErrorContext(ctx, "failed to get linux desktop", "error", err)
		sendTDPError("Failed to get Linux desktop.")
		return
	}

	errGroup, ctx := errgroup.WithContext(ctx)

	sess := &linuxSession{
		service:        s,
		log:            log,
		ctx:            ctx,
		errGroup:       errGroup,
		tdpConn:        tdpConn,
		auditedConn:    tdpConn,
		sessionID:      sessionID,
		authCtx:        authCtx,
		identity:       authCtx.Identity.GetIdentity(),
		desktop:        desktop,
		netConfig:      netConfig,
		authPref:       authPref,
		allowClipboard: authCtx.Checker.DesktopClipboard(),
		loginMetrics:   login,
	}

	errGroup.Go(sess.run)

	err = errGroup.Wait()
	if err != nil {
		// A no-op if the session was already recorded as a success.
		login.failure()
		sendTDPError(err.Error())
		if !utils.IsOKNetworkError(err) && !trace.IsConnectionProblem(err) {
			log.ErrorContext(ctx, "linux desktop session ended with error", "error", err)
		}
	}
	if sess.cmd != nil {
		sess.cmd.Close()
	}
	if sess.backend != nil {
		sess.backend.Close()
	}
}

func (sess *linuxSession) run() error {
	s := sess.service

	xsessions, err := x11.GetAvailableXSessions(s.cfg.IncludedSessions, s.cfg.ExcludedSessions)
	if err != nil {
		return trace.Wrap(err, "failed to get available xsessions")
	}
	sess.xsessions = xsessions

	var recConfig types.SessionRecordingConfig
	if sess.authCtx.Checker.RecordDesktopSession() {
		recConfig, err = s.cfg.AccessPoint.GetSessionRecordingConfig(sess.ctx)
		if err != nil {
			return trace.Wrap(err, "failed to get session recording config")
		}
		sess.recordSession = recConfig.GetMode() != types.RecordOff
	} else {
		recConfig = types.DefaultSessionRecordingConfig()
		recConfig.SetMode(types.RecordOff)
		sess.log.InfoContext(sess.ctx, "desktop session will not be recorded, user's roles disable recording")
	}
	rec, err := s.newSessionRecorder(recConfig, string(sess.sessionID))
	if err != nil {
		return trace.Wrap(err, "failed to create session recorder")
	}
	sess.recorder = rec

	// Closing the stream writer is needed to flush all recorded data
	// and trigger the upload. Do it in a goroutine since depending on
	// the session size it can take a while, and we don't want to block
	// the client.
	defer func() {
		go func() {
			if err := sess.recorder.Close(context.Background()); err != nil {
				sess.log.ErrorContext(context.Background(), "closing stream writer for desktop", "session_id", sess.sessionID.String(), "error", err)
			}
		}()
	}()

	sess.audit = s.newSessionAuditor(string(sess.sessionID), &sess.identity, "", sess.desktop)

	// Adapt send /receive handlers to run as Interceptors.
	asInterceptor := func(handler func(tdp.Message) error) tdp.Interceptor {
		return func(message tdp.Message) ([]tdp.Message, error) {
			return []tdp.Message{message}, handler(message)
		}
	}

	delay := timer()
	sendInterceptor := asInterceptor(makeTDPSendAuditor(sess.ctx, s, s.cfg.Clock, s.cfg.Logger, sess.recorder, delay, sess.audit))
	receiveInterceptor := asInterceptor(makeTDPReceiveAuditor(sess.ctx, s, s.cfg.Clock, s.cfg.Logger, sess.recorder, delay, sess.audit))
	auditedConn := tdp.NewReadWriteInterceptor(sess.tdpConn, receiveInterceptor, sendInterceptor)

	// Watch for the first screen fragment sent back to the proxy in order to
	// record the connect latency.
	sess.auditedConn = tdp.NewReadWriteInterceptor(auditedConn, nil /* No read handler needed */, sess.loginMetrics.intercept)

	sess.track = tracker{clock: s.cfg.Clock}
	sess.track.UpdateClientActivity()

	if err := sess.startMonitor(); err != nil {
		startEvent := sess.audit.makeLinuxSessionStart(err)
		s.record(sess.ctx, sess.recorder, startEvent)
		s.emit(sess.ctx, startEvent)
		return trace.Wrap(err, "failed to start connection monitor")
	}

	defer func() {
		if sess.sessionStarted {
			endEvent := sess.audit.makeLinuxSessionEnd(sess.recordSession)
			s.record(context.Background(), sess.recorder, endEvent)
			s.emit(context.Background(), endEvent)
		}
		sess.audit.teardown(context.Background())
	}()

	// Buffer the result so the goroutine can exit if the session ends first.
	errCh := make(chan error, 1)
	go func() {
		errCh <- sess.messageLoop()
	}()

	select {
	case err := <-errCh:
		return trace.Wrap(err)
	case <-sess.ctx.Done():
		return trace.Wrap(sess.ctx.Err())
	}
}

func (sess *linuxSession) startMonitor() error {
	s := sess.service
	monitorCfg := srv.MonitorConfig{
		Context:               sess.ctx,
		Conn:                  sess.tdpConn,
		Clock:                 s.cfg.Clock,
		ClientIdleTimeout:     sess.authCtx.Checker.AdjustClientIdleTimeout(sess.netConfig.GetClientIdleTimeout()),
		DisconnectExpiredCert: sess.authCtx.GetDisconnectCertExpiry(sess.authPref),
		Logger:                s.cfg.Logger,
		Emitter:               s.cfg.Emitter,
		EmitterContext:        s.closeCtx,
		LockWatcher:           s.cfg.LockWatcher,
		LockingMode:           sess.authCtx.Checker.LockingMode(sess.authPref.GetLockingMode()),
		LockTargets:           slices.AppendSeq([]types.LockTarget{{LinuxDesktop: sess.desktop.GetMetadata().GetName()}}, services.LockTargetsFromTLSIdentity(sess.identity)),
		Tracker:               &sess.track,
		TeleportUser:          sess.identity.Username,
		UserOriginClusterName: sess.identity.OriginClusterName,
		ServerID:              s.cfg.Heartbeat.HostUUID,
		IdleTimeoutMessage:    sess.netConfig.GetClientIdleTimeoutMessage(),
		MessageWriter:         &monitorErrorSender{tdpConn: sess.tdpConn},
	}
	return srv.StartMonitor(monitorCfg)
}

func (sess *linuxSession) messageLoop() error {
	for {
		msg, err := sess.auditedConn.ReadMessage()
		if err != nil {
			return trace.Wrap(err)
		}

		// If the message was due to user input, then we update client activity
		// in order to refresh the client_idle_timeout checks.
		//
		// Note: we count some of the directory sharing messages as client activity
		// because we don't want a session to be closed due to inactivity during a large
		// file transfer.
		switch msg.(type) {
		case *tdpb.KeyboardButton, *tdpb.MouseMove, *tdpb.MouseButton, *tdpb.MouseWheel,
			*tdpb.SharedDirectoryAnnounce, *tdpb.SharedDirectoryResponse:

			sess.track.UpdateClientActivity()
		}

		switch msg.(type) {
		case *tdpb.Ping:
		case *tdpb.ClientHello:
			if sess.backend != nil {
				return trace.BadParameter("received second ClientHello")
			}
		default:
			if sess.backend == nil {
				return trace.BadParameter("received message %T before ClientHello", msg)
			}
		}

		switch m := msg.(type) {
		case *tdpb.ClientHello:
			if err := sess.handleClientHello(m); err != nil {
				return trace.Wrap(err)
			}
		case *tdpb.SessionSelection:
			if err := sess.handleSessionSelection((*tdpbv1.SessionSelection)(m)); err != nil {
				return trace.Wrap(err)
			}
		case *tdpb.MouseMove:
			if err := sess.backend.SendMouseMove(int16(m.X), int16(m.Y)); err != nil {
				return trace.Wrap(err, "failed send mouse move.")
			}
		case *tdpb.MouseButton:
			if err := sess.backend.SendMouseButton(byte(m.Button-1), m.Pressed); err != nil {
				return trace.Wrap(err, "failed send mouse button.")
			}
		case *tdpb.MouseWheel:
			f := sess.backend.SendMouseWheel
			if m.Axis == tdpbv1.MouseWheelAxis_MOUSE_WHEEL_AXIS_HORIZONTAL {
				f = sess.backend.SendHorizontalMouseWheel
			}
			if err := f(int(m.Delta)); err != nil {
				return trace.Wrap(err, "failed to send mouse wheel move.")
			}
		case *tdpb.KeyboardButton:
			if err := sess.backend.SendKeyboardButton(uint16(m.KeyCode), m.Pressed); err != nil {
				return trace.Wrap(err, "failed to send keyboard button.")
			}
		case *tdpb.Ping:
			if err := sess.auditedConn.WriteMessage(m); err != nil {
				sess.log.ErrorContext(sess.ctx, "failed to send ping message", "error", err)
				return trace.Wrap(err, "failed to send ping message")
			}
		case *tdpb.ClipboardData:
			if !sess.allowClipboard {
				sess.service.cfg.Logger.DebugContext(context.Background(), "Received clipboard data, but clipboard is disabled")
				continue
			}
			if err := sess.backend.SetClipboardData(m.Data); err != nil {
				return trace.Wrap(err, "failed to set clipboard data")
			}
		case *tdpb.ClientScreenSpec:
			if err := sess.handleClientScreenSpec(m); err != nil {
				return trace.Wrap(err)
			}
		default:
			sess.log.InfoContext(sess.service.closeCtx, "ignoring message", "message", fmt.Sprintf("%T", msg))
		}
	}
}

func (sess *linuxSession) handleClientHello(m *tdpb.ClientHello) error {
	s := sess.service
	sess.username = m.Username
	sess.audit.targetUser = m.Username
	sess.log = sess.log.With("username", m.Username)

	state := sess.authCtx.GetAccessState(sess.authPref)
	if err := sess.authCtx.Checker.CheckAccess(
		types.Resource153ToResourceWithLabels(sess.desktop),
		state,
		services.NewLinuxDesktopLoginMatcher(m.Username)); err != nil {
		startEvent := sess.audit.makeLinuxSessionStart(err)
		s.record(sess.ctx, sess.recorder, startEvent)
		s.emit(sess.ctx, startEvent)
		return trace.Wrap(err, "connection authorization failed")
	}

	backend, err := x11.NewBackend(sess.ctx, x11.Config{
		ClipboardDataReceiver: sess.handleClipboardData,
		Logger:                sess.log,
	})
	if err != nil {
		return trace.Wrap(err, "failed to create backend")
	}
	sess.backend = backend

	if err := sess.changeAuthorityFileOwnership(m); err != nil {
		return trace.Wrap(err)
	}

	if err := s.trackSession(sess.ctx, &sess.identity, m.Username, string(sess.sessionID)); err != nil {
		return trace.Wrap(err, "failed to track session")
	}

	startEvent := sess.audit.makeLinuxSessionStart(nil)
	s.record(context.Background(), sess.recorder, startEvent)
	s.emit(context.Background(), startEvent)

	sess.sessionStarted = true

	if m.ScreenSpec == nil {
		return trace.BadParameter("missing screen spec")
	}

	if m.ScreenSpec.GetWidth() > types.MaxRDPScreenWidth || m.ScreenSpec.GetHeight() > types.MaxRDPScreenHeight {
		return trace.BadParameter("invalid screen size %dx%d, maximum is %dx%d", m.ScreenSpec.GetWidth(), m.ScreenSpec.GetHeight(), types.MaxRDPScreenWidth, types.MaxRDPScreenHeight)
	}

	width := uint16(m.ScreenSpec.GetWidth())
	height := uint16(m.ScreenSpec.GetHeight())
	sess.screenSize.Width = width
	sess.screenSize.Height = height
	if err := sess.backend.Resize(width, height); err != nil {
		return trace.Wrap(err, "failed to resize screen")
	}
	sessions := make([]*tdpbv1.SessionIdentifier, 0, len(sess.xsessions))
	for _, s := range slices.Sorted(maps.Keys(sess.xsessions)) {
		sessions = append(sessions, tdpbv1.SessionIdentifier_builder{
			Name: s,
		}.Build())
	}
	if err := sess.auditedConn.WriteMessage(&tdpb.ServerHello{
		ActivationSpec: tdpbv1.ConnectionActivated_builder{
			IoChannelId:   0,
			UserChannelId: 0,
			ScreenWidth:   m.ScreenSpec.GetWidth(),
			ScreenHeight:  m.ScreenSpec.GetHeight(),
		}.Build(),
		ClipboardEnabled: true,
		Sessions:         sessions,
	}); err != nil {
		return trace.Wrap(err)
	}
	sess.loginMetrics.success()
	sess.errGroup.Go(sess.processScreenChanges)
	sess.errGroup.Go(func() error {
		// Simulate activity to prevent lock screen from activating
		for {
			select {
			case <-sess.ctx.Done():
				return nil
			case <-time.After(30 * time.Second):
			}
			if err := sess.backend.SendNoOpEvent(); err != nil {
				return trace.Wrap(err, "failed to send event event")
			}
		}
	})
	return nil
}

func (sess *linuxSession) changeAuthorityFileOwnership(m *tdpb.ClientHello) error {
	currentUser, err := hostuser.Current()
	if err != nil {
		return trace.Wrap(err, "failed to get current user")
	}
	targetUser, err := hostuser.Lookup(m.Username)
	if err != nil {
		return trace.Wrap(err, "failed to lookup user %s", m.Username)
	}
	if currentUser.Uid == targetUser.Uid {
		return nil
	}

	uid, err := strconv.Atoi(targetUser.Uid)
	if err != nil {
		return trace.Wrap(err, "failed to convert UID")
	}

	gid, err := strconv.Atoi(targetUser.Gid)
	if err != nil {
		return trace.Wrap(err, "failed to convert GID")
	}

	if err := os.Chown(sess.backend.AuthorityFile, uid, gid); err != nil {
		return trace.Wrap(err, "failed to change Xauthority file ownership")
	}
	return nil
}

func (sess *linuxSession) handleSessionSelection(m *tdpbv1.SessionSelection) error {
	if sess.cmd != nil {
		sess.log.WarnContext(sess.ctx, "session already started")
		return sess.auditedConn.WriteMessage(&tdpb.Alert{Message: "Received session selection message but session is already started", Severity: tdpbv1.AlertSeverity_ALERT_SEVERITY_WARNING})
	}
	sessionName := m.GetSession().GetName()
	xsession, ok := sess.xsessions[sessionName]
	if !ok {
		return trace.NotFound("xsession %s not found", sessionName)
	}

	// Connect latency is measured from here
	// (after the user has selected which X session to run)
	sess.loginMetrics.startLatency()

	cmd, err := x11.StartTeleportExecXSession(sess.ctx, &x11.XSessionConfig{
		Logger:         sess.log,
		Command:        xsession,
		SessionWrapper: sess.service.cfg.SessionWrapper,
		Username:       sess.identity.Username,
		Login:          sess.username,
		ChildLogConfig: sess.service.cfg.ChildLogConfig,
		Display:        sess.backend.Display,
		AuthorityFile:  sess.backend.AuthorityFile,
	})
	if err != nil {
		return trace.Wrap(err, "Couldn't start Xsession")
	}
	sess.cmd = cmd
	sess.errGroup.Go(func() error {
		errCh := make(chan error, 1)
		go func() {
			errCh <- cmd.Wait()
		}()
		select {
		case <-sess.ctx.Done():
			return nil
		case err := <-errCh:
			if err != nil {
				return trace.Wrap(err, "xsession was terminated with error")
			}
			return trace.Wrap(errors.New("xsession was terminated"))
		}
	})
	return nil
}

func (sess *linuxSession) handleClientScreenSpec(m *tdpb.ClientScreenSpec) error {
	if m.Width > types.MaxRDPScreenWidth || m.Height > types.MaxRDPScreenHeight {
		return trace.BadParameter("invalid screen size %dx%d, maximum is %dx%d", m.Width, m.Height, types.MaxRDPScreenWidth, types.MaxRDPScreenHeight)
	}
	sess.resizeMu.Lock()
	defer sess.resizeMu.Unlock()
	width := uint16(m.Width)
	height := uint16(m.Height)
	sess.screenSize.Width = width
	sess.screenSize.Height = height
	sess.sendFullScreen = true
	if err := sess.backend.Resize(width, height); err != nil {
		return trace.Wrap(err, "Couldn't resize backend")
	}
	if err := sess.auditedConn.WriteMessage(&tdpb.ServerHello{
		ActivationSpec: tdpbv1.ConnectionActivated_builder{
			ScreenWidth:  m.Width,
			ScreenHeight: m.Height,
		}.Build(),
		ClipboardEnabled: true,
	}); err != nil {
		return trace.Wrap(err)
	}
	return nil
}

const desiredFPS = 25
const frameDelay = time.Second / desiredFPS

func (sess *linuxSession) processScreenChanges() error {
	for {
		start := time.Now()
		size, err := sess.innerProcessScreenChanges()
		if err != nil {
			return trace.Wrap(err)
		}
		delta := time.Since(start)
		if size > 0 {
			sess.log.Log(sess.ctx, logutils.TraceLevel, "Frame encoded", "duration", delta, "size", size)
		}
		select {
		case <-sess.ctx.Done():
			return nil
		case <-sess.service.cfg.Clock.After(frameDelay - delta):
		}
	}
}

func (sess *linuxSession) innerProcessScreenChanges() (int, error) {
	sess.resizeMu.Lock()
	defer sess.resizeMu.Unlock()
	size := 0
	changes, err := sess.backend.GetChanges()
	if err != nil {
		return 0, trace.Wrap(err)
	}
	if sess.sendFullScreen || slices.ContainsFunc(changes, func(change xproto.Rectangle) bool {
		return change.X < 0 || change.Y < 0 ||
			uint16(change.X)+change.Width > sess.screenSize.Width ||
			uint16(change.Y)+change.Height > sess.screenSize.Height
	}) {
		changes = []xproto.Rectangle{
			{
				Width:  sess.screenSize.Width,
				Height: sess.screenSize.Height,
			},
		}
	}
	for _, change := range changes {
		changeSize := int(change.Width) * int(change.Height)
		if changeSize == 0 {
			continue
		}
		size += int(change.Width) * int(change.Height)
		img, err := sess.backend.GetImage(change)
		if err != nil {
			return 0, trace.Wrap(err, "couldn't get image from backend")
		}

		frames, err := rdpclient.EncodeQOIZ(img.Pix, uint16(change.X), uint16(change.Y), change.Width, change.Height) //nolint:staticcheck // SA4023 depends on desktop client build tags.
		//nolint:staticcheck // SA4023. The check appears always-true because EncodeQOIZ always returns err in builds without the desktop client.
		if err != nil {
			return 0, trace.Wrap(err, "couldn't encode image frame")
		}
		for _, frame := range frames {
			if err := sess.auditedConn.WriteMessage(frame); err != nil {
				return 0, trace.Wrap(err)
			}
		}
	}
	sess.sendFullScreen = false
	return size, nil
}

func (s *LinuxService) newSessionRecorder(recConfig types.SessionRecordingConfig, sessionID string) (libevents.SessionPreparerRecorder, error) {
	return recorder.New(recorder.Config{
		SessionID:    session.ID(sessionID),
		ServerID:     s.cfg.Heartbeat.HostUUID,
		Namespace:    apidefaults.Namespace,
		Clock:        s.cfg.Clock,
		ClusterName:  s.clusterName,
		RecordingCfg: recConfig,
		SyncStreamer: s.cfg.AuthClient,
		DataDir:      s.cfg.DataDir,
		Component:    teleport.Component(teleport.ComponentSession, teleport.ComponentLinuxDesktop),
		// Session stream is using server context, not session context,
		// to make sure that session is uploaded even after it is closed
		Context: s.closeCtx,
	})
}

// trackSession creates a session tracker for the given sessionID and
// attributes, and starts a goroutine to continually extend the tracker
// expiration while the session is active. Once the given ctx is closed,
// the tracker will be marked as terminated.
func (s *LinuxService) trackSession(ctx context.Context, id *tlsca.Identity, linuxUser string, sessionID string) error {
	trackerSpec := types.SessionTrackerSpecV1{
		SessionID:   sessionID,
		Kind:        string(types.LinuxDesktopSessionKind),
		State:       types.SessionState_SessionStateRunning,
		Hostname:    s.cfg.Hostname,
		DesktopName: s.cfg.Hostname,
		Address:     s.cfg.Heartbeat.HostUUID,
		ClusterName: s.clusterName,
		Login:       linuxUser,
		Participants: []types.Participant{{
			User:    id.Username,
			Cluster: id.OriginClusterName,
			Scope:   id.ScopePin.GetScope(),
		}},
		HostUser:      id.Username,
		HostUserScope: id.ScopePin.GetScope(),
		Created:       s.cfg.Clock.Now(),
		HostID:        s.cfg.Heartbeat.HostUUID,
	}

	s.cfg.Logger.DebugContext(ctx, "Creating session tracker", "session_id", sessionID)
	tracker, err := srv.NewSessionTracker(ctx, trackerSpec, s.cfg.AuthClient)
	if err != nil {
		return trace.Wrap(err)
	}

	go func() {
		if err := tracker.UpdateExpirationLoop(ctx, s.cfg.Clock); err != nil {
			s.cfg.Logger.WarnContext(ctx, "Failed to update session tracker expiration", "session_id", sessionID, "error", err)
		}
	}()

	context.AfterFunc(ctx, func() {
		if err := tracker.Close(s.closeCtx); err != nil {
			s.cfg.Logger.DebugContext(s.closeCtx, "Failed to close session tracker", "session_id", sessionID)
		}
	})

	return nil
}

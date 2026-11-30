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

package common

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gravitational/trace"
	"golang.org/x/sync/errgroup"

	"github.com/gravitational/teleport"
	"github.com/gravitational/teleport/api/breaker"
	apiclient "github.com/gravitational/teleport/api/client"
	"github.com/gravitational/teleport/api/client/proto"
	apidefaults "github.com/gravitational/teleport/api/defaults"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/api/utils/keys"
	"github.com/gravitational/teleport/api/utils/retryutils"
	"github.com/gravitational/teleport/lib/auth/authclient"
	"github.com/gravitational/teleport/lib/auth/state"
	"github.com/gravitational/teleport/lib/client"
	"github.com/gravitational/teleport/lib/defaults"
	"github.com/gravitational/teleport/lib/inventory"
	"github.com/gravitational/teleport/lib/join/joinclient"
	"github.com/gravitational/teleport/lib/utils"
)

// fakeAgent is a simulated SSH agent with its own joined identity. Auth rejects
// a hello whose ServerID does not match the client cert, so N agents need N
// real joins.
type fakeAgent struct {
	clt    *apiclient.Client
	handle inventory.DownstreamHandle
	server *types.ServerV2
}

// NodeShutdowns joins a fleet of simulated SSH agents and holds them in steady state.
// Then it sends every goodbye and closes every stream at once, so auth's cleanup
// for the whole fleet starts together.
func (c *LoadtestCommand) NodeShutdowns(ctx context.Context, client *authclient.Client) error {
	infof := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[i] "+format+"\n", args...)
	}
	warnf := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[!] "+format+"\n", args...)
	}

	if c.count < 1 || c.joinConcurrency < 1 {
		return trace.BadParameter("--count and --join-concurrency must be at least 1")
	}

	ping, err := client.Ping(ctx)
	if err != nil {
		return trace.Wrap(err, "pinging cluster to discover proxy address")
	}
	proxyAddr := cmp.Or(c.proxyServer, ping.GetProxyPublicAddr())
	if proxyAddr == "" {
		return trace.BadParameter("cluster did not report a public proxy address, pass --proxy")
	}
	addr, err := utils.ParseAddr(proxyAddr)
	if err != nil {
		return trace.Wrap(err, "parsing proxy address %q", proxyAddr)
	}

	c.alpnUpgrade = apiclient.IsALPNConnUpgradeRequired(ctx, addr.String(), c.globals.Insecure)

	infof("Joining %d simulated agents. proxy=%s, cluster=%s, join-concurrency=%d, announce-interval=%s (seventh jitter), alpn-upgrade=%t",
		c.count, addr.String(), ping.GetClusterName(), c.joinConcurrency, announceInterval, c.alpnUpgrade)
	warnf("Each agent holds its own TLS connection, so this run needs roughly %d file descriptors. Check 'ulimit -n' and raise it only if it is lower than that.", c.count*2)

	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()

	var tempToken string
	if c.token == "" {
		name, err := utils.CryptoRandomHex(defaults.TokenLenBytes)
		if err != nil {
			return trace.Wrap(err)
		}
		token, err := types.NewProvisionToken(name, types.SystemRoles{types.RoleNode}, time.Now().Add(time.Hour))
		if err != nil {
			return trace.Wrap(err)
		}
		if err := client.CreateToken(ctx, token); err != nil {
			return trace.Wrap(err, "creating a join token, pass --token to use an existing one")
		}
		c.token, tempToken = name, name
		infof("Created a temporary join token. It is deleted once the agents have joined.")
	}

	// Joins are warmup load, not part of the measurement.
	start := time.Now()
	agents, err := c.joinAgents(ctx, *addr, ping.GetClusterName())
	defer func() {
		for _, a := range agents {
			a.handle.Close()
			a.clt.Close()
		}
	}()
	if tempToken != "" {
		// ctx may already be canceled by SIGINT, so the delete gets its own.
		deleteCtx, cancelDelete := context.WithTimeout(context.Background(), 30*time.Second)
		if err := client.DeleteToken(deleteCtx, tempToken); err != nil && !trace.IsNotFound(err) {
			warnf("Failed to delete the temporary join token. It expires within an hour, or find it with 'tctl tokens ls': %v", err)
		}
		cancelDelete()
	}
	if err != nil {
		return trace.Wrap(err)
	}
	infof("Joined %d/%d agents in %s", len(agents), c.count, time.Since(start).Round(time.Millisecond))
	if len(agents) == 0 {
		return trace.Errorf("no agents joined")
	}

	// Only tests set c.interval, so they don't wait out a real announce interval.
	hbInterval := cmp.Or(c.interval, announceInterval)

	var hbSent, hbFailed atomic.Uint64
	hbCtx, stopHeartbeats := context.WithCancel(ctx)
	defer stopHeartbeats()

	var hbWG sync.WaitGroup
	for _, a := range agents {
		hbWG.Go(func() { a.heartbeat(hbCtx, hbInterval, &hbSent, &hbFailed) })
	}

	ready := waitForStreams(ctx, agents, c.streamTimeout)
	infof("Control streams ready: %d/%d", ready, len(agents))
	if ready < len(agents) {
		warnf("%d streams never came up. Those agents cannot send a goodbye.", len(agents)-ready)
	}

	if sender, ok := agents[0].handle.GetSender(); ok {
		caps := sender.Hello().GetCapabilities()
		if !caps.GetAppCleanup() {
			warnf("Auth does not advertise AppCleanup, so goodbyes are silently dropped and nothing will be measured.")
		}
		if !caps.GetNodeCleanup() {
			warnf("Auth does not advertise NodeCleanup, so SSH heartbeats will NOT be deleted. Is TELEPORT_UNSTABLE_DISABLE_SSH_CLEANUP=yes set on auth?")
		}
	}

	if c.hold < announceInterval {
		warnf("--hold=%s is shorter than the %s announce interval, so agents that have not announced yet register all at once right before the goodbye, which can skew the measurement. Use --hold=%s or more.",
			c.hold, announceInterval, announceInterval)
	}

	infof("Holding steady state for %s. Send SIGINT to trigger the goodbye early.", c.hold)
	select {
	case <-time.After(c.hold):
	case <-ctx.Done():
		infof("Interrupted, proceeding to goodbye")
	}
	infof("Steady state over. heartbeats_sent=%d, heartbeats_failed=%d", hbSent.Load(), hbFailed.Load())

	if c.skipGoodbye {
		infof("--skip-goodbye set, dropping streams without a goodbye. Auth should not delete anything.")
		return nil
	}

	// Stop heartbeats so none can re-upsert a server auth just deleted. Then
	// announce once more on each agent's current stream, since auth only deletes
	// what that stream wrote.
	stopHeartbeats()
	hbWG.Wait()
	// Auth may have no revision for an agent whose final announce failed, so
	// those agents are left out of the delete count.
	announceFailed := make([]bool, len(agents))
	announceCtx, cancelAnnounce := context.WithTimeout(context.Background(), time.Minute)
	runTogether(len(agents), func(i int) {
		sender, ok := agents[i].handle.GetSender()
		if !ok || sender.Send(announceCtx, proto.InventoryHeartbeat_builder{SSHServer: agents[i].server}.Build()) != nil {
			announceFailed[i] = true
		}
	})
	cancelAnnounce()
	var announceFailures int
	for _, failed := range announceFailed {
		if failed {
			announceFailures++
		}
	}
	infof("Final announce sent. failed=%d", announceFailures)

	// ctx may already be canceled by SIGINT.
	goodbyeCtx, cancelGoodbye := context.WithTimeout(context.Background(), c.goodbyeTimeout)
	defer cancelGoodbye()

	infof("Sending %d goodbyes", len(agents))
	goodbyeErrs := make([]error, len(agents))
	start = time.Now()
	runTogether(len(agents), func(i int) {
		goodbyeErrs[i] = agents[i].handle.SetAndSendGoodbye(goodbyeCtx, true, false)
	})
	goodbyeElapsed := time.Since(start)

	// Start watching before the close burst, since that is what triggers the
	// deletes.
	watcher, err := client.NewWatcher(context.Background(), types.Watch{
		Name:  "loadtest-node-shutdowns",
		Kinds: []types.WatchKind{{Kind: types.KindNode}},
	})
	if err != nil {
		return trace.Wrap(err, "watching node deletes")
	}
	defer watcher.Close()
	select {
	case event := <-watcher.Events():
		if event.Type != types.OpInit {
			return trace.BadParameter("expected the watcher's init event, got %v", event.Type)
		}
	case <-watcher.Done():
		return trace.Wrap(watcher.Error(), "watching node deletes")
	case <-time.After(30 * time.Second):
		return trace.Errorf("node watcher did not initialize within 30s")
	}

	// Auth runs cleanup on stream teardown, not when the goodbye arrives, so this
	// is the burst being measured.
	start = time.Now()
	runTogether(len(agents), func(i int) { agents[i].handle.Close() })
	closeElapsed := time.Since(start)

	pending := make(map[string]bool, len(agents))
	var goodbyeFailures int
	var firstGoodbyeErr error
	for i, a := range agents {
		if err := goodbyeErrs[i]; err != nil {
			goodbyeFailures++
			if firstGoodbyeErr == nil {
				firstGoodbyeErr = err
			}
			continue
		}
		if announceFailed[i] {
			continue
		}
		pending[a.server.GetName()] = true
	}
	expected := len(pending)

	infof("Goodbyes sent. ok=%d, failed=%d, duration=%s", len(agents)-goodbyeFailures, goodbyeFailures, goodbyeElapsed.Round(time.Millisecond))
	infof("Streams closed. duration=%s", closeElapsed.Round(time.Millisecond))
	if closeElapsed > time.Second {
		warnf("Stream closes took %s, so the delete burst was not simultaneous. Treat this run as suspect.", closeElapsed.Round(time.Millisecond))
	}
	if firstGoodbyeErr != nil {
		warnf("%d goodbyes failed to send, first error: %v. Those are agent-side misses, not cleanup failures.", goodbyeFailures, firstGoodbyeErr)
	}

	// Each cleanup ends within auth's cleanup timeout (30s by default).
	deadline := time.After(time.Minute)
wait:
	for len(pending) > 0 {
		select {
		case event := <-watcher.Events():
			if event.Type == types.OpDelete {
				delete(pending, event.Resource.GetName())
			}
		case <-watcher.Done():
			warnf("The node watcher closed early, so the count below may be too low: %v", watcher.Error())
			break wait
		case <-deadline:
			break wait
		}
	}
	infof("Deletes observed: %d/%d in %s", expected-len(pending), expected, time.Since(start).Round(time.Millisecond))
	if len(pending) > 0 {
		warnf("%d of %d expected deletes were not observed. Auth cleanup rate limits may be the cause. Look for \"halting remaining resource cleanup\" in auth logs to confirm the limiter is the cause.", len(pending), expected)
	}
	return nil
}

// runTogether runs fn(0..n-1) in parallel and releases them all at once.
// Without the barrier, at scale the first worker can finish before the last
// one starts.
func runTogether(n int, fn func(i int)) {
	release := make(chan struct{})
	var parked, done sync.WaitGroup
	parked.Add(n)

	for i := range n {
		done.Go(func() {
			parked.Done()
			<-release
			fn(i)
		})
	}

	parked.Wait()
	close(release)
	done.Wait()
}

// waitForStreams returns how many agents' control streams came up at least once
// before the timeout.
func waitForStreams(ctx context.Context, agents []*fakeAgent, timeout time.Duration) int {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		ready := 0
		for _, a := range agents {
			if _, ok := a.handle.GetSender(); ok {
				ready++
			}
		}
		if ready == len(agents) {
			return ready
		}

		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return ready
		}
	}
}

// joinAgents returns partial results alongside an error, so the caller can still
// close whatever did join.
func (c *LoadtestCommand) joinAgents(ctx context.Context, addr utils.NetAddr, clusterName string) ([]*fakeAgent, error) {
	// Shared by all agents. Nothing writes to it after this.
	labels := map[string]string{loadtestLabelKey: loadtestLabelValue}
	for range c.labels {
		labels[uuid.New().String()] = uuid.New().String()
	}

	var mu sync.Mutex
	agents := make([]*fakeAgent, 0, c.count)
	var firstErr error

	var group errgroup.Group
	group.SetLimit(c.joinConcurrency)

	for i := range c.count {
		group.Go(func() error {
			agent, err := c.joinAgent(ctx, addr, clusterName, i, labels)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				// A slightly smaller fleet is still a valid test.
				if firstErr == nil {
					firstErr = err
				}
				return nil
			}
			agents = append(agents, agent)
			return nil
		})
	}
	_ = group.Wait()

	if failed := c.count - len(agents); failed > 0 {
		fmt.Fprintf(os.Stderr, "[!] %d joins failed, first error: %v\n", failed, firstErr)
	}
	if ctx.Err() != nil {
		return agents, trace.Wrap(ctx.Err())
	}
	return agents, nil
}

// joinWithRetry joins, backing off while auth throttles host cert signing.
func joinWithRetry(ctx context.Context, params joinclient.JoinParams) (*joinclient.JoinResult, error) {
	const attempts = 12

	var err error
	for i := range attempts {
		var result *joinclient.JoinResult
		result, err = joinclient.Join(ctx, params)
		if err == nil {
			return result, nil
		}
		// The limiter's error arrives wrapped in a gRPC stream read, which can
		// lose the trace type, so match the message as well.
		if !trace.IsLimitExceeded(err) && !strings.Contains(err.Error(), "too many connections") {
			return nil, trace.Wrap(err)
		}

		select {
		case <-time.After(retryutils.HalfJitter(time.Duration(i+1) * 250 * time.Millisecond)):
		case <-ctx.Done():
			return nil, trace.Wrap(ctx.Err())
		}
	}
	return nil, trace.Wrap(err, "still throttled after %d attempts", attempts)
}

func (c *LoadtestCommand) joinAgent(ctx context.Context, addr utils.NetAddr, clusterName string, idx int, labels map[string]string) (*fakeAgent, error) {
	nodeName := fmt.Sprintf("loadtest-%05d-%s", idx, uuid.New().String()[:8])

	result, err := joinWithRetry(ctx, joinclient.JoinParams{
		Token: c.token,
		ID: state.IdentityID{
			Role:     types.RoleInstance,
			NodeName: nodeName,
		},
		ProxyServer:          addr,
		JoinMethod:           types.JoinMethodToken,
		GetHostCredentials:   client.HostCredentials,
		Insecure:             c.globals.Insecure,
		CircuitBreakerConfig: breaker.NoopBreakerConfig(),
	})
	if err != nil {
		return nil, trace.Wrap(err, "joining as %q", nodeName)
	}

	keyPEM, err := keys.MarshalPrivateKey(result.PrivateKey)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	identity, err := state.ReadIdentityFromKeyPair(keyPEM, result.Certs)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	tlsConfig, err := identity.TLSConfig(nil)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	serverID := identity.ID.HostID()
	// The controller requires the server name to equal the hello's ServerID, and
	// its immutable labels to match the ones the join token assigned.
	server := &types.ServerV2{
		Kind: types.KindNode,
		Metadata: types.Metadata{
			Name:   serverID,
			Labels: labels,
		},
		Spec: types.ServerSpecV2{
			Hostname:        serverID,
			Addr:            "127.0.0.1:3022",
			ImmutableLabels: result.ImmutableLabels.GetSsh(),
		},
	}
	if err := server.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	clt, err := apiclient.New(ctx, apiclient.Config{
		Addrs:                      []string{addr.String()},
		Credentials:                []apiclient.Credentials{apiclient.LoadTLS(tlsConfig)},
		ALPNSNIAuthDialClusterName: clusterName,
		ALPNConnUpgradeRequired:    c.alpnUpgrade,
		InsecureAddressDiscovery:   c.globals.Insecure,
		CircuitBreakerConfig:       breaker.NoopBreakerConfig(),
	})
	if err != nil {
		return nil, trace.Wrap(err, "building client for %q", nodeName)
	}

	// Without the Node service, auth refuses the ssh heartbeats.
	hello := proto.UpstreamInventoryHello_builder{
		ServerID:        serverID,
		Version:         teleport.Version,
		Services:        []string{string(types.RoleNode)},
		Hostname:        nodeName,
		ImmutableLabels: result.ImmutableLabels,
	}.Build()

	handle, err := inventory.NewDownstreamHandle(
		clt.InventoryControlStream,
		func(context.Context) (*proto.UpstreamInventoryHello, error) { return hello, nil },
	)
	if err != nil {
		clt.Close()
		return nil, trace.Wrap(err, "creating control stream handle for %q", nodeName)
	}
	return &fakeAgent{clt: clt, handle: handle, server: server}, nil
}

// announceInterval matches a real node (see heartbeatV2Config.SetDefaults). It
// is not configurable because it also spreads out first announces, and each one
// is an upsert. At one minute, 10,000 agents would write ~167/sec and could
// throttle the backend before the cleanup burst.
const announceInterval = 2 * (apidefaults.ServerAnnounceTTL / 3)

// Every simulated server carries this label so leftovers from an incomplete
// cleanup can be found and removed.
const (
	loadtestLabelKey   = "loadtest"
	loadtestLabelValue = "ssh-shutdown-cleanup"
)

// heartbeat announces the agent's server until ctx is canceled.
func (a *fakeAgent) heartbeat(ctx context.Context, interval time.Duration, sent, failed *atomic.Uint64) {
	// A real fleet's start times spread its announces out. These agents all
	// start at once, so stagger the first announce instead.
	select {
	case <-time.After(retryutils.FullJitter(interval)):
	case <-ctx.Done():
		return
	}

	for {
		select {
		case sender := <-a.handle.Sender():
			if err := sender.Send(ctx, proto.InventoryHeartbeat_builder{SSHServer: a.server}.Build()); err != nil {
				failed.Add(1)
			} else {
				sent.Add(1)
			}
		case <-ctx.Done():
			return
		}

		select {
		case <-time.After(retryutils.SeventhJitter(interval)):
		case <-ctx.Done():
			return
		}
	}
}

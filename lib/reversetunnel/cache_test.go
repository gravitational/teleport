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

package reversetunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gravitational/trace"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc"

	trustpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/trust/v1"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/lib/auth/authclient"
	"github.com/gravitational/teleport/lib/cryptosuites"
	"github.com/gravitational/teleport/lib/defaults"
)

// fakeHostCertTrustClient signs host certificates with a local CA, or fails
// every request while failing is set, like an Auth Service whose HSM is
// unavailable.
type fakeHostCertTrustClient struct {
	trustpb.TrustServiceClient

	ca      ssh.Signer
	failing atomic.Bool
	calls   atomic.Int32
}

func (f *fakeHostCertTrustClient) GenerateHostCert(ctx context.Context, req *trustpb.GenerateHostCertRequest, _ ...grpc.CallOption) (*trustpb.GenerateHostCertResponse, error) {
	f.calls.Add(1)
	if f.failing.Load() {
		return nil, trace.ConnectionProblem(nil, "pkcs11: 0x30: CKR_DEVICE_ERROR")
	}

	pub, _, _, _, err := ssh.ParseAuthorizedKey(req.GetKey())
	if err != nil {
		return nil, trace.Wrap(err)
	}
	cert := &ssh.Certificate{
		Key:             pub,
		CertType:        ssh.HostCert,
		ValidPrincipals: req.GetPrincipals(),
		ValidBefore:     ssh.CertTimeInfinity,
	}
	if err := cert.SignCert(rand.Reader, f.ca); err != nil {
		return nil, trace.Wrap(err)
	}
	return trustpb.GenerateHostCertResponse_builder{
		SshCertificate: ssh.MarshalAuthorizedKey(cert),
	}.Build(), nil
}

type fakeHostCertAuthClient struct {
	authclient.ClientI

	trust *fakeHostCertTrustClient
}

func (f *fakeHostCertAuthClient) TrustClient() trustpb.TrustServiceClient {
	return f.trust
}

func (f *fakeHostCertAuthClient) GetDomainName(context.Context) (string, error) {
	return "example.com", nil
}

func newTestHostCertificateCache(t *testing.T) (*certificateCache, *fakeHostCertTrustClient, *clockwork.FakeClock) {
	t.Helper()

	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	caSigner, err := ssh.NewSignerFromKey(caKey)
	require.NoError(t, err)

	trust := &fakeHostCertTrustClient{ca: caSigner}
	clock := clockwork.NewFakeClock()
	// Build the cache with the production constructor, so the test covers
	// the cache configuration used by the Proxy Service.
	cache, err := newHostCertificateCache(&fakeHostCertAuthClient{trust: trust}, nil, clock)
	require.NoError(t, err)
	// The signature algorithm suite is irrelevant here, and this avoids
	// needing an auth preference getter.
	cache.suiteGetter = cryptosuites.StaticAlgorithmSuite(types.SignatureAlgorithmSuite_SIGNATURE_ALGORITHM_SUITE_BALANCED_V1)

	return cache, trust, clock
}

func TestHostCertificateCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Regression test for https://github.com/gravitational/teleport/issues/70049.
	t.Run("recovers after auth fails to sign", func(t *testing.T) {
		t.Parallel()
		cache, auth, clock := newTestHostCertificateCache(t)

		auth.failing.Store(true)
		_, err := cache.getHostCertificate(ctx, "node1", nil)
		require.ErrorContains(t, err, "CKR_DEVICE_ERROR")

		// Auth recovers. node1 must get a certificate on the next attempt
		// instead of the cached error, well before HostCertCacheTime.
		auth.failing.Store(false)
		clock.Advance(time.Second)
		signer, err := cache.getHostCertificate(ctx, "node1", nil)
		require.NoError(t, err)
		require.NotNil(t, signer)
		require.Equal(t, int32(2), auth.calls.Load())
	})

	t.Run("does not cache errors while auth keeps failing", func(t *testing.T) {
		t.Parallel()
		cache, auth, _ := newTestHostCertificateCache(t)

		auth.failing.Store(true)
		for range 3 {
			_, err := cache.getHostCertificate(ctx, "node1", nil)
			require.ErrorContains(t, err, "CKR_DEVICE_ERROR")
		}
		// Every attempt reached auth, none was answered from the cache.
		require.Equal(t, int32(3), auth.calls.Load())
	})

	t.Run("caches certificates until they expire", func(t *testing.T) {
		t.Parallel()
		cache, auth, clock := newTestHostCertificateCache(t)

		first, err := cache.getHostCertificate(ctx, "node1", []string{"node1.example.com"})
		require.NoError(t, err)

		cert, ok := first.PublicKey().(*ssh.Certificate)
		require.True(t, ok)
		require.ElementsMatch(t, []string{"node1", "node1.example.com"}, cert.ValidPrincipals)

		// Within the TTL the cached certificate is reused, even if auth is
		// now failing.
		auth.failing.Store(true)
		clock.Advance(defaults.HostCertCacheTime / 2)
		cached, err := cache.getHostCertificate(ctx, "node1", []string{"node1.example.com"})
		require.NoError(t, err)
		require.Same(t, first, cached)
		require.Equal(t, int32(1), auth.calls.Load())

		// After the TTL a new certificate is generated.
		auth.failing.Store(false)
		clock.Advance(defaults.HostCertCacheTime)
		renewed, err := cache.getHostCertificate(ctx, "node1", []string{"node1.example.com"})
		require.NoError(t, err)
		require.NotSame(t, first, renewed)
		require.Equal(t, int32(2), auth.calls.Load())
	})
}

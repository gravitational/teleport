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

package tester

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gravitational/teleport/api/constants"
	"github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/lib/client"
)

type fakeOIDCAuthRequestCreator struct {
	requests []types.OIDCAuthRequest
}

func (f *fakeOIDCAuthRequestCreator) CreateOIDCAuthRequest(_ context.Context, req types.OIDCAuthRequest) (*types.OIDCAuthRequest, error) {
	f.requests = append(f.requests, req)
	req.StateToken = "state-token"
	req.RedirectURL = "https://idp.example.com/authorize"
	return &req, nil
}

// TestOIDCTestPKCEVerifier verifies that the requests created by
// `tctl sso test` carry a PKCE verifier, which the auth server needs when the
// connector has pkce_mode enabled (https://github.com/gravitational/teleport/issues/56633).
func TestOIDCTestPKCEVerifier(t *testing.T) {
	t.Parallel()

	connector, err := types.NewOIDCConnector("test-connector", types.OIDCConnectorSpecV3{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		PKCEMode:     string(constants.OIDCPKCEModeEnabled),
		ClaimsToRoles: []types.ClaimMapping{
			{Claim: "groups", Value: "*", Roles: []string{"access"}},
		},
		RedirectURLs: []string{"https://proxy.example.com/v1/webapi/oidc/callback"},
	})
	require.NoError(t, err)

	fake := &fakeOIDCAuthRequestCreator{}
	info, err := oidcTest(fake, connector)
	require.NoError(t, err)

	req := client.SSOLoginConsoleReq{
		ConnectorID: "-sso-test",
		RedirectURL: "http://127.0.0.1:12345/callback",
		UserPublicKeys: client.UserPublicKeys{
			SSHPubKey: []byte("ssh-pub"),
			TLSPubKey: []byte("tls-pub"),
		},
	}

	for range 2 {
		resp, err := info.SSOLoginConsoleRequestFn(req)
		require.NoError(t, err)
		require.Equal(t, "https://idp.example.com/authorize", resp.RedirectURL)
	}
	require.Equal(t, "state-token", info.RequestID)

	require.Len(t, fake.requests, 2)
	for _, r := range fake.requests {
		require.True(t, r.SSOTestFlow)
		// RFC 7636 requires a verifier of 43-128 characters.
		require.GreaterOrEqual(t, len(r.PkceVerifier), 43)
		require.LessOrEqual(t, len(r.PkceVerifier), 128)
	}
	require.NotEqual(t, fake.requests[0].PkceVerifier, fake.requests[1].PkceVerifier,
		"each auth request must use a fresh verifier")
}

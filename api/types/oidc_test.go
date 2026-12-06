// Copyright 2025 Gravitational, Inc
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package types

import (
	"cmp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gravitational/teleport/api/constants"
	"github.com/gravitational/teleport/api/types/wrappers"
)

func TestOIDCValidate(t *testing.T) {
	tests := []struct {
		name            string
		connectorName   string
		entra           *EntraIDGroupsProvider
		noClaimsToRoles bool
		errAssertion    require.ErrorAssertionFunc
	}{
		{
			name: "invalid group type",
			entra: &EntraIDGroupsProvider{
				GroupType: "random",
			},
			errAssertion: require.Error,
		},
		{
			name: "invalid endpoint",
			entra: &EntraIDGroupsProvider{
				GroupType:     "all-groups",
				GraphEndpoint: "https://example.com",
			},
			errAssertion: require.Error,
		},
		{
			name:         "empty entra_id_groups_provider",
			entra:        nil,
			errAssertion: require.NoError,
		},
		{
			name:          "name too long",
			connectorName: strings.Repeat("abc", 300),
			errAssertion:  require.Error,
		},
		{
			name: "disabled state should not skip invalid configuration",
			entra: &EntraIDGroupsProvider{
				Disabled:      true,
				GroupType:     "all-groups",
				GraphEndpoint: "https://example.com",
			},
			errAssertion: require.Error,
		},
		{
			name: "valid",
			entra: &EntraIDGroupsProvider{
				Disabled:      false,
				GroupType:     "all-groups",
				GraphEndpoint: "https://graph.microsoft.com",
			},
			errAssertion: require.NoError,
		},
		{
			name:            "no claims_to_roles",
			noClaimsToRoles: true,
			errAssertion:    require.Error,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			claimsToRoles := []ClaimMapping{
				{
					Claim: "groups",
					Value: "*",
					Roles: []string{"requester"},
				},
			}
			if test.noClaimsToRoles {
				claimsToRoles = nil
			}

			connector, err := NewOIDCConnector(
				cmp.Or(test.connectorName, "test-connector"),
				OIDCConnectorSpecV3{
					ClientID:      "testid",
					ClientSecret:  "secret",
					ClaimsToRoles: claimsToRoles,
					RedirectURLs: wrappers.Strings{
						"https://example.com/proxy/oidc/callback",
					},
					EntraIdGroupsProvider: test.entra,
				},
			)
			require.NoError(t, err)

			test.errAssertion(t, connector.Validate())
		})
	}
}

func TestOIDCClientSecretRequirement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		clientSecret string
		pkceMode     constants.OIDCPKCEMode
		errAssertion require.ErrorAssertionFunc
	}{
		{
			name:         "secret without PKCE",
			clientSecret: "secret",
			errAssertion: require.NoError,
		},
		{
			name:         "no secret without PKCE",
			errAssertion: require.Error,
		},
		{
			name:         "no secret with PKCE disabled",
			pkceMode:     constants.OIDCPKCEModeDisabled,
			errAssertion: require.Error,
		},
		{
			name:         "no secret with PKCE enabled (public client)",
			pkceMode:     constants.OIDCPKCEModeEnabled,
			errAssertion: require.NoError,
		},
		{
			name:         "secret with PKCE enabled (confidential client)",
			clientSecret: "secret",
			pkceMode:     constants.OIDCPKCEModeEnabled,
			errAssertion: require.NoError,
		},
		{
			name:         "file URL secret is still rejected with PKCE enabled",
			clientSecret: "file:///etc/secret",
			pkceMode:     constants.OIDCPKCEModeEnabled,
			errAssertion: require.Error,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewOIDCConnector("test-connector", OIDCConnectorSpecV3{
				ClientID:     "testid",
				ClientSecret: test.clientSecret,
				PKCEMode:     string(test.pkceMode),
				ClaimsToRoles: []ClaimMapping{
					{Claim: "groups", Value: "*", Roles: []string{"requester"}},
				},
				RedirectURLs: wrappers.Strings{"https://example.com/proxy/oidc/callback"},
			})
			test.errAssertion(t, err)
		})
	}
}

func TestOIDCWithoutSecrets(t *testing.T) {
	t.Parallel()

	newConnector := func(t *testing.T, clientSecret string) *OIDCConnectorV3 {
		c, err := NewOIDCConnector("test-connector", OIDCConnectorSpecV3{
			ClientID:     "testid",
			ClientSecret: clientSecret,
			PKCEMode:     string(constants.OIDCPKCEModeEnabled),
			ClaimsToRoles: []ClaimMapping{
				{Claim: "groups", Value: "*", Roles: []string{"requester"}},
			},
			RedirectURLs: wrappers.Strings{"https://example.com/proxy/oidc/callback"},
			MFASettings: &OIDCConnectorMFASettings{
				Enabled:      true,
				ClientId:     "mfa-id",
				ClientSecret: "mfa-secret",
			},
		})
		require.NoError(t, err)
		return c.(*OIDCConnectorV3)
	}

	for _, clientSecret := range []string{"", "secret"} {
		t.Run("client_secret="+clientSecret, func(t *testing.T) {
			c := newConnector(t, clientSecret)

			redacted := c.WithoutSecrets().(*OIDCConnectorV3)
			require.Empty(t, redacted.GetClientSecret())
			require.Empty(t, redacted.Spec.MFASettings.ClientSecret)

			// The original connector must keep its secrets.
			require.Equal(t, clientSecret, c.GetClientSecret())
			require.Equal(t, "mfa-secret", c.Spec.MFASettings.ClientSecret)
		})
	}
}

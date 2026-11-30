// Copyright 2026 Gravitational, Inc.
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

package resources

import (
	"context"
	"fmt"
	"net"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/gravitational/teleport/api/scopes"
	apitypes "github.com/gravitational/teleport/api/types"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/teleport"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdriver"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
	"github.com/gravitational/teleport/integrations/terraform/tfschema"
)

// NewSSHServerDataSourceType returns the SSH server data source type.
func NewSSHServerDataSourceType() tfdriver.DataSourceType[apitypes.ServerV2, tfdriver.ScopeQualifiedNameIdentifier] {
	return tfdriver.DataSourceType[apitypes.ServerV2, tfdriver.ScopeQualifiedNameIdentifier]{
		NewDataSourceClient: func(p provider.Provider) tfdriver.DataSourceClient[apitypes.ServerV2, tfdriver.ScopeQualifiedNameIdentifier] {
			return teleport.NewServerClient(clientFromProvider(p))
		},
		Kind: apitypes.KindNode,
		Name: "server",
		Codec: tfdriver.DataSourceCodecFuncs[apitypes.ServerV2]{
			SchemaFunc:  tfschema.GenSchemaServerV2DataSource,
			ToStateFunc: tfschema.CopyServerV2ToTerraform,
		},
		Identifier: tfdriver.PossiblyUnscopedScopeQualifiedNameIdentifierFromPath(
			tfdriver.ScopeQualifiedPath{
				Name:  path.Root("metadata").AtName("name"),
				Scope: path.Root("scope"),
			},
		),
	}
}

// NewSSHServerResourceType returns the SSH server resource type.
func NewSSHServerResourceType() tfdriver.ResourceType[apitypes.ServerV2, tfdriver.ScopeQualifiedNameIdentifier] {
	return tfdriver.ResourceType[apitypes.ServerV2, tfdriver.ScopeQualifiedNameIdentifier]{
		NewResourceClient: func(p provider.Provider) tfdriver.ResourceClient[apitypes.ServerV2, tfdriver.ScopeQualifiedNameIdentifier] {
			return teleport.NewServerClient(clientFromProvider(p))
		},
		Kind: apitypes.KindNode,
		Name: "server",
		Codec: tfdriver.ResourceCodecFuncs[apitypes.ServerV2]{
			SchemaFunc:   tfschema.GenSchemaServerV2Resource,
			ToStateFunc:  tfschema.CopyServerV2ToTerraform,
			FromPlanFunc: tfschema.CopyServerV2FromTerraform,
		},
		Normalizer: tfdriver.ResourceNormalizers[apitypes.ServerV2]{
			tfdriver.ForceKindFunc(func(server *apitypes.ServerV2) {
				server.Kind = apitypes.KindNode
			}),
			tfdriver.CheckAndSetDefaults[apitypes.ServerV2](),
		},
		Identifier: tfdriver.PossiblyUnscopedScopeQualifiedNameIdentifierPolicy(
			tfdriver.ScopeQualifiedPath{
				Name:  path.Root("metadata").AtName("name"),
				Scope: path.Root("scope"),
			},
			func(sv *apitypes.ServerV2) scopes.QualifiedName {
				return scopes.QualifiedName{
					Name:  sv.GetMetadata().Name,
					Scope: sv.GetScope()}
			}),
		ResourceRevision: func(st *apitypes.ServerV2) string {
			return st.GetMetadata().Revision
		},
		Validator: validateServer,
	}
}

// validateServer rejects configs Teleport would rewrite.
// CaSD: api/types/server.go:604
// Auth server: lib/auth/auth.go:7406 (UpsertSSHServer), lib/auth/grpcserver.go:4161 (UpsertNode)
func validateServer(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")

	// kind: the ForceKindFunc normalizer always sets "node", which conflicts
	// with any other value.
	kindPath := path.Root("kind")
	if kind := c.String(kindPath); tfvalidate.IsSet(kind) && kind.ValueString() != apitypes.KindNode {
		c.Error(kindPath, "Invalid server kind",
			fmt.Sprintf("kind must be %q or unset, got %q", apitypes.KindNode, kind.ValueString()))
	}

	// spec.hostname: UpsertSSHServer replaces invalid hostnames, which
	// conflicts with the config.
	hostnamePath := spec.AtName("hostname")
	if hostname := c.String(hostnamePath); tfvalidate.IsNonEmpty(hostname) && !validServerHostname(hostname.ValueString()) {
		c.Error(hostnamePath, "Invalid server hostname",
			fmt.Sprintf("hostname %q would be replaced by Teleport, it must be at most %d characters and match %s",
				hostname.ValueString(), serverHostnameMaxLen, serverHostnameRegex.String()))
	}

	// spec.addr: UpsertNode replaces a localhost, loopback or unspecified
	// host with the client address, which conflicts with the config.
	addrPath := spec.AtName("addr")
	if addr := c.String(addrPath); tfvalidate.IsSet(addr) {
		if host, _, err := net.SplitHostPort(addr.ValueString()); err == nil && isLocalhost(host) {
			c.Error(addrPath, "Local server addr",
				fmt.Sprintf("addr %q uses a localhost, loopback or unspecified host, which Teleport replaces with the client address, use a routable address instead",
					addr.ValueString()))
		}
	}

	// spec.rotation.{started,last_rotated}: read back in UTC with second
	// precision (services.UnmarshalServer), which conflicts with any other
	// representation.
	rotation := spec.AtName("rotation")
	c.CheckCanonicalTime(rotation.AtName("started"), "Non-UTC rotation timestamp")
	c.CheckCanonicalTime(rotation.AtName("last_rotated"), "Non-UTC rotation timestamp")
}

// serverHostnameMaxLen is copied from lib/auth/auth.go:7324.
const serverHostnameMaxLen = 256

// serverHostnameRegex is copied from lib/auth/auth.go:7325.
var serverHostnameRegex = regexp.MustCompile(`^[a-zA-Z0-9]+[a-zA-Z0-9\.-]*$`)

// validServerHostname mirrors lib/auth/auth.go:7334.
func validServerHostname(hostname string) bool {
	return len(hostname) <= serverHostnameMaxLen && serverHostnameRegex.MatchString(hostname)
}

// isLocalhost mirrors lib/utils/addr.go:272.
func isLocalhost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip.IsLoopback() || ip.IsUnspecified()
}

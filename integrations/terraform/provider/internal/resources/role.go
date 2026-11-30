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
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/gravitational/teleport/api/constants"
	apitypes "github.com/gravitational/teleport/api/types"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/teleport"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdriver"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
	"github.com/gravitational/teleport/integrations/terraform/tfschema"
)

// NewRoleDataSourceType returns the role data source type.
func NewRoleDataSourceType() tfdriver.DataSourceType[apitypes.RoleV6, tfdriver.NameIdentifier] {
	return tfdriver.DataSourceType[apitypes.RoleV6, tfdriver.NameIdentifier]{
		NewDataSourceClient: func(p provider.Provider) tfdriver.DataSourceClient[apitypes.RoleV6, tfdriver.NameIdentifier] {
			return teleport.NewRoleClient(clientFromProvider(p))
		},
		Kind: apitypes.KindRole,
		Name: apitypes.KindRole,
		Codec: tfdriver.DataSourceCodecFuncs[apitypes.RoleV6]{
			SchemaFunc:  tfschema.GenSchemaRoleV6DataSource,
			ToStateFunc: tfschema.CopyRoleV6ToTerraform,
		},
		Identifier: tfdriver.NameIdentifierFromPath(path.Root("metadata").AtName("name")),
	}
}

// NewRoleResourceType returns the role resource type.
func NewRoleResourceType() tfdriver.ResourceType[apitypes.RoleV6, tfdriver.NameIdentifier] {
	return tfdriver.ResourceType[apitypes.RoleV6, tfdriver.NameIdentifier]{
		NewResourceClient: func(p provider.Provider) tfdriver.ResourceClient[apitypes.RoleV6, tfdriver.NameIdentifier] {
			return teleport.NewRoleClient(clientFromProvider(p))
		},
		Kind: apitypes.KindRole,
		Name: apitypes.KindRole,
		Codec: tfdriver.ResourceCodecFuncs[apitypes.RoleV6]{
			SchemaFunc:   tfschema.GenSchemaRoleV6Resource,
			ToStateFunc:  tfschema.CopyRoleV6ToTerraform,
			FromPlanFunc: tfschema.CopyRoleV6FromTerraform,
		},
		Normalizer: tfdriver.CheckAndSetDefaults[apitypes.RoleV6](),
		Validator:  validateRole,
		Identifier: tfdriver.NameIdentifierPolicy(path.Root("metadata").AtName("name"), func(role *apitypes.RoleV6) string {
			return role.GetMetadata().Name
		}),
		ResourceRevision: func(st *apitypes.RoleV6) string {
			return st.GetMetadata().Revision
		},
	}
}

// validateRole rejects configs Teleport would rewrite.
// CaSD: api/types/role.go:1349
func validateRole(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")
	options := spec.AtName("options")
	allow := spec.AtName("allow")

	// spec.options.cert_format: CaSD replaces "" with "standard", which
	// conflicts with an explicit "".
	if p := options.AtName("cert_format"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty role cert_format",
			fmt.Sprintf("spec.options.cert_format must not be empty, it is defaulted to %q. Set it or leave it unset",
				constants.CertificateFormatStandard))
	}

	// spec.options.max_session_ttl: CaSD replaces 0 and negative values with
	// 30h, which conflicts with an explicit value <= 0.
	// CaSD: api/types/role.go:1359 and api/types/role.go:1529
	p := options.AtName("max_session_ttl")
	if ttl := c.Duration(p); tfvalidate.IsSet(ttl) && ttl.Value <= 0 {
		c.Error(p, "Non-positive role max_session_ttl",
			"spec.options.max_session_ttl must be positive, zero or negative values are replaced by the default. Set a positive duration or leave it unset")
	}

	// spec.options.enhanced_recording: CaSD replaces [] with
	// ["command", "network"], which conflicts with an explicit [].
	if p := options.AtName("enhanced_recording"); tfvalidate.IsEmptyList(c.List(p)) {
		c.Error(p, "Empty role enhanced_recording",
			"spec.options.enhanced_recording must not be empty, it is defaulted to [\"command\", \"network\"]. Set it or leave it unset")
	}

	version := c.String(path.Root("version"))
	if !tfvalidate.IsSet(version) {
		return
	}

	// spec.allow.*_labels (v3): {} is dropped by the proto encoding and CaSD
	// replaces it with {"*" = ["*"]}, which conflicts with an explicit {}.
	// node_labels only gets the wildcard when logins are set.
	if version.ValueString() == apitypes.V3 {
		labels := []string{"app_labels", "kubernetes_labels", "db_labels"}
		if logins := c.List(allow.AtName("logins")); tfvalidate.IsSet(logins) && len(logins.Elements()) > 0 {
			labels = append(labels, "node_labels")
		}
		for _, name := range labels {
			if p := allow.AtName(name); tfvalidate.IsEmptyMap(c.Map(p)) {
				c.Error(p, "Empty v3 role labels",
					fmt.Sprintf("spec.allow.%s must not be empty in role version v3, it is defaulted to {\"*\" = [\"*\"]}. Set it or leave it unset", name))
			}
		}
	}

	// spec.deny.kubernetes_resources[*].verbs (v3 to v6): CaSD replaces []
	// with ["*"], which conflicts with an explicit [].
	// allow.kubernetes_resources is handled by its plan modifier.
	if !slices.Contains([]string{apitypes.V3, apitypes.V4, apitypes.V5, apitypes.V6}, version.ValueString()) {
		return
	}
	resources := spec.AtName("deny").AtName("kubernetes_resources")
	list := c.List(resources)
	if !tfvalidate.IsSet(list) {
		return
	}
	for i := range list.Elements() {
		if p := resources.AtListIndex(i).AtName("verbs"); tfvalidate.IsEmptyList(c.List(p)) {
			c.Error(p, "Empty deny kubernetes_resources verbs",
				fmt.Sprintf("spec.deny.kubernetes_resources[%d].verbs must not be empty in role version %s, it is defaulted to [\"*\"]. Set it or leave it unset",
					i, version.ValueString()))
		}
	}
}

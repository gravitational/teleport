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
	"encoding/xml"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	tftypes "github.com/hashicorp/terraform-plugin-framework/types"
	samltypes "github.com/russellhaering/gosaml2/types"

	"github.com/gravitational/teleport/api/types"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/teleport"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdriver"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
	"github.com/gravitational/teleport/integrations/terraform/tfschema"
)

// NewSAMLConnectorDataSourceType returns SAML connector data source type.
func NewSAMLConnectorDataSourceType() tfdriver.DataSourceType[types.SAMLConnectorV2, tfdriver.NameIdentifier] {
	return tfdriver.DataSourceType[types.SAMLConnectorV2, tfdriver.NameIdentifier]{
		NewDataSourceClient: func(p provider.Provider) tfdriver.DataSourceClient[types.SAMLConnectorV2, tfdriver.NameIdentifier] {
			return teleport.NewSAMLConnectorClient(clientFromProvider(p))
		},
		Kind: types.KindSAMLConnector,
		Name: "saml_connector",
		Codec: tfdriver.DataSourceCodecFuncs[types.SAMLConnectorV2]{
			SchemaFunc:  tfschema.GenSchemaSAMLConnectorV2DataSource,
			ToStateFunc: tfschema.CopySAMLConnectorV2ToTerraform,
		},
		Identifier: tfdriver.NameIdentifierFromPath(
			path.Root("metadata").AtName("name"),
		),
	}
}

// NewSAMLConnectorResourceType returns SAML connector resource type.
func NewSAMLConnectorResourceType() tfdriver.ResourceType[types.SAMLConnectorV2, tfdriver.NameIdentifier] {
	return tfdriver.ResourceType[types.SAMLConnectorV2, tfdriver.NameIdentifier]{
		NewResourceClient: func(p provider.Provider) tfdriver.ResourceClient[types.SAMLConnectorV2, tfdriver.NameIdentifier] {
			return teleport.NewSAMLConnectorClient(clientFromProvider(p))
		},
		Kind: types.KindSAMLConnector,
		Name: "saml_connector",
		Codec: tfdriver.ResourceCodecFuncs[types.SAMLConnectorV2]{
			SchemaFunc:     tfschema.GenSchemaSAMLConnectorV2Resource,
			FromPlanFunc:   tfschema.CopySAMLConnectorV2FromTerraform,
			ToStateFunc:    tfschema.CopySAMLConnectorV2ToTerraform,
			ModifyPlanFunc: modifySAMLConnectorPlan,
		},
		Normalizer: tfdriver.CheckAndSetDefaults[types.SAMLConnectorV2](),
		Identifier: tfdriver.NameIdentifierPolicy(
			path.Root("metadata").AtName("name"),
			func(connector *types.SAMLConnectorV2) string {
				return connector.GetMetadata().Name
			},
		),
		ResourceRevision: func(connector *types.SAMLConnectorV2) string {
			return connector.GetMetadata().Revision
		},
		Validator: validateSAMLConnector,
	}
}

// validateSAMLConnector rejects configs Teleport would rewrite.
// CaSD: api/types/saml.go:612
// Auth server: lib/services/saml.go:70 (ValidateSAMLConnector)
func validateSAMLConnector(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")

	// spec.service_provider_issuer, spec.audience: CaSD replaces "" with
	// spec.acs, which conflicts with an explicit "".
	if p := spec.AtName("service_provider_issuer"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty service_provider_issuer",
			"an empty service_provider_issuer is replaced by the acs value, unset it or set it to a non-empty value")
	}
	if p := spec.AtName("audience"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty audience",
			"an empty audience is replaced by the acs value, unset it or set it to a non-empty value")
	}

	// spec.signing_key_pair.private_key, spec.credentials.oauth.client_secret:
	// on update the server fills "" from the stored connector, which
	// conflicts with an explicit "".
	if p := spec.AtName("signing_key_pair").AtName("private_key"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty signing_key_pair.private_key",
			"an empty signing_key_pair.private_key is replaced by the stored private key on update, unset it or set it to a non-empty value")
	}
	if p := spec.AtName("credentials").AtName("oauth").AtName("client_secret"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty client_secret",
			"an empty credentials.oauth.client_secret is replaced by the stored secret on update, unset it or set it to a non-empty value")
	}

	checkSAMLEntityDescriptor(c, spec, "", "")
	checkSAMLEntityDescriptor(c, spec.AtName("mfa"), "mfa.", "MFA ")

	// force_authn: an int32 enum, unknown values are read back differently.
	c.CheckEnum(spec.AtName("force_authn"), types.SAMLForceAuthn_name, "Invalid force_authn")
	c.CheckEnum(spec.AtName("mfa").AtName("force_authn"), types.SAMLForceAuthn_name, "Invalid mfa.force_authn")
}

// checkSAMLEntityDescriptor checks the entity descriptor fields under p.
// prefix is used in details, summaryPrefix in summaries.
// Auth server: lib/services/saml.go:95 and lib/services/saml.go:167
// ED parsing: lib/services/saml.go:310
func checkSAMLEntityDescriptor(c tfvalidate.Config, p path.Path, prefix, summaryPrefix string) {
	ed := c.String(p.AtName("entity_descriptor"))
	edURL := c.String(p.AtName("entity_descriptor_url"))

	// entity_descriptor: the server replaces it with the document fetched
	// from entity_descriptor_url, which conflicts with the config.
	if tfvalidate.IsNonEmpty(edURL) && tfvalidate.IsSet(ed) {
		c.Error(p.AtName("entity_descriptor"), fmt.Sprintf("Conflicting %sentity_descriptor", prefix),
			fmt.Sprintf("%sentity_descriptor is replaced by the document fetched from %sentity_descriptor_url, set only one of them", prefix, prefix))
	}
	if !tfvalidate.IsNonEmpty(ed) && !tfvalidate.IsNonEmpty(edURL) {
		return
	}

	// issuer, sso: the server overwrites them from the entity descriptor,
	// which conflicts with a different value. A fetched descriptor isn't
	// known at plan time, so any value conflicts.
	fetched := tfvalidate.IsNonEmpty(edURL)
	md := &samltypes.EntityDescriptor{}
	if !fetched {
		if err := xml.Unmarshal([]byte(ed.ValueString()), md); err != nil {
			// The server rejects invalid descriptors.
			return
		}
	}
	if v := c.String(p.AtName("issuer")); tfvalidate.IsSet(v) && (fetched || v.ValueString() != md.EntityID) {
		c.Error(p.AtName("issuer"), summaryPrefix+"Issuer set with entity descriptor",
			fmt.Sprintf("%sissuer is overwritten by the entity descriptor entityID, unset it or set it to the entityID", prefix))
	}
	// sso is only overwritten when the descriptor has an SSO service.
	if v := c.String(p.AtName("sso")); tfvalidate.IsSet(v) {
		if fetched {
			c.Error(p.AtName("sso"), summaryPrefix+"SSO set with entity descriptor",
				fmt.Sprintf("%ssso is overwritten by the document fetched from %sentity_descriptor_url, unset it", prefix, prefix))
		} else if d := md.IDPSSODescriptor; d != nil && len(d.SingleSignOnServices) > 0 && d.SingleSignOnServices[0].Location != v.ValueString() {
			c.Error(p.AtName("sso"), summaryPrefix+"SSO set with entity descriptor",
				fmt.Sprintf("%ssso is overwritten by the entity descriptor with %q, unset it or set it to that value", prefix, d.SingleSignOnServices[0].Location))
		}
	}
}

// modifySAMLConnectorPlan modifies the SAML connector plan.
// It sets `spec.attributes_to_roles` from the config so that omitting it clears existing mappings instead of keeping them.
func modifySAMLConnectorPlan(ctx context.Context, config, plan tftypes.Object) (tftypes.Object, diag.Diagnostics) {
	val := new(types.SAMLConnectorV2)

	diags := tfschema.CopySAMLConnectorV2FromTerraform(ctx, config, val)
	if diags.HasError() {
		return plan, diags
	}

	const preserveUnknown = true
	config, diags = tfschema.CopySAMLConnectorV2ToTerraformPreserveUnknown(ctx, val, &config, preserveUnknown)
	if diags.HasError() {
		return plan, diags
	}

	planSpec, planOK := plan.Attributes()["spec"].(tftypes.Object)
	if !planOK || planSpec.IsNull() || planSpec.IsUnknown() {
		return plan, nil
	}

	configSpec, configOK := config.Attributes()["spec"].(tftypes.Object)
	if !configOK || configSpec.IsNull() || configSpec.IsUnknown() {
		return plan, nil
	}

	specAttrs := planSpec.Attributes()
	specAttrs["attributes_to_roles"] = configSpec.Attributes()["attributes_to_roles"]
	spec, d := tftypes.ObjectValue(planSpec.AttributeTypes(ctx), specAttrs)
	diags.Append(d...)
	if diags.HasError() {
		return plan, diags
	}

	attrs := plan.Attributes()
	attrs["spec"] = spec

	return tftypes.ObjectValue(plan.AttributeTypes(ctx), attrs)
}

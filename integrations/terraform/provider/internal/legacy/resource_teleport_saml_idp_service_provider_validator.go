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

package legacy

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/gravitational/teleport/api/types/samlsp"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
)

var _ resource.ResourceWithValidateConfig = resourceTeleportSAMLIdPServiceProvider{}

// ValidateConfig rejects configs Teleport would rewrite. The resource saves
// spec state from the plan, so rewrites show up on the next refresh or plan.
// CaSD: api/types/saml_idp_service_provider.go:264
// Auth server: lib/services/local/saml_idp_service_provider.go:120 (Create), :170 (Update)
func (r resourceTeleportSAMLIdPServiceProvider) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")

	// spec.entity_descriptor: the server treats "" as unset and generates or
	// fetches a descriptor, which conflicts with an explicit "".
	edPath := spec.AtName("entity_descriptor")
	ed := c.String(edPath)
	if tfvalidate.IsEmpty(ed) {
		c.Error(edPath, "Empty SAML entity_descriptor",
			"spec.entity_descriptor must not be empty, set a descriptor or leave it unset to let Teleport generate one from entity_id and acs_url")
	}

	// spec.entity_id: CaSD replaces "" with the descriptor entityID, which
	// conflicts with an explicit "".
	if p := spec.AtName("entity_id"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty SAML entity_id",
			"spec.entity_id must not be empty, set it or leave it unset to derive it from spec.entity_descriptor")
	}

	// spec.relay_state: CaSD replaces "" when the preset is gcp-workforce,
	// which conflicts with an explicit "".
	// CaSD: api/types/saml_idp_service_provider.go:390
	p := spec.AtName("relay_state")
	if preset := c.String(spec.AtName("preset")); preset.ValueString() == samlsp.GCPWorkforce && tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty relay_state with gcp-workforce preset",
			"spec.relay_state must not be empty when spec.preset is \""+samlsp.GCPWorkforce+"\", set it or leave it unset to use \""+samlsp.DefaultRelayStateGCPWorkforce+"\"")
	}

	mappingPath := spec.AtName("attribute_mapping")
	mapping := c.List(mappingPath)
	if !tfvalidate.IsSet(mapping) {
		return
	}

	// spec.entity_descriptor: the server embeds attribute_mapping into the
	// descriptor on every write, which conflicts with the config.
	if tfvalidate.IsSet(ed) && len(mapping.Elements()) > 0 {
		c.Error(edPath, "entity_descriptor conflicts with attribute_mapping",
			"spec.entity_descriptor cannot be combined with a non-empty spec.attribute_mapping because Teleport rewrites "+
				"the descriptor to embed the mapping, use spec.entity_id and spec.acs_url instead")
	}

	// spec.attribute_mapping[*].name_format: CaSD replaces "" with the
	// unspecified name format URN, which conflicts with an explicit "".
	// CaSD: api/types/saml_idp_service_provider.go:364
	for i := range mapping.Elements() {
		if p := mappingPath.AtListIndex(i).AtName("name_format"); tfvalidate.IsEmpty(c.String(p)) {
			c.Error(p, "Empty SAML attribute name_format",
				"spec.attribute_mapping[*].name_format must not be empty, set a URN or leave it unset to use urn:oasis:names:tc:SAML:2.0:attrname-format:unspecified")
		}
	}
}

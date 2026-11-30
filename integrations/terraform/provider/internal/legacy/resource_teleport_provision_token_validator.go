/*
Copyright 2026 Gravitational, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package legacy

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	apitypes "github.com/gravitational/teleport/api/types"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
)

var _ resource.ResourceWithValidateConfig = resourceTeleportProvisionToken{}

// ValidateConfig rejects configs Teleport would rewrite.
// CaSD: api/types/provisioning.go:310
func (r resourceTeleportProvisionToken) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")
	joinMethodPath := spec.AtName("join_method")
	boundKeypair := spec.AtName("bound_keypair")
	onboarding := boundKeypair.AtName("onboarding")

	// spec.roles: CaSD normalizes each role (case, aliases), which conflicts
	// with a non-canonical role.
	rolesPath := spec.AtName("roles")
	if roles := c.List(rolesPath); tfvalidate.IsSet(roles) {
		for i, elem := range roles.Elements() {
			s, ok := elem.(types.String)
			if !ok || !tfvalidate.IsSet(s) {
				continue
			}
			normalized, err := apitypes.NewTeleportRoles([]string{s.ValueString()})
			if err != nil || len(normalized) != 1 {
				// Invalid roles are rejected by CaSD, not rewritten.
				continue
			}
			// Compare the raw value: SystemRole.String() renders some roles
			// differently (e.g. "Trusted_cluster" as "trusted_cluster").
			if canonical := string(normalized[0]); canonical != s.ValueString() {
				c.Error(rolesPath.AtListIndex(i), "Non-canonical role",
					fmt.Sprintf("role %q is normalized to %q, use %q instead", s.ValueString(), canonical, canonical))
			}
		}
	}

	// spec.join_method: CaSD replaces "" with "ec2" or "token", which
	// conflicts with an explicit "".
	joinMethod := c.String(joinMethodPath)
	if tfvalidate.IsEmpty(joinMethod) {
		c.Error(joinMethodPath, "Empty join_method",
			fmt.Sprintf("join_method set to an empty string is replaced by %q or %q, unset it or set a non-empty value",
				apitypes.JoinMethodEC2, apitypes.JoinMethodToken))
	}
	if c.HasError() {
		return
	}

	switch provisionTokenJoinMethod(joinMethod, c.List(spec.AtName("allow"))) {
	case apitypes.JoinMethodEC2:
		// spec.aws_iid_ttl: CaSD replaces 0 with 5m, which conflicts with an
		// explicit 0.
		if p := spec.AtName("aws_iid_ttl"); tfvalidate.IsZeroDuration(c.Duration(p)) {
			c.Error(p, "Zero aws_iid_ttl",
				"aws_iid_ttl set to zero is replaced by 5m for the ec2 join method, unset it or set a non-zero value")
		}
	case apitypes.JoinMethodKubernetes:
		// spec.kubernetes.type: CaSD replaces "" with "in_cluster", which
		// conflicts with an explicit "".
		// CaSD: api/types/provisioning.go:993
		if p := spec.AtName("kubernetes").AtName("type"); tfvalidate.IsEmpty(c.String(p)) {
			c.Error(p, "Empty kubernetes type",
				fmt.Sprintf("kubernetes.type set to an empty string is replaced by %q, unset it or set a non-empty value",
					apitypes.KubernetesJoinTypeInCluster))
		}
	case apitypes.JoinMethodBoundKeypair:
		validateProvisionTokenBoundKeypair(c)
	}

	// spec.bound_keypair.{onboarding.must_register_before,rotate_after}: read
	// back in UTC with second precision, which conflicts with any other
	// representation.
	c.CheckCanonicalTime(onboarding.AtName("must_register_before"), "Non-canonical timestamp")
	c.CheckCanonicalTime(boundKeypair.AtName("rotate_after"), "Non-canonical timestamp")
}

// provisionTokenJoinMethod returns the join method after CaSD defaulting, or
// "" when it depends on an unknown value.
// CaSD: api/types/provisioning.go:338
func provisionTokenJoinMethod(joinMethod types.String, allow types.List) apitypes.JoinMethod {
	switch {
	case joinMethod.IsUnknown():
		return ""
	case joinMethod.ValueString() != "":
		return apitypes.JoinMethod(joinMethod.ValueString())
	case allow.IsUnknown():
		return ""
	case len(allow.Elements()) > 0:
		return apitypes.JoinMethodEC2
	}
	return apitypes.JoinMethodToken
}

// validateProvisionTokenBoundKeypair checks spec.bound_keypair. These
// objects are not computed, so objects CaSD creates conflict with null.
// CaSD: api/types/provisioning.go:1274
func validateProvisionTokenBoundKeypair(c tfvalidate.Config) {
	p := path.Root("spec").AtName("bound_keypair")
	switch obj := c.Object(p); {
	case obj.IsUnknown():
		return
	case obj.IsNull():
		c.Error(p, "Missing bound_keypair",
			"the bound_keypair join method requires spec.bound_keypair to be set, otherwise it is created by Teleport")
		return
	}

	// spec.bound_keypair.onboarding: CaSD creates it when null.
	if onboarding := p.AtName("onboarding"); c.Object(onboarding).IsNull() {
		c.Error(onboarding, "Missing bound_keypair onboarding",
			"the bound_keypair join method requires spec.bound_keypair.onboarding to be set (it can be empty), otherwise it is created by Teleport")
	}

	// spec.bound_keypair.recovery: CaSD creates it when null.
	recovery := p.AtName("recovery")
	if c.Object(recovery).IsNull() {
		c.Error(recovery, "Missing bound_keypair recovery",
			"the bound_keypair join method requires spec.bound_keypair.recovery to be set (it can be empty), otherwise it is created by Teleport")
	}

	// spec.bound_keypair.recovery.limit: CaSD replaces 0 with 1, which
	// conflicts with an explicit 0.
	if limit := recovery.AtName("limit"); tfvalidate.IsZero(c.Int64(limit)) {
		c.Error(limit, "Zero bound_keypair recovery limit",
			"bound_keypair.recovery.limit set to zero is replaced by 1, unset it or set a non-zero value")
	}
}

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
	tftypes "github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/gravitational/teleport/api/constants"
	"github.com/gravitational/teleport/api/types"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/teleport"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdriver"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
	"github.com/gravitational/teleport/integrations/terraform/tfschema"
)

// authPreferenceID is the static identifier used in the terraform state.
// Note that types.MetaNameClusterAuthPreference is "cluster-auth-preference"
// which can't be used here without causing churn.
const authPreferenceID = "auth_preference"

// NewAuthPreferenceDataSourceType returns the cluster auth preference data source type.
func NewAuthPreferenceDataSourceType() tfdriver.DataSourceType[types.AuthPreferenceV2, tfdriver.SingletonIdentifier] {
	return tfdriver.DataSourceType[types.AuthPreferenceV2, tfdriver.SingletonIdentifier]{
		NewDataSourceClient: func(p provider.Provider) tfdriver.DataSourceClient[types.AuthPreferenceV2, tfdriver.SingletonIdentifier] {
			return teleport.NewAuthPreferenceClient(clientFromProvider(p))
		},
		Kind: types.KindClusterAuthPreference,
		Name: "auth_preference",
		Codec: tfdriver.DataSourceCodecFuncs[types.AuthPreferenceV2]{
			SchemaFunc:  tfschema.GenSchemaAuthPreferenceV2DataSource,
			ToStateFunc: tfschema.CopyAuthPreferenceV2ToTerraform,
		},
		Identifier: tfdriver.SingletonIdentifierFromName(authPreferenceID),
	}
}

// NewAuthPreferenceResourceType returns the cluster auth preference resource type.
func NewAuthPreferenceResourceType() tfdriver.ResourceType[types.AuthPreferenceV2, tfdriver.SingletonIdentifier] {
	return tfdriver.ResourceType[types.AuthPreferenceV2, tfdriver.SingletonIdentifier]{
		NewResourceClient: func(p provider.Provider) tfdriver.ResourceClient[types.AuthPreferenceV2, tfdriver.SingletonIdentifier] {
			return teleport.NewAuthPreferenceClient(clientFromProvider(p))
		},
		Kind: types.KindClusterAuthPreference,
		Name: "auth_preference",
		Codec: tfdriver.ResourceCodecFuncs[types.AuthPreferenceV2]{
			SchemaFunc:   tfschema.GenSchemaAuthPreferenceV2Resource,
			ToStateFunc:  tfschema.CopyAuthPreferenceV2ToTerraform,
			FromPlanFunc: tfschema.CopyAuthPreferenceV2FromTerraform,
		},
		Normalizer: tfdriver.CheckAndSetDefaults[types.AuthPreferenceV2](),
		Identifier: tfdriver.SingletonIdentifierPolicy[types.AuthPreferenceV2](authPreferenceID),
		ResourceRevision: func(st *types.AuthPreferenceV2) string {
			return st.GetMetadata().Revision
		},
		Validator: validateAuthPreference,
	}
}

// validateAuthPreference rejects configs Teleport would rewrite.
// CaSD: api/types/authentication.go:809
func validateAuthPreference(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")

	// spec.type: CaSD replaces "" with "local", which conflicts with an explicit "".
	if p := spec.AtName("type"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty auth type",
			fmt.Sprintf("spec.type must not be empty, set it to %q or leave it unset", constants.Local))
	}

	// spec.locking_mode: CaSD replaces "" with "best_effort", which conflicts
	// with an explicit "".
	if p := spec.AtName("locking_mode"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty locking mode",
			fmt.Sprintf("spec.locking_mode must not be empty, set it to %q or leave it unset", constants.LockingModeBestEffort))
	}

	// spec.default_session_ttl: CaSD replaces 0 with 12h, which conflicts
	// with an explicit 0.
	if p := spec.AtName("default_session_ttl"); tfvalidate.IsZeroDuration(c.Duration(p)) {
		c.Error(p, "Zero default session TTL",
			"spec.default_session_ttl must not be zero, set a positive duration or leave it unset")
	}

	secondFactorPath := spec.AtName("second_factor")
	secondFactor := c.String(secondFactorPath)
	secondFactors := c.List(spec.AtName("second_factors"))
	if c.HasError() {
		return
	}

	// spec.second_factor: CaSD rewrites the deprecated "u2f" to "webauthn",
	// which conflicts with "u2f".
	if tfvalidate.IsSet(secondFactor) && secondFactor.ValueString() == string(constants.SecondFactorU2F) {
		c.Error(secondFactorPath, "Deprecated second factor u2f",
			fmt.Sprintf("spec.second_factor %q is deprecated and rewritten to %q, use %q instead",
				constants.SecondFactorU2F, constants.SecondFactorWebauthn, constants.SecondFactorWebauthn))
	}

	// spec.second_factor: CaSD replaces "" with "otp" when second_factors is
	// empty, which conflicts with an explicit "".
	if tfvalidate.IsEmpty(secondFactor) && isNullOrEmpty(secondFactors) {
		c.Error(secondFactorPath, "Empty second factor",
			fmt.Sprintf("spec.second_factor must not be empty when spec.second_factors is empty, set it to %q or leave it unset",
				constants.SecondFactorOTP))
	}

	// The remaining rules only apply when webauthn is allowed and u2f is
	// set: CaSD then derives the webauthn settings from u2f.
	if allowed, ok := authPreferenceWebauthnAllowed(secondFactor, secondFactors); !ok || !allowed {
		return
	}
	u2f := spec.AtName("u2f")
	if !tfvalidate.IsSet(c.Object(u2f)) {
		return
	}
	webauthnPath := spec.AtName("webauthn")
	webauthn := c.Object(webauthnPath)
	if webauthn.IsUnknown() || c.HasError() {
		return
	}

	// spec.webauthn: CaSD creates it from u2f, which conflicts with null
	// because the attribute is not computed.
	if webauthn.IsNull() {
		c.Error(webauthnPath, "Missing webauthn with u2f",
			"spec.webauthn must be set when spec.u2f is set and webauthn is allowed, otherwise it is derived from spec.u2f")
		return
	}

	// spec.webauthn.rp_id: CaSD infers "" from u2f.app_id, which conflicts
	// with an explicit "".
	if p := webauthnPath.AtName("rp_id"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty webauthn rp_id with u2f",
			"spec.webauthn.rp_id must not be empty when spec.u2f is set, otherwise it is inferred from spec.u2f.app_id")
	}

	// spec.webauthn.attestation_allowed_cas: CaSD copies [] from
	// u2f.device_attestation_cas when no CA is denied, which conflicts with
	// an explicit [].
	p := webauthnPath.AtName("attestation_allowed_cas")
	u2fCAs := c.List(u2f.AtName("device_attestation_cas"))
	if tfvalidate.IsSet(u2fCAs) && len(u2fCAs.Elements()) > 0 &&
		tfvalidate.IsEmptyList(c.List(p)) && isNullOrEmpty(c.List(webauthnPath.AtName("attestation_denied_cas"))) {
		c.Error(p, "Empty webauthn attestation_allowed_cas with u2f CAs",
			"spec.webauthn.attestation_allowed_cas must not be empty when spec.u2f.device_attestation_cas is set and no denied CAs are configured, "+
				"otherwise it is copied from spec.u2f.device_attestation_cas; leave it unset or set it explicitly")
	}
}

// isNullOrEmpty reports whether a list is null or known and empty.
func isNullOrEmpty(v tftypes.List) bool {
	return v.IsNull() || tfvalidate.IsEmptyList(v)
}

// authPreferenceWebauthnAllowed mirrors IsSecondFactorWebauthnAllowed. ok is
// false when the result depends on an unknown value.
// See: api/types/authentication.go:417
func authPreferenceWebauthnAllowed(secondFactor tftypes.String, secondFactors tftypes.List) (allowed bool, ok bool) {
	if secondFactors.IsUnknown() {
		return false, false
	}
	if len(secondFactors.Elements()) > 0 {
		for _, elem := range secondFactors.Elements() {
			v, isInt := elem.(tftypes.Int64)
			if !isInt || v.IsUnknown() {
				return false, false
			}
			if !v.IsNull() && v.ValueInt64() == int64(types.SecondFactorType_SECOND_FACTOR_TYPE_WEBAUTHN) {
				return true, true
			}
		}
		return false, true
	}
	if secondFactor.IsUnknown() {
		return false, false
	}
	return slices.Contains([]constants.SecondFactorType{
		constants.SecondFactorWebauthn,
		constants.SecondFactorOn,
		constants.SecondFactorOptional,
		constants.SecondFactorU2F,
	}, constants.SecondFactorType(secondFactor.ValueString())), true
}

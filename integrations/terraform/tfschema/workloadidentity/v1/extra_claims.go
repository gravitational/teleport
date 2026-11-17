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

package v1

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	workloadidentityv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/workloadidentity/v1"

	"github.com/gravitational/teleport/integrations/terraform/tfschema/resource153"
)

// See the extra_claims exclusion in protoc-gen-terraform-workloadidentity.yaml.
const (
	extraClaimsJSONAttr        = "extra_claims_json"
	extraClaimsJSONDescription = "Additional claims that will be added to the JWT."
)

var (
	jwtPath             = []string{"spec", "spiffe", "jwt"}
	extraClaimsJSONPath = path.Root("spec").AtName("spiffe").AtName("jwt").AtName(extraClaimsJSONAttr)
)

// GenSchemaWorkloadIdentityWithExtraClaims returns the WorkloadIdentity schema
// including extra_claims_json.
func GenSchemaWorkloadIdentityWithExtraClaims(ctx context.Context) (tfsdk.Schema, diag.Diagnostics) {
	schema, diags := GenSchemaWorkloadIdentity(ctx)
	if diags.HasError() {
		return schema, diags
	}
	attrs := schema.Attributes
	for _, name := range jwtPath {
		attrs = attrs[name].Attributes.GetAttributes()
	}
	attr := attrs[extraClaimsJSONAttr]
	attr.Description = extraClaimsJSONDescription
	attrs[extraClaimsJSONAttr] = attr
	return schema, diags
}

// CopyWorkloadIdentityFromTerraformWithExtraClaims is
// CopyWorkloadIdentityFromTerraform including extra_claims_json.
func CopyWorkloadIdentityFromTerraformWithExtraClaims(ctx context.Context, tf types.Object, obj *workloadidentityv1.WorkloadIdentity) diag.Diagnostics {
	diags := CopyWorkloadIdentityFromTerraform(ctx, tf, obj)
	if diags.HasError() {
		return diags
	}
	tfJWT, ok := jwtObject(tf)
	jwt := obj.GetSpec().GetSpiffe().GetJwt()
	if !ok || jwt == nil {
		return diags
	}
	value, ok := tfJWT.Attrs[extraClaimsJSONAttr].(types.String)
	if !ok {
		diags.AddError("Error reading from Terraform object", fmt.Sprintf("Can not convert %T to String", tfJWT.Attrs[extraClaimsJSONAttr]))
		return diags
	}
	claims, err := resource153.StructFromJSON(value)
	if err != nil {
		diags.AddAttributeError(extraClaimsJSONPath, "Invalid JSON object", err.Error())
		return diags
	}
	jwt.ExtraClaims = claims
	return diags
}

// CopyWorkloadIdentityToTerraformWithExtraClaims is
// CopyWorkloadIdentityToTerraform including extra_claims_json.
func CopyWorkloadIdentityToTerraformWithExtraClaims(ctx context.Context, obj *workloadidentityv1.WorkloadIdentity, tf *types.Object) diag.Diagnostics {
	diags := CopyWorkloadIdentityToTerraform(ctx, obj, tf)
	if diags.HasError() {
		return diags
	}
	tfJWT, ok := jwtObject(*tf)
	if !ok {
		return diags
	}
	value, err := resource153.JSONFromStruct(obj.GetSpec().GetSpiffe().GetJwt().GetExtraClaims(), tfJWT.Attrs[extraClaimsJSONAttr])
	if err != nil {
		diags.AddAttributeError(extraClaimsJSONPath, "Error converting extra claims", err.Error())
		return diags
	}
	// Attrs is shared with tf, so this updates tf in place.
	tfJWT.Attrs[extraClaimsJSONAttr] = value
	return diags
}

func jwtObject(tf types.Object) (types.Object, bool) {
	obj := tf
	for _, name := range jwtPath {
		next, ok := obj.Attrs[name].(types.Object)
		if !ok || next.IsNull() || next.IsUnknown() {
			return types.Object{}, false
		}
		obj = next
	}
	return obj, true
}

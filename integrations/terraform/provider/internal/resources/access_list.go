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
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	accesslistv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/accesslist/v1"
	"github.com/gravitational/teleport/api/scopes"
	apitypes "github.com/gravitational/teleport/api/types"
	"github.com/gravitational/teleport/api/types/accesslist"
	convertv1 "github.com/gravitational/teleport/api/types/accesslist/convert/v1"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/teleport"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdriver"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
	schemav1 "github.com/gravitational/teleport/integrations/terraform/tfschema/accesslist/v1"
)

// NewAccessListDataSourceType returns the app data source type.
func NewAccessListDataSourceType() tfdriver.DataSourceType[accesslist.AccessList, tfdriver.ScopeQualifiedNameIdentifier] {
	return tfdriver.DataSourceType[accesslist.AccessList, tfdriver.ScopeQualifiedNameIdentifier]{
		NewDataSourceClient: func(p provider.Provider) tfdriver.DataSourceClient[accesslist.AccessList, tfdriver.ScopeQualifiedNameIdentifier] {
			return teleport.NewAccessListClient(clientFromProvider(p))
		},
		Kind: apitypes.KindAccessList,
		Name: apitypes.KindAccessList,
		Codec: tfdriver.DataSourceCodecFuncs[accesslist.AccessList]{
			SchemaFunc: schemav1.GenSchemaAccessListDataSource,
			ToStateFunc: func(ctx context.Context, al *accesslist.AccessList, o *types.Object) (types.Object, diag.Diagnostics) {
				return schemav1.CopyAccessListToTerraform(ctx, convertv1.ToProto(al), o)
			},
		},
		Identifier: tfdriver.PossiblyUnscopedScopeQualifiedNameIdentifierFromPath(
			tfdriver.ScopeQualifiedPath{
				Name:  path.Root("header").AtName("metadata").AtName("name"),
				Scope: path.Root("scope"),
			},
		),
	}
}

// NewAccessListResourceType returns the app resource type.
func NewAccessListResourceType() tfdriver.ResourceType[accesslist.AccessList, tfdriver.ScopeQualifiedNameIdentifier] {
	return tfdriver.ResourceType[accesslist.AccessList, tfdriver.ScopeQualifiedNameIdentifier]{
		NewResourceClient: func(p provider.Provider) tfdriver.ResourceClient[accesslist.AccessList, tfdriver.ScopeQualifiedNameIdentifier] {
			return teleport.NewAccessListClient(clientFromProvider(p))
		},
		Kind: apitypes.KindAccessList,
		Name: apitypes.KindAccessList,
		Codec: tfdriver.ResourceCodecFuncs[accesslist.AccessList]{
			SchemaFunc: schemav1.GenSchemaAccessListResource,
			ToStateFunc: func(ctx context.Context, al *accesslist.AccessList, o *types.Object) (types.Object, diag.Diagnostics) {

				return schemav1.CopyAccessListToTerraform(ctx, convertv1.ToProto(al), o)
			},
			FromPlanFunc: func(ctx context.Context, o types.Object, al *accesslist.AccessList) diag.Diagnostics {
				protoACL := new(accesslistv1.AccessList)
				diags := schemav1.CopyAccessListFromTerraform(ctx, o, protoACL)
				if diags.HasError() {
					return diags
				}

				converted, err := convertv1.FromProto(protoACL)
				if err != nil {
					diags.AddError("Error converting access list", err.Error())
					return diags
				}

				*al = *converted
				return diags

			},
		},
		Normalizer: tfdriver.CheckAndSetDefaults[accesslist.AccessList](),
		Identifier: tfdriver.PossiblyUnscopedScopeQualifiedNameIdentifierPolicy(
			tfdriver.ScopeQualifiedPath{
				Name:  path.Root("header").AtName("metadata").AtName("name"),
				Scope: path.Root("scope"),
			},
			func(av *accesslist.AccessList) scopes.QualifiedName {
				return scopes.QualifiedName{
					Name:  av.GetMetadata().Name,
					Scope: av.GetScope(),
				}
			},
		),
		ResourceRevision: func(st *accesslist.AccessList) string {
			return st.GetMetadata().Revision
		},
		Validator: validateAccessList,
	}
}

// validateAccessList rejects configs Teleport would rewrite.
// CaSD: api/types/accesslist/accesslist.go:482
// Conversion: api/types/accesslist/convert/v1/accesslist.go
func validateAccessList(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")

	// spec.type: CaSD rewrites the deprecated "dynamic" to "", which
	// conflicts with "dynamic".
	typePath := spec.AtName("type")
	listType := c.String(typePath)
	if tfvalidate.IsSet(listType) && accesslist.Type(listType.ValueString()) == accesslist.DeprecatedDynamic {
		c.Error(typePath, "Deprecated spec.type",
			fmt.Sprintf("type %q is deprecated and rewritten to \"\" by Teleport, remove it or set it to \"\"", listType.ValueString()))
	}

	// A null type is the default (reviewable) type.
	t := accesslist.Type(listType.ValueString())
	known := !listType.IsUnknown()
	validateAccessListAudit(c, known && t.IsReviewable(), known && t == accesslist.Static)
	validateAccessListOwners(c)

	for _, name := range []string{"membership_requires", "ownership_requires", "grants", "owner_grants"} {
		validateAccessListTraits(c, spec.AtName(name).AtName("traits"))
	}
	for _, name := range []string{"grants", "owner_grants"} {
		scoped := spec.AtName(name).AtName("scoped_traits")
		list := c.List(scoped)
		if !tfvalidate.IsSet(list) {
			continue
		}
		for i := range list.Elements() {
			validateAccessListTraits(c, scoped.AtListIndex(i).AtName("traits"))
		}
	}
}

// validateAccessListAudit checks spec.audit.
// CaSD: api/types/accesslist/accesslist.go:499
// Conversion: api/types/accesslist/convert/v1/accesslist.go:439
func validateAccessListAudit(c tfvalidate.Config, reviewable, static bool) {
	audit := path.Root("spec").AtName("audit")
	if !tfvalidate.IsSet(c.Object(audit)) {
		return
	}

	// allZero tracks whether every audit leaf is known and zero (or unset).
	allZero := true

	// spec.audit.recurrence.{frequency,day_of_month}: int32 enums, the
	// conversion wraps larger values. CaSD replaces 0 with a default for
	// reviewable lists, which conflicts with an explicit 0.
	checkEnum := func(field string, defaulted int) {
		p := audit.AtName("recurrence").AtName(field)
		v := c.Int64(p)
		if v.IsUnknown() {
			allZero = false
			return
		}
		if v.IsNull() {
			return
		}
		raw := v.ValueInt64()
		if raw != int64(int32(raw)) {
			c.Error(p, "Out of range spec.audit.recurrence."+field,
				fmt.Sprintf("%s %d does not fit in a 32-bit integer and would be truncated to %d", field, raw, int32(raw)))
		}
		if int32(raw) != 0 {
			allZero = false
			return
		}
		if raw == 0 && reviewable {
			c.Error(p, "Defaulted spec.audit.recurrence."+field,
				fmt.Sprintf("%s 0 is replaced by Teleport with %d for reviewable access lists, remove it or set a supported value", field, defaulted))
		}
	}
	checkEnum("frequency", int(accesslist.SixMonths))
	checkEnum("day_of_month", int(accesslist.FirstDayOfMonth))

	// Unknown nested objects or an unknown start may hold non-zero values.
	// Raw doesn't tell null from unknown, so unknowns are detected here.
	if c.Object(audit.AtName("recurrence")).IsUnknown() ||
		c.Object(audit.AtName("notifications")).IsUnknown() ||
		c.Duration(audit.AtName("notifications").AtName("start")).IsUnknown() {
		allZero = false
	}

	// spec.audit.notifications.start: CaSD replaces 0 with two weeks for
	// reviewable lists, which conflicts with an explicit 0. The raw string
	// is read because the duration type parses it.
	startPath := audit.AtName("notifications").AtName("start")
	if raw, ok := c.Raw(startPath); ok {
		d, err := time.ParseDuration(raw)
		switch {
		case err != nil || d != 0:
			// Invalid durations are reported by the duration type.
			allZero = false
		case reviewable:
			c.Error(startPath, "Defaulted spec.audit.notifications.start",
				fmt.Sprintf("start %q is replaced by Teleport with 336h (two weeks) for reviewable access lists, remove it or set a non-zero duration", raw))
		}
	}

	// spec.audit: a zero audit becomes a nil proto message, read back as
	// null, which conflicts with a set audit. Reviewable lists always get
	// defaults, so only static lists are affected.
	if static && allZero {
		c.Error(audit, "Dropped spec.audit",
			"audit with only zero values is read back as null for static access lists, remove it")
	}
}

// validateAccessListOwners checks spec.owners.
// CaSD: api/types/accesslist/accesslist.go:520
func validateAccessListOwners(c tfvalidate.Config) {
	owners := path.Root("spec").AtName("owners")
	list := c.List(owners)
	if !tfvalidate.IsSet(list) {
		return
	}

	seen := make(map[string]int, len(list.Elements()))
	for i := range list.Elements() {
		owner := owners.AtListIndex(i)

		// spec.owners[*].name: CaSD drops duplicates, which conflicts with
		// the config.
		namePath := owner.AtName("name")
		if name := c.String(namePath); tfvalidate.IsSet(name) {
			if first, ok := seen[name.ValueString()]; ok {
				c.Error(namePath, "Duplicate spec.owners name",
					fmt.Sprintf("owner %q is already listed at index %d, Teleport keeps only the first one", name.ValueString(), first))
			} else {
				seen[name.ValueString()] = i
			}
		}

		// spec.owners[*].membership_kind: unknown enum values are read back
		// as 0, which conflicts with the config.
		c.CheckEnum(owner.AtName("membership_kind"), accesslistv1.MembershipKind_name, "Invalid spec.owners membership_kind")
	}
}

// validateAccessListTraits checks a list of {key, values} traits. They are
// converted to a map and back, so duplicate keys collapse and keys are read
// back sorted, which conflicts with the config.
// Conversion: api/types/trait/convert/v1/trait.go:27
func validateAccessListTraits(c tfvalidate.Config, traits path.Path) {
	list := c.List(traits)
	if !tfvalidate.IsSet(list) {
		return
	}

	allKnown := true
	keys := make([]string, 0, len(list.Elements()))
	seen := make(map[string]struct{}, len(list.Elements()))
	for i, elem := range list.Elements() {
		keyPath := traits.AtListIndex(i).AtName("key")
		key := c.String(keyPath)
		// Children of an unknown element are read as null, not unknown.
		if elem.IsUnknown() || key.IsUnknown() {
			allKnown = false
			continue
		}
		// A null key is sent as "".
		k := key.ValueString()
		if _, ok := seen[k]; ok {
			c.Error(keyPath, "Duplicate trait key",
				fmt.Sprintf("trait key %q is listed more than once, Teleport keeps only the last entry, merge the values into a single entry", k))
			continue
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}

	if !allKnown {
		return
	}
	for i := 1; i < len(keys); i++ {
		if keys[i-1] > keys[i] {
			c.Error(traits, "Unsorted trait keys",
				fmt.Sprintf("traits are read back sorted by key, %q must be listed before %q", keys[i], keys[i-1]))
			return
		}
	}
}

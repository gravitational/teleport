/*
Copyright 2015-2022 Gravitational, Inc.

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

package tfschema

import (
	"context"
	fmt "fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// TimeValueInFutureValidator ensures that a time is in the future
type TimeValueInFutureValidator struct{}

// MustTimeBeInFuture returns TimeValueInFutureValidator
func MustTimeBeInFuture() validator.String {
	return TimeValueInFutureValidator{}
}

// Description returns validator description
func (v TimeValueInFutureValidator) Description(_ context.Context) string {
	return "Checks that a time value is in future"
}

// MarkdownDescription returns validator markdown description
func (v TimeValueInFutureValidator) MarkdownDescription(_ context.Context) string {
	return "Checks that a time value is in future"
}

// Validate performs the validation.
func (v TimeValueInFutureValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	value := req.ConfigValue
	if value.IsNull() || value.IsUnknown() {
		return
	}

	t, err := time.Parse(time.RFC3339, value.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Time validation error",
			"Value must be a valid RFC3339 timestamp.")
		return
	}

	if time.Now().After(t) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Time validation error",
			"Value must be in the future.")
		return
	}
}

// VersionValidator validates that a resource version is in the specified range
type VersionValidator struct {
	Min int
	Max int
}

// UseVersionBetween creates VersionValidator
func UseVersionBetween(min, max int) validator.String {
	return VersionValidator{min, max}
}

// Description returns validator description
func (v VersionValidator) Description(_ context.Context) string {
	return fmt.Sprintf("Checks that version string is between %v..%v", v.Min, v.Max)
}

// MarkdownDescription returns validator markdown description
func (v VersionValidator) MarkdownDescription(_ context.Context) string {
	return fmt.Sprintf("Checks that version string is between %v..%v", v.Min, v.Max)
}

// Validate performs the validation.
func (v VersionValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	value := req.ConfigValue
	if value.IsNull() || value.IsUnknown() {
		return
	}

	var version int
	fmt.Sscan(value.ValueString()[1:], &version) // strip leading v<xx>

	if version == 0 {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Version validation error",
			"Value is not a valid version (vXX).")
		return
	}

	if version < v.Min || version > v.Max {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Version validation error",
			fmt.Sprintf("Version is not in range v%v..v%v.", v.Min, v.Max))
		return
	}
}

// MapKeysPresentValidator validates that a map has the specified keys
type MapKeysPresentValidator struct {
	Keys []string
}

// UseKeysPresentValidator creates MapKeysPresentValidator
func UseMapKeysPresentValidator(keys ...string) validator.Map {
	return MapKeysPresentValidator{Keys: keys}
}

// Description returns validator description
func (v MapKeysPresentValidator) Description(_ context.Context) string {
	return fmt.Sprintf("Checks that a map has %v keys set", v.Keys)
}

// MarkdownDescription returns validator markdown description
func (v MapKeysPresentValidator) MarkdownDescription(_ context.Context) string {
	return fmt.Sprintf("Checks that a map has %v keys set", v.Keys)
}

// Validate performs the validation.
func (v MapKeysPresentValidator) ValidateMap(_ context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	value := req.ConfigValue
	if value.IsNull() || value.IsUnknown() {
		return
	}

	for _, k := range v.Keys {
		found := false
		for e := range value.Elements() {
			if e == k {
				found = true
				break
			}
		}

		if found {
			continue
		}
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Map keys validation error",
			fmt.Sprintf("Key %v must be present in the map.", k))
	}

}

// AnyOfValidator validates that at least one of the attributes is set (known and not null)
type AnyOfValidator struct {
	Keys []string
}

// UseAnyOfValidator creates AnyOfValidator
func UseAnyOfValidator(keys ...string) validator.Object {
	return AnyOfValidator{
		Keys: keys,
	}
}

// Description returns validator description
func (v AnyOfValidator) Description(_ context.Context) string {
	return fmt.Sprintf("AnyOf '%s' attributes must be present", strings.Join(v.Keys, ", "))
}

// MarkdownDescription returns validator markdown description
func (v AnyOfValidator) MarkdownDescription(_ context.Context) string {
	return fmt.Sprintf("AnyOf `%s` attributes must be present", strings.Join(v.Keys, ", "))
}

// Validate performs the validation.
func (v AnyOfValidator) ValidateObject(ctx context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	value := req.ConfigValue
	if value.IsNull() || value.IsUnknown() {
		return
	}

	for _, key := range v.Keys {
		attr, found := value.Attributes()[key]
		if found {
			tfVal, err := attr.ToTerraformValue(ctx)
			if err != nil {
				resp.Diagnostics.AddAttributeError(
					req.Path,
					"AnyOf keys validation error",
					fmt.Sprintf("Failed to convert ToTerraformValue attribute with key '%s': %v", key, err),
				)
				return
			}
			if !tfVal.IsKnown() || !tfVal.IsNull() {
				return
			}
		}
	}

	resp.Diagnostics.AddAttributeError(
		req.Path,
		"AnyOf keys validation error",
		fmt.Sprintf("AnyOf '%s' keys must be present", strings.Join(v.Keys, ", ")),
	)
}

// SAMLIdPServiceProviderAttributeNameFormatValidator validates that an attribute name_format is a URN.
//
// The Teleport API accepts short aliases ("basic", "uri", "unspecified") but normalizes
// them to full URNs on write. If the provider passes a short alias, the returned value
// will differ from the planned value, causing Terraform to report an inconsistent result
// and taint the resource.
//
// We validate only that the value contains ":" rather than enumerating known URNs because
// name_format is defined as anyURI in the SAML 2.0 spec (§2.7.3.1), and any valid URN
// contains ":". This rejects all short aliases without hardcoding a list that could become
// stale if Teleport adds support for new formats.
//
// TODO: Figure out how to make the generator support plan modifiers on fields nested inside
// ListNestedAttributes, then replace this validator with an attribute plan modifier on
// SAMLAttributeMapping.NameFormat that prefixes short names with
// "urn:oasis:names:tc:SAML:2.0:attrname-format:" and mark the field Computed.
type SAMLIdPServiceProviderAttributeNameFormatValidator struct{}

// SAMLIdPAttributeNameFormatValidator returns SAMLIdPServiceProviderAttributeNameFormatValidator.
func SAMLIdPAttributeNameFormatValidator() validator.String {
	return SAMLIdPServiceProviderAttributeNameFormatValidator{}
}

func (v SAMLIdPServiceProviderAttributeNameFormatValidator) Description(_ context.Context) string {
	return "name_format must be a URN (e.g. urn:oasis:names:tc:SAML:2.0:attrname-format:basic)"
}

func (v SAMLIdPServiceProviderAttributeNameFormatValidator) MarkdownDescription(_ context.Context) string {
	return "`name_format` must be a URN (e.g. `urn:oasis:names:tc:SAML:2.0:attrname-format:basic`)"
}

func (v SAMLIdPServiceProviderAttributeNameFormatValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	value := req.ConfigValue
	if value.IsNull() || value.IsUnknown() || value.ValueString() == "" {
		return
	}
	if !strings.Contains(value.ValueString(), ":") {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"name_format validation error",
			fmt.Sprintf("%q is not a valid URN; use the full URN form (e.g. urn:oasis:names:tc:SAML:2.0:attrname-format:basic).", value.ValueString()),
		)
		return
	}
}

// SAMLIdPServiceProviderSpecValidator validates the spec field combination rules
//
// The only error omitted is if neither entity_descriptor nor entity_id+acs_url
// are provided. It warns on other combinations that can cause idempotency or
// other issues.
type SAMLIdPServiceProviderSpecValidator struct{}

// SAMLIdPSpecValidator returns SAMLIdPServiceProviderSpecValidator.
func SAMLIdPSpecValidator() validator.Object {
	return SAMLIdPServiceProviderSpecValidator{}
}

const SamlIdPServiceProviderDescription = "When setting `attribute_mapping`, prefer `entity_id` and `acs_url` to `entity_descriptor`. " +
	"The API will update `entity_descriptor` with `attribute_mapping`, causing Terraform to taint the " +
	"resource if the a matching attribute_mapping isn't in the user-provided entity_descriptor."

func (v SAMLIdPServiceProviderSpecValidator) Description(_ context.Context) string {
	return SamlIdPServiceProviderDescription
}

func (v SAMLIdPServiceProviderSpecValidator) MarkdownDescription(_ context.Context) string {
	return SamlIdPServiceProviderDescription
}

func (v SAMLIdPServiceProviderSpecValidator) ValidateObject(_ context.Context, req validator.ObjectRequest, resp *validator.ObjectResponse) {
	spec := req.ConfigValue
	if spec.IsNull() || spec.IsUnknown() {
		return
	}

	entityDescriptor, _ := spec.Attributes()["entity_descriptor"].(types.String)
	entityID, _ := spec.Attributes()["entity_id"].(types.String)
	acsURL, _ := spec.Attributes()["acs_url"].(types.String)
	attrMapping, _ := spec.Attributes()["attribute_mapping"].(types.List)

	if !entityDescriptor.IsNull() && !attrMapping.IsNull() {
		resp.Diagnostics.AddWarning("entity_descriptor and attribute_mapping cause idempotency issues",
			"You've provided both `entity_descriptor` and `attribute_mapping`. The Teleport API accepts "+
				"this configuration, but it will rewrite the `entity_descriptor` to include `attribute_mapping`. "+
				"This will cause Terraform to detect changes on the next apply. Prefer `entity_id` and `acs_url` "+
				"with `attribute_mapping`.")
	}

	if entityDescriptor.IsNull() && (entityID.IsNull() || acsURL.IsNull()) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Entity not provided",
			"Either entity_descriptor or entity_id and acs_url must be provided",
		)
	}
	if !entityDescriptor.IsNull() && (!entityID.IsNull() || !acsURL.IsNull()) {
		resp.Diagnostics.AddAttributeWarning(
			req.Path,
			"User must match multiple entity_id/acs_url values",
			"You've provided both `entity_id` or `acs_url` and `entity_descriptor` (which contains entity_id and acs_url). "+
				"Either provide only one or make sure the two values match. Apply will fail if the entity_id values differ.",
		)
	}

}

// Int64AtLeastValidator validates that an integer field is greater than or
// equal to a minimum value.
type Int64AtLeastValidator struct {
	Min int64
}

// UseInt64AtLeast creates Int64AtLeastValidator
func UseInt64AtLeast(min int64) validator.Int64 {
	return Int64AtLeastValidator{Min: min}
}

// Description returns validator description
func (v Int64AtLeastValidator) Description(_ context.Context) string {
	return fmt.Sprintf("Checks that value is at least %d", v.Min)
}

// MarkdownDescription returns validator markdown description
func (v Int64AtLeastValidator) MarkdownDescription(_ context.Context) string {
	return fmt.Sprintf("Checks that value is at least %d", v.Min)
}

// Validate performs the validation.
func (v Int64AtLeastValidator) ValidateInt64(_ context.Context, req validator.Int64Request, resp *validator.Int64Response) {
	value := req.ConfigValue
	if value.IsNull() || value.IsUnknown() {
		return
	}

	if value.ValueInt64() < v.Min {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Field validation error",
			fmt.Sprintf("Value must be at least %d, got %d.", v.Min, value.ValueInt64()))
	}
}

// UseValueIn creates a StringValueValidator
func UseValueIn(allowed ...string) validator.String {
	return StringValueValidator{allowed}
}

// StringValueValidator validates that a resource string field is in a set of allowed values.
type StringValueValidator struct {
	AllowedValues []string
}

// Description returns validator description
func (v StringValueValidator) Description(_ context.Context) string {
	return fmt.Sprintf("Checks that string field is one of %v", v.AllowedValues)
}

// MarkdownDescription returns validator markdown description
func (v StringValueValidator) MarkdownDescription(_ context.Context) string {
	return fmt.Sprintf("Checks that string field is one of %v", v.AllowedValues)
}

// Validate performs the validation.
func (v StringValueValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	value := req.ConfigValue
	if value.IsUnknown() {
		// Defer validation until the value is known (e.g. comes from a variable).
		return
	}
	if value.IsNull() {
		if !slices.Contains(v.AllowedValues, "") {
			resp.Diagnostics.AddAttributeError(
				req.Path,
				"Field validation error",
				"Value is unset but empty string is not a valid value.")
		}
		return
	}

	if !slices.Contains(v.AllowedValues, value.ValueString()) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Field validation error",
			fmt.Sprintf("%q is not in the allowed set (%v).", value.ValueString(), v.AllowedValues))
	}
}

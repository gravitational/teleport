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
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	apitypes "github.com/gravitational/teleport/api/types"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
)

var _ resource.ResourceWithValidateConfig = resourceTeleportDiscoveryConfig{}

// ValidateConfig rejects configs the matchers' CaSD would rewrite.
// CaSD: api/types/discoveryconfig/discoveryconfig.go:156
func (r resourceTeleportDiscoveryConfig) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")

	for _, p := range dcMatchers(c, spec.AtName("aws")) {
		validateDiscoveryConfigAWSMatcher(c, p)
	}
	for _, p := range dcMatchers(c, spec.AtName("azure")) {
		validateDiscoveryConfigAzureMatcher(c, p)
	}
	for _, p := range dcMatchers(c, spec.AtName("gcp")) {
		validateDiscoveryConfigGCPMatcher(c, p)
	}
	// spec.kube[*].{types,namespaces,labels}: CaSD replaces empty values
	// with a default, which conflicts with an explicit empty value.
	// CaSD: api/types/matchers_kube.go:39
	for _, p := range dcMatchers(c, spec.AtName("kube")) {
		dcCheckEmptyList(c, p.AtName("types"), fmt.Sprintf("[%q]", apitypes.KubernetesMatchersApp))
		dcCheckEmptyList(c, p.AtName("namespaces"), `["*"]`)
		dcCheckEmptyMap(c, p.AtName("labels"), `{"*" = ["*"]}`)
	}
}

// validateDiscoveryConfigAWSMatcher checks an AWS matcher.
// CaSD: api/types/matchers_aws.go:140
func validateDiscoveryConfigAWSMatcher(c tfvalidate.Config, p path.Path) {
	// tags: CaSD replaces {} with the wildcard, which conflicts with {}.
	dcCheckEmptyMap(c, p.AtName("tags"), `{"*" = ["*"]}`)

	matcherTypes, ok := dcStrings(c.List(p.AtName("types")))
	if !ok || !slices.Contains(matcherTypes, apitypes.AWSMatcherEC2) {
		return
	}

	// install.enroll_mode (ec2): CaSD replaces 0 with 1 (script), or 2
	// (EICE) with an integration, which conflicts with an explicit 0.
	// CaSD: api/types/matchers_aws.go:210
	install := p.AtName("install")
	if tfvalidate.IsSet(c.Object(install)) {
		if mode := install.AtName("enroll_mode"); tfvalidate.IsZero(c.Int64(mode)) {
			c.Error(mode, "Zero enroll_mode",
				"enroll_mode 0 (unspecified) is replaced by 1 (script), or 2 (EICE) when integration is set, for ec2 matchers; unset it or set it explicitly")
		}
		// install.* (ec2): CaSD replaces "" with a default, which conflicts
		// with an explicit "".
		for _, name := range []string{"join_method", "join_token", "sshd_config", "script_name"} {
			dcCheckEmptyString(c, install.AtName(name), "ec2")
		}
	}
	// ssm.document_name (ec2): CaSD replaces "" with a default.
	dcCheckEmptyString(c, p.AtName("ssm").AtName("document_name"), "ec2")
}

// validateDiscoveryConfigAzureMatcher checks an Azure matcher.
// CaSD: api/types/matchers_azure.go:77
func validateDiscoveryConfigAzureMatcher(c tfvalidate.Config, p path.Path) {
	// regions, subscriptions, resource_groups: CaSD replaces [] or lists
	// holding the wildcard with ["*"], which conflicts with the config.
	for _, name := range []string{"regions", "subscriptions", "resource_groups"} {
		dcCheckEmptyList(c, p.AtName(name), `["*"]`)
		dcCheckWildcardMixed(c, p.AtName(name))
	}
	// tags: CaSD replaces {} with the wildcard, which conflicts with {}.
	dcCheckEmptyMap(c, p.AtName("tags"), `{"*" = ["*"]}`)

	matcherTypes, ok := dcStrings(c.List(p.AtName("types")))
	if !ok {
		return
	}
	// install_params.* (vm, windows-vm): CaSD replaces "" with a default,
	// which conflicts with an explicit "".
	install := p.AtName("install_params")
	if slices.Contains(matcherTypes, apitypes.AzureMatcherVM) {
		for _, name := range []string{"join_method", "join_token", "script_name"} {
			dcCheckEmptyString(c, install.AtName(name), apitypes.AzureMatcherVM)
		}
	}
	if slices.Contains(matcherTypes, apitypes.AzureMatcherWindowsVM) {
		dcCheckEmptyString(c, install.AtName("windows_script_name"), apitypes.AzureMatcherWindowsVM)
	}
}

// validateDiscoveryConfigGCPMatcher checks a GCP matcher.
// CaSD: api/types/matchers_gcp.go:70
func validateDiscoveryConfigGCPMatcher(c tfvalidate.Config, p path.Path) {
	// locations: CaSD replaces [] or lists holding the wildcard with ["*"],
	// which conflicts with the config.
	dcCheckEmptyList(c, p.AtName("locations"), `["*"]`)
	dcCheckWildcardMixed(c, p.AtName("locations"))
	// labels: CaSD replaces {} with tags or the wildcard, which conflicts with {}.
	dcCheckEmptyMap(c, p.AtName("labels"), `tags, or {"*" = ["*"]}`)

	matcherTypes, ok := dcStrings(c.List(p.AtName("types")))
	if !ok || !slices.Contains(matcherTypes, apitypes.GCPMatcherCompute) {
		return
	}

	// install_params (gce): CaSD creates it, which conflicts with null
	// because the attribute is not computed.
	installPath := p.AtName("install_params")
	install := c.Object(installPath)
	if install.IsUnknown() {
		return
	}
	if install.IsNull() {
		c.Error(installPath, "Missing GCP install_params",
			fmt.Sprintf("install_params is populated by Teleport for %q matchers, set it (install_params = {} is enough)", apitypes.GCPMatcherCompute))
		return
	}
	// install_params.* (gce): CaSD replaces "" with a default, which
	// conflicts with an explicit "".
	for _, name := range []string{"join_method", "join_token", "script_name"} {
		dcCheckEmptyString(c, installPath.AtName(name), apitypes.GCPMatcherCompute)
	}
}

// dcMatchers returns the paths of the known elements of a matcher list.
func dcMatchers(c tfvalidate.Config, p path.Path) []path.Path {
	list := c.List(p)
	if !tfvalidate.IsSet(list) {
		return nil
	}
	var out []path.Path
	for i, elem := range list.Elements() {
		if tfvalidate.IsSet(elem) {
			out = append(out, p.AtListIndex(i))
		}
	}
	return out
}

// dcCheckEmptyString rejects an explicit "" that CaSD replaces.
func dcCheckEmptyString(c tfvalidate.Config, p path.Path, matcherType string) {
	if tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty install default",
			fmt.Sprintf("%s \"\" is replaced by a default for %q matchers, unset it or set it explicitly", dcName(p), matcherType))
	}
}

// dcCheckEmptyList rejects an explicit [] that CaSD replaces.
func dcCheckEmptyList(c tfvalidate.Config, p path.Path, replacement string) {
	if tfvalidate.IsEmptyList(c.List(p)) {
		dcEmptySelectorError(c, p, replacement)
	}
}

// dcCheckEmptyMap rejects an explicit {} that CaSD replaces.
func dcCheckEmptyMap(c tfvalidate.Config, p path.Path, replacement string) {
	if tfvalidate.IsEmptyMap(c.Map(p)) {
		dcEmptySelectorError(c, p, replacement)
	}
}

func dcEmptySelectorError(c tfvalidate.Config, p path.Path, replacement string) {
	c.Error(p, "Empty matcher selector",
		fmt.Sprintf("an empty %s is replaced by %s, unset it or set it explicitly", dcName(p), replacement))
}

// dcCheckWildcardMixed rejects a list holding "*" and other values, which
// CaSD replaces with ["*"].
func dcCheckWildcardMixed(c tfvalidate.Config, p path.Path) {
	values, ok := dcStrings(c.List(p))
	if ok && len(values) > 1 && slices.Contains(values, apitypes.Wildcard) {
		c.Error(p, "Wildcard mixed with values",
			fmt.Sprintf("%s containing %q is replaced by [%q], remove the other values", dcName(p), apitypes.Wildcard, apitypes.Wildcard))
	}
}

// dcStrings returns the known values of a list of strings. It returns false
// when the list is null or unknown.
func dcStrings(list types.List) ([]string, bool) {
	if !tfvalidate.IsSet(list) {
		return nil, false
	}
	out := make([]string, 0, len(list.Elements()))
	for _, elem := range list.Elements() {
		if s, ok := elem.(types.String); ok && tfvalidate.IsSet(s) {
			out = append(out, s.ValueString())
		}
	}
	return out, true
}

// dcName returns the last attribute name of p, used in details.
func dcName(p path.Path) string {
	steps := p.Steps()
	name, _ := steps[len(steps)-1].(path.PathStepAttributeName)
	return string(name)
}

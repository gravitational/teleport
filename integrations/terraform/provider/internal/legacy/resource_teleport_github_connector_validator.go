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

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
)

var _ resource.ResourceWithValidateConfig = resourceTeleportGithubConnector{}

// ValidateConfig rejects configs Teleport would rewrite.
// CaSD (Enterprise only): e/api/types/github.go:35
//
// Enterprise also stores non-empty endpoint URLs as url.Parse(v).String(),
// so non-normalized URLs (e.g. "HTTPS://host") might break as well. This
// should be handled with a custom type supporting semantic equality.
func (r resourceTeleportGithubConnector) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")

	// spec.endpoint_url: CaSD replaces "" with "https://github.com", which
	// conflicts with an explicit "".
	if p := spec.AtName("endpoint_url"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty GitHub endpoint URL",
			"spec.endpoint_url must not be empty, set a URL or leave it unset to use https://github.com")
	}

	// spec.api_endpoint_url: CaSD derives "" from spec.endpoint_url, which
	// conflicts with an explicit "".
	if p := spec.AtName("api_endpoint_url"); tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty GitHub API endpoint URL",
			"spec.api_endpoint_url must not be empty, set a URL or leave it unset to derive it from spec.endpoint_url")
	}
}

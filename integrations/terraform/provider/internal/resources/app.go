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
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/gravitational/teleport/api/scopes"
	apitypes "github.com/gravitational/teleport/api/types"
	awsutils "github.com/gravitational/teleport/api/utils/aws"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/teleport"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdriver"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
	"github.com/gravitational/teleport/integrations/terraform/tfschema"
)

// NewAppDataSourceType returns the app data source type.
func NewAppDataSourceType() tfdriver.DataSourceType[apitypes.AppV3, tfdriver.ScopeQualifiedNameIdentifier] {
	return tfdriver.DataSourceType[apitypes.AppV3, tfdriver.ScopeQualifiedNameIdentifier]{
		NewDataSourceClient: func(p provider.Provider) tfdriver.DataSourceClient[apitypes.AppV3, tfdriver.ScopeQualifiedNameIdentifier] {
			return teleport.NewAppClient(clientFromProvider(p))
		},
		Kind: apitypes.KindApp,
		Name: apitypes.KindApp,
		Codec: tfdriver.DataSourceCodecFuncs[apitypes.AppV3]{
			SchemaFunc:  tfschema.GenSchemaAppV3DataSource,
			ToStateFunc: tfschema.CopyAppV3ToTerraform,
		},
		Identifier: tfdriver.PossiblyUnscopedScopeQualifiedNameIdentifierFromPath(
			tfdriver.ScopeQualifiedPath{
				Name:  path.Root("metadata").AtName("name"),
				Scope: path.Root("scope"),
			},
		),
	}
}

// NewAppResourceType returns the app resource type.
func NewAppResourceType() tfdriver.ResourceType[apitypes.AppV3, tfdriver.ScopeQualifiedNameIdentifier] {
	return tfdriver.ResourceType[apitypes.AppV3, tfdriver.ScopeQualifiedNameIdentifier]{
		NewResourceClient: func(p provider.Provider) tfdriver.ResourceClient[apitypes.AppV3, tfdriver.ScopeQualifiedNameIdentifier] {
			return teleport.NewAppClient(clientFromProvider(p))
		},
		Kind: apitypes.KindApp,
		Name: apitypes.KindApp,
		Codec: tfdriver.ResourceCodecFuncs[apitypes.AppV3]{
			SchemaFunc:   tfschema.GenSchemaAppV3Resource,
			ToStateFunc:  tfschema.CopyAppV3ToTerraform,
			FromPlanFunc: tfschema.CopyAppV3FromTerraform,
		},
		Normalizer: tfdriver.CheckAndSetDefaults[apitypes.AppV3](),
		Identifier: tfdriver.PossiblyUnscopedScopeQualifiedNameIdentifierPolicy(
			tfdriver.ScopeQualifiedPath{
				Name:  path.Root("metadata").AtName("name"),
				Scope: path.Root("scope"),
			},
			func(av *apitypes.AppV3) scopes.QualifiedName {
				return scopes.QualifiedName{
					Name:  av.GetMetadata().Name,
					Scope: av.GetScope(),
				}
			}),
		ResourceRevision: func(st *apitypes.AppV3) string {
			return st.GetMetadata().Revision
		},
		Validator: validateApp,
	}
}

// validateApp rejects configs Teleport would rewrite.
// CaSD: api/types/app.go:505
func validateApp(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")

	// kind: CaSD always sets "app", which conflicts with any other value.
	kindPath := path.Root("kind")
	if kind := c.String(kindPath); tfvalidate.IsSet(kind) && kind.ValueString() != apitypes.KindApp {
		c.Error(kindPath, "Invalid kind",
			fmt.Sprintf("kind must be %q or unset, got %q", apitypes.KindApp, kind.ValueString()))
	}

	uriPath := spec.AtName("uri")
	cloudPath := spec.AtName("cloud")
	subKindPath := path.Root("sub_kind")
	uri := c.String(uriPath)
	cloud := c.String(cloudPath)
	mcpCommand := c.String(spec.AtName("mcp").AtName("command"))
	inference := c.Object(spec.AtName("inference"))
	subKind := c.String(subKindPath)
	if c.HasError() {
		return
	}

	// spec.uri: CaSD derives "" from cloud, mcp.command or inference, which
	// conflicts with an explicit "".
	if tfvalidate.IsEmpty(uri) {
		var source string
		switch {
		case tfvalidate.IsNonEmpty(cloud):
			source = "cloud"
		case tfvalidate.IsNonEmpty(mcpCommand):
			source = "mcp.command"
		case tfvalidate.IsSet(inference):
			source = "inference"
		}
		if source != "" {
			c.Error(uriPath, "Empty uri",
				fmt.Sprintf("an empty uri is replaced by a default derived from %s, unset it or set it explicitly", source))
		}
	}

	effectiveURI, uriKnown := appEffectiveURI(uri, cloud, mcpCommand, inference)

	// spec.cloud: CaSD replaces "" with "AWS" for AWS console URIs, which
	// conflicts with an explicit "".
	if tfvalidate.IsEmpty(cloud) && uriKnown && awsutils.IsConsoleURL(effectiveURI) {
		c.Error(cloudPath, "Empty cloud",
			fmt.Sprintf("cloud is set to %q for AWS console URIs, unset it or set it to %q", apitypes.CloudAWS, apitypes.CloudAWS))
	}

	// sub_kind: CaSD overwrites it for MCP and LLM apps, which conflicts with
	// any other value.
	if tfvalidate.IsSet(subKind) && uriKnown {
		var expected string
		switch {
		case apitypes.IsAppMCP(effectiveURI):
			expected = apitypes.SubKindMCP
		case strings.HasPrefix(effectiveURI, apitypes.SchemeLLMEndpoint+"://"):
			expected = apitypes.SubKindLLM
		}
		if expected != "" && subKind.ValueString() != expected {
			c.Error(subKindPath, "Invalid sub_kind",
				fmt.Sprintf("sub_kind is set to %q for this app, unset it or set it to %q, got %q", expected, expected, subKind.ValueString()))
		}
	}
}

// appEffectiveURI mirrors the spec.uri defaulting in CaSD. It returns false
// when the URI depends on an unknown value.
// CaSD: api/types/app.go:516
func appEffectiveURI(uri, cloud, mcpCommand types.String, inference types.Object) (string, bool) {
	switch {
	case uri.IsUnknown():
		return "", false
	case uri.ValueString() != "":
		return uri.ValueString(), true
	case cloud.IsUnknown():
		return "", false
	case cloud.ValueString() != "":
		return "cloud://" + cloud.ValueString(), true
	case mcpCommand.IsUnknown():
		return "", false
	case mcpCommand.ValueString() != "":
		return apitypes.SchemeMCPStdio + "://", true
	case inference.IsUnknown():
		return "", false
	case !inference.IsNull():
		return apitypes.SchemeLLMEndpoint + "://", true
	}
	return "", true
}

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
	"math"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/gravitational/teleport/api/types"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/teleport"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdriver"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
	"github.com/gravitational/teleport/integrations/terraform/tfschema"
)

// clusterNetworkingConfigID is the static identifier used in the terraform state.
// Note that types.MetaNameClusterNetworkingConfig is "cluster-networking-config"
// which can't be used here without causing churn.
const clusterNetworkingConfigID = "cluster_networking_config"

// NewClusterNetworkingConfigDataSourceType returns the cluster networking config data source type.
func NewClusterNetworkingConfigDataSourceType() tfdriver.DataSourceType[types.ClusterNetworkingConfigV2, tfdriver.SingletonIdentifier] {
	return tfdriver.DataSourceType[types.ClusterNetworkingConfigV2, tfdriver.SingletonIdentifier]{
		NewDataSourceClient: func(p provider.Provider) tfdriver.DataSourceClient[types.ClusterNetworkingConfigV2, tfdriver.SingletonIdentifier] {
			return teleport.NewClusterNetworkingConfigClient(clientFromProvider(p))
		},
		Kind: types.KindClusterNetworkingConfig,
		Name: types.KindClusterNetworkingConfig,
		Codec: tfdriver.DataSourceCodecFuncs[types.ClusterNetworkingConfigV2]{
			SchemaFunc:  tfschema.GenSchemaClusterNetworkingConfigV2DataSource,
			ToStateFunc: tfschema.CopyClusterNetworkingConfigV2ToTerraform,
		},
		Identifier: tfdriver.SingletonIdentifierFromName(clusterNetworkingConfigID),
	}
}

// NewClusterNetworkingConfigResourceType returns the cluster networking config resource type.
func NewClusterNetworkingConfigResourceType() tfdriver.ResourceType[types.ClusterNetworkingConfigV2, tfdriver.SingletonIdentifier] {
	return tfdriver.ResourceType[types.ClusterNetworkingConfigV2, tfdriver.SingletonIdentifier]{
		NewResourceClient: func(p provider.Provider) tfdriver.ResourceClient[types.ClusterNetworkingConfigV2, tfdriver.SingletonIdentifier] {
			return teleport.NewClusterNetworkingConfigClient(clientFromProvider(p))
		},
		Kind: types.KindClusterNetworkingConfig,
		Name: types.KindClusterNetworkingConfig,
		Codec: tfdriver.ResourceCodecFuncs[types.ClusterNetworkingConfigV2]{
			SchemaFunc:   tfschema.GenSchemaClusterNetworkingConfigV2Resource,
			ToStateFunc:  tfschema.CopyClusterNetworkingConfigV2ToTerraform,
			FromPlanFunc: tfschema.CopyClusterNetworkingConfigV2FromTerraform,
		},
		Normalizer: tfdriver.CheckAndSetDefaults[types.ClusterNetworkingConfigV2](),
		Identifier: tfdriver.SingletonIdentifierPolicy[types.ClusterNetworkingConfigV2](clusterNetworkingConfigID),
		ResourceRevision: func(st *types.ClusterNetworkingConfigV2) string {
			return st.GetMetadata().Revision
		},
		Validator: validateClusterNetworkingConfig,
	}
}

// validateClusterNetworkingConfig rejects configs Teleport would rewrite.
// CaSD: api/types/networking.go:343
func validateClusterNetworkingConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")
	tunnel := spec.AtName("tunnel_strategy")
	agentMesh := tunnel.AtName("agent_mesh")
	proxyPeering := tunnel.AtName("proxy_peering")

	// spec.keep_alive_interval: CaSD replaces 0 with the default, which
	// conflicts with an explicit 0.
	if p := spec.AtName("keep_alive_interval"); tfvalidate.IsZeroDuration(c.Duration(p)) {
		c.Error(p, "Zero keep_alive_interval",
			"keep_alive_interval set to zero is replaced by the default value, unset it or set a non-zero duration")
	}

	// spec.keep_alive_count_max: CaSD replaces 0 with the default, which
	// conflicts with an explicit 0.
	if p := spec.AtName("keep_alive_count_max"); tfvalidate.IsZero(c.Int64(p)) {
		c.Error(p, "Zero keep_alive_count_max",
			"keep_alive_count_max set to 0 is replaced by the default value, unset it or set a non-zero value")
	}

	// spec.tunnel_strategy.proxy_peering.agent_connection_count: CaSD
	// replaces 0 with the default, which conflicts with an explicit 0.
	if p := proxyPeering.AtName("agent_connection_count"); tfvalidate.IsZero(c.Int64(p)) {
		c.Error(p, "Zero agent_connection_count",
			"agent_connection_count set to 0 is replaced by the default value, unset it or set a non-zero value")
	}

	// spec.tunnel_strategy.agent_mesh.active: not sent to Teleport, read back
	// as null, which conflicts with any set value.
	if p := agentMesh.AtName("active"); tfvalidate.IsSet(c.Bool(p)) {
		c.Error(p, "Unsupported agent_mesh.active",
			"agent_mesh.active is ignored by Teleport and must not be set, use agent_mesh = {} instead")
	}

	// spec.tunnel_strategy: a oneof, proxy_peering wins and agent_mesh is
	// read back as null, which conflicts with a set agent_mesh.
	if tfvalidate.IsSet(c.Object(agentMesh)) && tfvalidate.IsSet(c.Object(proxyPeering)) {
		c.Error(tunnel, "Conflicting tunnel strategies", "only one of agent_mesh or proxy_peering can be set")
	}

	// int32/uint32 in Teleport, the conversion wraps out-of-range values.
	c.CheckRange(spec.AtName("assist_command_execution_workers"), math.MinInt32, math.MaxInt32, "Integer out of range")
	c.CheckRange(spec.AtName("proxy_listener_mode"), math.MinInt32, math.MaxInt32, "Integer out of range")
	c.CheckRange(spec.AtName("routing_strategy"), math.MinInt32, math.MaxInt32, "Integer out of range")
	c.CheckRange(proxyPeering.AtName("disconnect_threshold_seconds"), 0, math.MaxUint32, "Integer out of range")
}

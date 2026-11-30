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

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	apitypes "github.com/gravitational/teleport/api/types"
	atlasutils "github.com/gravitational/teleport/api/utils/atlas"
	awsutils "github.com/gravitational/teleport/api/utils/aws"
	azureutils "github.com/gravitational/teleport/api/utils/azure"
	gcputils "github.com/gravitational/teleport/api/utils/gcp"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/teleport"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdriver"
	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfvalidate"
	"github.com/gravitational/teleport/integrations/terraform/tfschema"
)

// NewDatabaseDataSourceType returns the database data source type.
func NewDatabaseDataSourceType() tfdriver.DataSourceType[apitypes.DatabaseV3, tfdriver.NameIdentifier] {
	return tfdriver.DataSourceType[apitypes.DatabaseV3, tfdriver.NameIdentifier]{
		NewDataSourceClient: func(p provider.Provider) tfdriver.DataSourceClient[apitypes.DatabaseV3, tfdriver.NameIdentifier] {
			return teleport.NewDatabaseClient(clientFromProvider(p))
		},
		Kind: apitypes.KindDatabase,
		Name: "database",
		Codec: tfdriver.DataSourceCodecFuncs[apitypes.DatabaseV3]{
			SchemaFunc:  tfschema.GenSchemaDatabaseV3DataSource,
			ToStateFunc: tfschema.CopyDatabaseV3ToTerraform,
		},
		Identifier: tfdriver.NameIdentifierFromPath(path.Root("metadata").AtName("name")),
	}
}

// NewDatabaseResourceType returns the database resource type.
func NewDatabaseResourceType() tfdriver.ResourceType[apitypes.DatabaseV3, tfdriver.NameIdentifier] {
	return tfdriver.ResourceType[apitypes.DatabaseV3, tfdriver.NameIdentifier]{
		NewResourceClient: func(p provider.Provider) tfdriver.ResourceClient[apitypes.DatabaseV3, tfdriver.NameIdentifier] {
			return teleport.NewDatabaseClient(clientFromProvider(p))
		},
		Kind: apitypes.KindDatabase,
		Name: "database",
		Codec: tfdriver.ResourceCodecFuncs[apitypes.DatabaseV3]{
			SchemaFunc:   tfschema.GenSchemaDatabaseV3Resource,
			ToStateFunc:  tfschema.CopyDatabaseV3ToTerraform,
			FromPlanFunc: tfschema.CopyDatabaseV3FromTerraform,
		},
		Normalizer: tfdriver.CheckAndSetDefaults[apitypes.DatabaseV3](),
		Validator:  validateDatabase,
		Identifier: tfdriver.NameIdentifierPolicy(path.Root("metadata").AtName("name"), func(database *apitypes.DatabaseV3) string {
			return database.GetMetadata().Name
		}),
		ResourceRevision: func(st *apitypes.DatabaseV3) string {
			return st.GetMetadata().Revision
		},
	}
}

// validateDatabase rejects configs Teleport would rewrite.
// CaSD: api/types/database.go:754
func validateDatabase(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	c := tfvalidate.New(ctx, req, resp)
	spec := path.Root("spec")
	uriPath := spec.AtName("uri")

	protocol := c.String(spec.AtName("protocol"))
	uri := c.String(uriPath)

	// spec.ad.krb5_file: CaSD replaces "" with /etc/krb5.conf when
	// spec.ad.domain is set, which conflicts with an explicit "".
	ad := spec.AtName("ad")
	if p := ad.AtName("krb5_file"); tfvalidate.IsNonEmpty(c.String(ad.AtName("domain"))) && tfvalidate.IsEmpty(c.String(p)) {
		c.Error(p, "Empty AD krb5_file",
			"spec.ad.krb5_file must not be empty when spec.ad.domain is set, it is defaulted to \"/etc/krb5.conf\". Set a path or leave it unset")
	}

	if c.HasError() || !tfvalidate.IsSet(uri) {
		return
	}

	// spec.uri: CaSD derives "" for AWS Keyspaces, DynamoDB and Spanner,
	// which conflicts with an explicit "". Other databases reject "".
	if uri.ValueString() == "" {
		c.Error(uriPath, "Empty database URI", "spec.uri must not be empty")
		return
	}

	if !tfvalidate.IsSet(protocol) {
		return
	}

	// spec.uri: CaSD prefixes ClickHouse "host:port" URIs with a scheme,
	// which conflicts with the config.
	// CaSD: api/types/database.go:1032
	switch p, u := protocol.ValueString(), uri.ValueString(); p {
	case apitypes.DatabaseProtocolClickHouse, apitypes.DatabaseProtocolClickHouseHTTP:
		if len(strings.Split(u, ":")) != 2 {
			break
		}
		scheme := "clickhouse"
		if p == apitypes.DatabaseProtocolClickHouseHTTP {
			scheme = "https"
		}
		if p == apitypes.DatabaseProtocolClickHouse || !strings.HasPrefix(u, "https") {
			c.Error(uriPath, "Non-canonical ClickHouse URI",
				fmt.Sprintf("spec.uri %q is rewritten to %q, use %q instead", u, scheme+"://"+u, scheme+"://"+u))
		}
	}

	db, ok := readDatabaseSpecConfig(c, protocol.ValueString(), uri.ValueString())
	if !ok || c.HasError() {
		return
	}
	validateDatabaseURIDerivedFields(c, db)
}

// checkDatabaseDerived rejects "" on a field CaSD fills from the URI, which
// conflicts with an explicit "".
func checkDatabaseDerived(c tfvalidate.Config, p path.Path, derived string) {
	if derived == "" || !tfvalidate.IsEmpty(c.String(p)) {
		return
	}
	c.Error(p, "Database field derived from URI",
		fmt.Sprintf("%s must not be empty, it is derived from spec.uri as %q. Set it to %q or leave it unset", p, derived, derived))
}

// checkDatabaseOverwrittenString rejects a value on a field CaSD always
// overwrites from the URI, which conflicts with any other value.
func checkDatabaseOverwrittenString(c tfvalidate.Config, p path.Path, derived string) {
	if v := c.String(p); tfvalidate.IsSet(v) && v.ValueString() != derived {
		c.Error(p, "Database field overwritten from URI",
			fmt.Sprintf("%s is always derived from spec.uri as %q. Set it to %q or leave it unset", p, derived, derived))
	}
}

// checkDatabaseOverwrittenBool is checkDatabaseOverwrittenString for bools.
func checkDatabaseOverwrittenBool(c tfvalidate.Config, p path.Path, derived bool) {
	if v := c.Bool(p); tfvalidate.IsSet(v) && v.ValueBool() != derived {
		c.Error(p, "Database field overwritten from URI",
			fmt.Sprintf("%s is always derived from spec.uri as %t. Set it to %t or leave it unset", p, derived, derived))
	}
}

// databaseSpecConfig holds the config values that decide the database type.
// Null values are read as zero values, like on create.
type databaseSpecConfig struct {
	protocol string
	uri      string

	atlasName string

	awsEmpty                     bool
	redshiftClusterID            string
	redshiftServerlessWorkgroup  string
	redshiftServerlessEndpoint   string
	elastiCacheReplicationGroup  string
	elastiCacheServerlessCache   string
	memoryDBClusterName          string
	rdsProxyName                 string
	rdsProxyCustomEndpointName   string
	docDBClusterID               string
	docDBInstanceID              string
	awsRegion                    string
	rdsInstanceID                string
	rdsResourceID                string
	rdsClusterID                 string
	gcpEmpty                     bool
	alloyDBEmpty                 bool
	alloyDBEndpointOverride      string
	alloyDBEndpointOverrideKnown bool
}

// readDatabaseSpecConfig reads the values used to compute the database type.
// It returns false if any of them is unknown.
func readDatabaseSpecConfig(c tfvalidate.Config, protocol, uri string) (databaseSpecConfig, bool) {
	spec := path.Root("spec")
	aws := spec.AtName("aws")
	gcp := spec.AtName("gcp")
	db := databaseSpecConfig{protocol: protocol, uri: uri}
	ok := true

	str := func(p path.Path) string {
		v := c.String(p)
		if v.IsUnknown() {
			ok = false
		}
		return v.ValueString()
	}
	empty := func(p path.Path) bool {
		zero, known := isZeroAttr(c.Object(p))
		if !known {
			ok = false
		}
		return zero
	}

	db.atlasName = str(spec.AtName("mongo_atlas").AtName("name"))
	db.awsEmpty = empty(aws)
	db.redshiftClusterID = str(aws.AtName("redshift").AtName("cluster_id"))
	db.redshiftServerlessWorkgroup = str(aws.AtName("redshift_serverless").AtName("workgroup_name"))
	db.redshiftServerlessEndpoint = str(aws.AtName("redshift_serverless").AtName("endpoint_name"))
	db.elastiCacheReplicationGroup = str(aws.AtName("elasticache").AtName("replication_group_id"))
	db.elastiCacheServerlessCache = str(aws.AtName("elasticache_serverless").AtName("cache_name"))
	db.memoryDBClusterName = str(aws.AtName("memorydb").AtName("cluster_name"))
	db.rdsProxyName = str(aws.AtName("rdsproxy").AtName("name"))
	db.rdsProxyCustomEndpointName = str(aws.AtName("rdsproxy").AtName("custom_endpoint_name"))
	db.docDBClusterID = str(aws.AtName("docdb").AtName("cluster_id"))
	db.docDBInstanceID = str(aws.AtName("docdb").AtName("instance_id"))
	db.awsRegion = str(aws.AtName("region"))
	db.rdsInstanceID = str(aws.AtName("rds").AtName("instance_id"))
	db.rdsResourceID = str(aws.AtName("rds").AtName("resource_id"))
	db.rdsClusterID = str(aws.AtName("rds").AtName("cluster_id"))
	db.gcpEmpty = empty(gcp)
	db.alloyDBEmpty = empty(gcp.AtName("alloydb"))

	override := c.String(gcp.AtName("alloydb").AtName("endpoint_override"))
	db.alloyDBEndpointOverride = override.ValueString()
	db.alloyDBEndpointOverrideKnown = !override.IsUnknown()

	return db, ok
}

// awsType mirrors DatabaseV3.getAWSType.
// See: api/types/database.go:641
func (db databaseSpecConfig) awsType() (string, bool) {
	switch db.protocol {
	case apitypes.DatabaseTypeCassandra:
		if !db.awsEmpty {
			return apitypes.DatabaseTypeAWSKeyspaces, true
		}
	case apitypes.DatabaseTypeDynamoDB:
		return apitypes.DatabaseTypeDynamoDB, true
	case apitypes.DatabaseTypeOpenSearch:
		return apitypes.DatabaseTypeOpenSearch, true
	case apitypes.DatabaseProtocolOracle:
		if !db.awsEmpty {
			return apitypes.DatabaseTypeRDSOracle, true
		}
	}
	switch {
	case db.redshiftClusterID != "":
		return apitypes.DatabaseTypeRedshift, true
	case db.redshiftServerlessWorkgroup != "" || db.redshiftServerlessEndpoint != "":
		return apitypes.DatabaseTypeRedshiftServerless, true
	case db.elastiCacheReplicationGroup != "":
		return apitypes.DatabaseTypeElastiCache, true
	case db.elastiCacheServerlessCache != "":
		return apitypes.DatabaseTypeElastiCacheServerless, true
	case db.memoryDBClusterName != "":
		return apitypes.DatabaseTypeMemoryDB, true
	case db.rdsProxyName != "" || db.rdsProxyCustomEndpointName != "":
		return apitypes.DatabaseTypeRDSProxy, true
	case db.docDBClusterID != "" || db.docDBInstanceID != "":
		return apitypes.DatabaseTypeDocumentDB, true
	case db.awsRegion != "" || db.rdsInstanceID != "" || db.rdsResourceID != "" || db.rdsClusterID != "":
		return apitypes.DatabaseTypeRDS, true
	}
	return "", false
}

// gcpType mirrors DatabaseV3.getGCPType.
// See: api/types/database.go:615
func (db databaseSpecConfig) gcpType() (string, bool) {
	switch {
	case db.protocol == apitypes.DatabaseTypeSpanner:
		return apitypes.DatabaseTypeSpanner, true
	case gcputils.IsAlloyDBConnectionURI(db.uri):
		return apitypes.DatabaseTypeAlloyDB, true
	case db.gcpEmpty:
		return "", false
	case !db.alloyDBEmpty:
		return apitypes.DatabaseTypeAlloyDB, true
	}
	return apitypes.DatabaseTypeCloudSQL, true
}

// dbType mirrors DatabaseV3.GetType for the types that matter to CaSD.
// Azure and self-hosted databases both return "".
// See: api/types/database.go:685
func (db databaseSpecConfig) dbType() string {
	if db.atlasName != "" {
		return apitypes.DatabaseTypeMongoAtlas
	}
	if t, ok := db.awsType(); ok {
		return t
	}
	if t, ok := db.gcpType(); ok {
		return t
	}
	return ""
}

// validateDatabaseURIDerivedFields mirrors the URI switch in CaSD. Parse
// errors are ignored: CaSD either rejects the config or leaves the fields
// untouched.
// CaSD: api/types/database.go:804
func validateDatabaseURIDerivedFields(c tfvalidate.Config, db databaseSpecConfig) {
	spec := path.Root("spec")
	aws := spec.AtName("aws")
	region := aws.AtName("region")
	azureName := spec.AtName("azure").AtName("name")
	uri := db.uri
	dbType := db.dbType()

	switch {
	case gcputils.IsSpannerEndpoint(uri) || dbType == apitypes.DatabaseTypeSpanner:
	case dbType == apitypes.DatabaseTypeAlloyDB:
		// spec.gcp.alloydb.endpoint_type: CaSD replaces "" with "private"
		// when no endpoint override is set, which conflicts with an explicit "".
		p := spec.AtName("gcp").AtName("alloydb").AtName("endpoint_type")
		if tfvalidate.IsEmpty(c.String(p)) && db.alloyDBEndpointOverrideKnown && db.alloyDBEndpointOverride == "" {
			c.Error(p, "Empty AlloyDB endpoint_type",
				fmt.Sprintf("spec.gcp.alloydb.endpoint_type must not be empty when spec.gcp.alloydb.endpoint_override is empty, it is defaulted to %q. Set it or leave it unset",
					gcputils.AlloyDBEndpointTypePrivate))
		}
	case dbType == apitypes.DatabaseTypeDynamoDB:
		if info, err := awsutils.ParseDynamoDBEndpoint(uri); err == nil {
			checkDatabaseDerived(c, region, info.Region)
		}
	case dbType == apitypes.DatabaseTypeOpenSearch:
		if info, err := awsutils.ParseOpensearchEndpoint(uri); err == nil {
			checkDatabaseDerived(c, region, info.Region)
		}
	case awsutils.IsRDSEndpoint(uri):
		details, err := awsutils.ParseRDSEndpoint(uri)
		if err != nil {
			return
		}
		checkDatabaseDerived(c, aws.AtName("rds").AtName("instance_id"), details.InstanceID)
		checkDatabaseDerived(c, aws.AtName("rds").AtName("cluster_id"), details.ClusterID)
		checkDatabaseDerived(c, aws.AtName("rdsproxy").AtName("name"), details.ProxyName)
		checkDatabaseDerived(c, aws.AtName("rdsproxy").AtName("custom_endpoint_name"), details.ProxyCustomEndpointName)
		checkDatabaseDerived(c, region, details.Region)
	case awsutils.IsRedshiftEndpoint(uri):
		clusterID, r, err := awsutils.ParseRedshiftEndpoint(uri)
		if err != nil {
			return
		}
		checkDatabaseDerived(c, aws.AtName("redshift").AtName("cluster_id"), clusterID)
		checkDatabaseDerived(c, region, r)
	case awsutils.IsRedshiftServerlessEndpoint(uri):
		details, err := awsutils.ParseRedshiftServerlessEndpoint(uri)
		if err != nil {
			return
		}
		checkDatabaseDerived(c, aws.AtName("redshift_serverless").AtName("workgroup_name"), details.WorkgroupName)
		checkDatabaseDerived(c, aws.AtName("redshift_serverless").AtName("endpoint_name"), details.EndpointName)
		checkDatabaseDerived(c, aws.AtName("account_id"), details.AccountID)
		checkDatabaseDerived(c, region, details.Region)
	case awsutils.IsElastiCacheEndpoint(uri):
		info, err := awsutils.ParseElastiCacheEndpoint(uri)
		if err != nil {
			return
		}
		p := aws.AtName("elasticache")
		checkDatabaseDerived(c, p.AtName("replication_group_id"), info.ID)
		checkDatabaseDerived(c, region, info.Region)
		checkDatabaseOverwrittenBool(c, p.AtName("transit_encryption_enabled"), info.TransitEncryptionEnabled)
		checkDatabaseOverwrittenString(c, p.AtName("endpoint_type"), info.EndpointType)
	case awsutils.IsElastiCacheServerlessEndpoint(uri):
		info, err := awsutils.ParseElastiCacheServerlessEndpoint(uri)
		if err != nil {
			return
		}
		checkDatabaseDerived(c, aws.AtName("elasticache_serverless").AtName("cache_name"), info.ID)
		checkDatabaseDerived(c, region, info.Region)
	case awsutils.IsMemoryDBEndpoint(uri):
		info, err := awsutils.ParseMemoryDBEndpoint(uri)
		if err != nil {
			return
		}
		p := aws.AtName("memorydb")
		checkDatabaseDerived(c, p.AtName("cluster_name"), info.ID)
		checkDatabaseDerived(c, region, info.Region)
		checkDatabaseOverwrittenBool(c, p.AtName("tls_enabled"), info.TransitEncryptionEnabled)
		checkDatabaseOverwrittenString(c, p.AtName("endpoint_type"), info.EndpointType)
	case awsutils.IsDocumentDBEndpoint(uri):
		info, err := awsutils.ParseDocumentDBEndpoint(uri)
		if err != nil {
			return
		}
		p := aws.AtName("docdb")
		checkDatabaseDerived(c, p.AtName("cluster_id"), info.ClusterID)
		checkDatabaseDerived(c, p.AtName("instance_id"), info.InstanceID)
		checkDatabaseDerived(c, region, info.Region)
		checkDatabaseOverwrittenString(c, p.AtName("endpoint_type"), info.EndpointType)
	case azureutils.IsDatabaseEndpoint(uri):
		if name, err := azureutils.ParseDatabaseEndpoint(uri); err == nil {
			checkDatabaseDerived(c, azureName, name)
		}
	case awsutils.IsKeyspacesEndpoint(uri):
		if dbType != apitypes.DatabaseTypeAWSKeyspaces {
			return
		}
		if r, err := awsutils.CassandraEndpointRegion(uri); err == nil {
			checkDatabaseDerived(c, region, r)
		}
	case azureutils.IsCacheForRedisEndpoint(uri):
		if name, err := azureutils.ParseCacheForRedisEndpoint(uri); err == nil {
			checkDatabaseDerived(c, azureName, name)
		}
	case azureutils.IsMSSQLServerEndpoint(uri):
		if name, err := azureutils.ParseMSSQLEndpoint(uri); err == nil {
			checkDatabaseDerived(c, azureName, name)
		}
	case atlasutils.IsAtlasEndpoint(uri):
		if name, err := atlasutils.ParseAtlasEndpoint(uri); err == nil {
			checkDatabaseOverwrittenString(c, spec.AtName("mongo_atlas").AtName("name"), name)
		}
	}
}

// isZeroAttr reports whether a value is null or only holds zero values, like
// the generated IsEmpty helpers. known is false when the answer depends on
// an unknown value.
func isZeroAttr(v attr.Value) (zero bool, known bool) {
	if v == nil || v.IsNull() {
		return true, true
	}
	if v.IsUnknown() {
		return false, false
	}
	switch v := v.(type) {
	case types.String:
		return v.ValueString() == "", true
	case types.Bool:
		return !v.ValueBool(), true
	case types.Int64:
		return v.ValueInt64() == 0, true
	case types.List:
		return len(v.Elements()) == 0, true
	case types.Map:
		return len(v.Elements()) == 0, true
	case types.Object:
		zero, known = true, true
		for _, a := range v.Attributes() {
			z, k := isZeroAttr(a)
			if k && !z {
				return false, true
			}
			zero = zero && z
			known = known && k
		}
		if !known {
			return false, false
		}
		return zero, true
	}
	return false, true
}

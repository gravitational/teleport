/*
 * Teleport
 * Copyright (C) 2023  Gravitational, Inc.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package services

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/gravitational/trace"

	"github.com/gravitational/teleport"
	"github.com/gravitational/teleport/api/constants"
	apidefaults "github.com/gravitational/teleport/api/defaults"
	headerv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/header/v1"
	healthcheckconfigv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/healthcheckconfig/v1"
	labelv1 "github.com/gravitational/teleport/api/gen/proto/go/teleport/label/v1"
	"github.com/gravitational/teleport/api/types"
	apiutils "github.com/gravitational/teleport/api/utils"
	"github.com/gravitational/teleport/lib/modules"
	"github.com/gravitational/teleport/lib/scopes/access"
	"github.com/gravitational/teleport/lib/utils/set"
)

// NewSystemAutomaticAccessApproverRole creates a new Role that is allowed to
// approve any Access Request. This is restricted to Teleport Enterprise, and
// returns nil in non-Enterproise builds.
func NewSystemAutomaticAccessApproverRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.SystemAutomaticAccessApprovalRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Approves any access request",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.SystemResource,
				types.TeleportResourceRevision:     "1",
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				ReviewRequests: &types.AccessReviewConditions{
					Roles: []string{"*"},
				},
			},
		},
	}
	role.CheckAndSetDefaults()
	return role
}

// NewSystemAutomaticAccessBotUser returns a new User that has (via the
// the `PresetAutomaticAccessApprovalRoleName` role) the right to automatically
// approve any access requests.
//
// This user must not:
//   - Be allowed to log into the cluster
//   - Show up in user lists in WebUI
//
// TODO(tcsc): Implement/enforce above restrictions on this user
func NewSystemAutomaticAccessBotUser(buildType string) types.User {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	user := &types.UserV2{
		Kind:    types.KindUser,
		Version: types.V2,
		Metadata: types.Metadata{
			Name:        teleport.SystemAccessApproverUserName,
			Namespace:   apidefaults.Namespace,
			Description: "Used internally by Teleport to automatically approve access requests",
			Labels: map[string]string{
				types.TeleportInternalResourceType: string(types.SystemResource),
				types.TeleportResourceRevision:     "1",
			},
		},
		Spec: types.UserSpecV2{
			Roles: []string{teleport.SystemAutomaticAccessApprovalRoleName},
		},
	}
	user.CheckAndSetDefaults()
	return user
}

// NewPresetEditorRole returns a new pre-defined role for cluster
// editors who can edit cluster configuration resources.
func NewPresetEditorRole() types.Role {
	// IMPORTANT: Before adding new defaults, please make sure that the
	// underlying field is supported by the standard role editor UI. This role
	// should be editable with a rich UI, without requiring the user to dive into
	// YAML.
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetEditorRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Edit cluster configuration",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			// IMPORTANT: Before adding new defaults, please make sure that the
			// underlying field is supported by the standard role editor UI. This role
			// should be editable with a rich UI, without requiring the user to dive into
			// YAML.
			Options: types.RoleOptions{
				CertificateFormat: constants.CertificateFormatStandard,
				MaxSessionTTL:     types.NewDuration(apidefaults.MaxCertDuration),
				SSHPortForwarding: &types.SSHPortForwarding{
					Remote: &types.SSHRemotePortForwarding{
						Enabled: types.NewBoolOption(true),
					},
					Local: &types.SSHLocalPortForwarding{
						Enabled: types.NewBoolOption(true),
					},
				},
				ForwardAgent: types.NewBool(true),
				BPF:          apidefaults.EnhancedEvents(),
				RecordSession: &types.RecordSession{
					Desktop: types.NewBoolOption(false),
				},
			},
			// IMPORTANT: Before adding new defaults, please make sure that the
			// underlying field is supported by the standard role editor UI. This role
			// should be editable with a rich UI, without requiring the user to dive into
			// YAML.
			Allow: types.RoleConditions{
				Namespaces: []string{apidefaults.Namespace},
				Rules: []types.Rule{
					types.NewRule(types.KindUser, RW()),
					types.NewRule(types.KindRole, RW()),
					types.NewRule(types.KindBot, RW()),
					types.NewRule(types.KindCrownJewel, RW()),
					types.NewRule(types.KindDatabaseObjectImportRule, RW()),
					types.NewRule(types.KindOIDC, RW()),
					types.NewRule(types.KindSAML, RW()),
					types.NewRule(types.KindGithub, RW()),
					types.NewRule(types.KindOIDCRequest, RW()),
					types.NewRule(types.KindSAMLRequest, RW()),
					types.NewRule(types.KindGithubRequest, RW()),
					types.NewRule(types.KindClusterAuditConfig, RW()),
					types.NewRule(types.KindClusterAuthPreference, RW()),
					types.NewRule(types.KindAuthConnector, RW()),
					types.NewRule(types.KindClusterName, RW()),
					types.NewRule(types.KindClusterNetworkingConfig, RW()),
					types.NewRule(types.KindSessionRecordingConfig, RW()),
					types.NewRule(types.KindExternalAuditStorage, RW()),
					types.NewRule(types.KindUIConfig, RW()),
					types.NewRule(types.KindTrustedCluster, RW()),
					types.NewRule(types.KindRemoteCluster, RW()),
					types.NewRule(types.KindToken, RW()),
					types.NewRule(types.KindConnectionDiagnostic, RW()),
					types.NewRule(types.KindDatabase, RW()),
					types.NewRule(types.KindDatabaseCertificate, RW()),
					types.NewRule(types.KindInstaller, RW()),
					types.NewRule(types.KindDevice, append(RW(), types.VerbCreateEnrollToken, types.VerbEnroll)),
					types.NewRule(types.KindMobileDevice, []string{types.VerbCreateEnrollToken}),
					types.NewRule(types.KindDatabaseService, RO()),
					types.NewRule(types.KindInstance, RO()),
					types.NewRule(types.KindLoginRule, RW()),
					types.NewRule(types.KindSAMLIdPServiceProvider, RW()),
					types.NewRule(types.KindUserGroup, RW()),
					types.NewRule(types.KindPlugin, RW()),
					types.NewRule(types.KindOktaImportRule, RW()),
					types.NewRule(types.KindOktaAssignment, RW()),
					types.NewRule(types.KindLock, RW()),
					types.NewRule(types.KindIntegration, append(RW(), types.VerbUse)),
					types.NewRule(types.KindBilling, RW()),
					types.NewRule(types.KindClusterAlert, RW()),
					types.NewRule(types.KindAccessList, RW()),
					types.NewRule(types.KindNode, RW()),
					types.NewRule(types.KindDiscoveryConfig, RW()),
					types.NewRule(types.KindSecurityReport, append(RW(), types.VerbUse)),
					types.NewRule(types.KindAuditQuery, append(RW(), types.VerbUse)),
					types.NewRule(types.KindAccessGraph, RW()),
					types.NewRule(types.KindServerInfo, RW()),
					types.NewRule(types.KindAccessMonitoringRule, RW()),
					types.NewRule(types.KindAppServer, RW()),
					types.NewRule(types.KindVnetConfig, RW()),
					types.NewRule(types.KindBotInstance, RW()),
					types.NewRule(types.KindAccessGraphSettings, RW()),
					types.NewRule(types.KindSPIFFEFederation, RW()),
					types.NewRule(types.KindNotification, RW()),
					types.NewRule(types.KindStaticHostUser, RW()),
					types.NewRule(types.KindUserTask, RW()),
					types.NewRule(types.KindIdentityCenter, RW()),
					types.NewRule(types.KindContact, RW()),
					types.NewRule(types.KindWorkloadIdentity, RW()),
					types.NewRule(types.KindAutoUpdateVersion, RW()),
					types.NewRule(types.KindAutoUpdateConfig, RW()),
					types.NewRule(types.KindAutoUpdateAgentRollout, RO()),
					types.NewRule(types.KindAutoUpdateAgentReport, RO()),
					types.NewRule(types.KindAutoUpdateBotInstanceReport, RO()),
					types.NewRule(types.KindGitServer, RW()),
					types.NewRule(types.KindWorkloadIdentityX509Revocation, RW()),
					types.NewRule(types.KindHealthCheckConfig, RW()),
					types.NewRule(types.KindSigstorePolicy, RW()),
					types.NewRule(types.KindWorkloadIdentityX509IssuerOverride, RW()),
					types.NewRule(types.KindWorkloadIdentityX509IssuerOverrideCSR, RW()),
					types.NewRule(types.KindInferenceModel, RW()),
					types.NewRule(types.KindInferenceSecret, RW()),
					types.NewRule(types.KindMCPOAuthClientSecret, RW()),
					types.NewRule(types.KindInferencePolicy, RW()),
					types.NewRule(types.KindClassifier, RW()),
					types.NewRule(types.KindRetrievalModel, RW()),
					types.NewRule(types.KindClientIPRestriction, RW()),
					types.NewRule(access.KindScopedRole, RW()),
					types.NewRule(access.KindScopedRoleAssignment, RW()),
					types.NewRule(types.KindScopedToken, RW()),
					types.NewRule(types.KindWorkloadCluster, RW()),
					types.NewRule(types.KindRecordingEncryption, RW()),
					types.NewRule(types.KindBeamsConfig, RW()),
				},
			},
		},
	}
	return role
}

// NewPresetAccessRole creates a role for users who are allowed to initiate
// interactive sessions.
func NewPresetAccessRole() types.Role {
	// IMPORTANT: Before adding new defaults, please make sure that the
	// underlying field is supported by the standard role editor UI. This role
	// should be editable with a rich UI, without requiring the user to dive into
	// YAML.
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetAccessRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Access cluster resources",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			// IMPORTANT: Before adding new defaults, please make sure that the
			// underlying field is supported by the standard role editor UI. This role
			// should be editable with a rich UI, without requiring the user to dive into
			// YAML.
			Options: types.RoleOptions{
				CertificateFormat: constants.CertificateFormatStandard,
				MaxSessionTTL:     types.NewDuration(apidefaults.MaxCertDuration),
				SSHPortForwarding: &types.SSHPortForwarding{
					Remote: &types.SSHRemotePortForwarding{
						Enabled: types.NewBoolOption(true),
					},
					Local: &types.SSHLocalPortForwarding{
						Enabled: types.NewBoolOption(true),
					},
				},
				ForwardAgent:  types.NewBool(true),
				BPF:           apidefaults.EnhancedEvents(),
				RecordSession: &types.RecordSession{Desktop: types.NewBoolOption(true)},
			},
			// IMPORTANT: Before adding new defaults, please make sure that the
			// underlying field is supported by the standard role editor UI. This role
			// should be editable with a rich UI, without requiring the user to dive into
			// YAML.
			Allow: types.RoleConditions{
				Namespaces:            []string{apidefaults.Namespace},
				NodeLabels:            types.Labels{types.Wildcard: []string{types.Wildcard}},
				AppLabels:             types.Labels{types.Wildcard: []string{types.Wildcard}},
				KubernetesLabels:      types.Labels{types.Wildcard: []string{types.Wildcard}},
				WindowsDesktopLabels:  types.Labels{types.Wildcard: []string{types.Wildcard}},
				LinuxDesktopLabels:    types.Labels{types.Wildcard: []string{types.Wildcard}},
				DatabaseLabels:        types.Labels{types.Wildcard: []string{types.Wildcard}},
				DatabaseServiceLabels: types.Labels{types.Wildcard: []string{types.Wildcard}},
				DatabaseNames:         []string{teleport.TraitInternalDBNamesVariable},
				DatabaseUsers:         []string{teleport.TraitInternalDBUsersVariable},
				DatabaseRoles:         []string{teleport.TraitInternalDBRolesVariable},
				KubernetesResources: []types.KubernetesResource{
					{
						Kind:      types.Wildcard,
						Namespace: types.Wildcard,
						Name:      types.Wildcard,
						Verbs:     []string{types.Wildcard},
						APIGroup:  "",
					},
				},
				GitHubPermissions: []types.GitHubPermission{{
					Organizations: []string{teleport.TraitInternalGitHubOrgs},
				}},
				Rules: []types.Rule{
					types.NewRule(types.KindEvent, RO()),
					{
						Resources: []string{types.KindSession},
						Verbs:     []string{types.VerbRead, types.VerbList},
						Where:     "contains(session.participants, user.metadata.name)",
					},
					types.NewRule(types.KindInstance, RO()),
					types.NewRule(types.KindClusterMaintenanceConfig, RO()),
				},
				MCP: &types.MCPPermissions{
					Tools: []string{teleport.TraitInternalMCPTools},
				},
			},
		},
	}
	// IMPORTANT: Before adding new defaults, please make sure that the
	// underlying field is supported by the standard role editor UI. This role
	// should be editable with a rich UI, without requiring the user to dive into
	// YAML.
	role.SetLogins(types.Allow, []string{teleport.TraitInternalLoginsVariable})
	role.SetWindowsLogins(types.Allow, []string{teleport.TraitInternalWindowsLoginsVariable})
	role.SetLinuxDesktopLogins(types.Allow, []string{teleport.TraitInternalLinuxDesktopLoginsVariable})
	role.SetKubeUsers(types.Allow, []string{teleport.TraitInternalKubeUsersVariable})
	role.SetKubeGroups(types.Allow, []string{teleport.TraitInternalKubeGroupsVariable})
	role.SetAWSRoleARNs(types.Allow, []string{teleport.TraitInternalAWSRoleARNs})
	role.SetAzureIdentities(types.Allow, []string{teleport.TraitInternalAzureIdentities})
	role.SetGCPServiceAccounts(types.Allow, []string{teleport.TraitInternalGCPServiceAccounts})
	return role
}

// NewPresetAuditorRole returns a new pre-defined role for cluster
// auditor - someone who can review cluster events and replay sessions,
// but can't initiate interactive sessions or modify configuration.
func NewPresetAuditorRole() types.Role {
	// IMPORTANT: Before adding new defaults, please make sure that the
	// underlying field is supported by the standard role editor UI. This role
	// should be editable with a rich UI, without requiring the user to dive into
	// YAML.
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetAuditorRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Review cluster events and replay sessions",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Options: types.RoleOptions{
				CertificateFormat: constants.CertificateFormatStandard,
				MaxSessionTTL:     types.NewDuration(apidefaults.MaxCertDuration),
				RecordSession: &types.RecordSession{
					Desktop: types.NewBoolOption(false),
				},
			},
			Allow: types.RoleConditions{
				Namespaces: []string{apidefaults.Namespace},
				Rules: []types.Rule{
					types.NewRule(types.KindSession, RO()),
					types.NewRule(types.KindEvent, RO()),
					types.NewRule(types.KindSessionTracker, RO()),
					types.NewRule(types.KindClusterAlert, RO()),
					types.NewRule(types.KindInstance, RO()),
					types.NewRule(types.KindSecurityReport, append(RO(), types.VerbUse)),
					types.NewRule(types.KindAuditQuery, append(RO(), types.VerbUse)),
					types.NewRule(types.KindBotInstance, RO()),
					types.NewRule(types.KindNotification, RO()),
					types.NewRule(types.KindClassifier, RO()),
				},
			},
		},
	}
	return role
}

// NewPresetReviewerRole returns a new pre-defined role for reviewer. The
// reviewer will be able to review all access requests.
func NewPresetReviewerRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetReviewerRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Review access requests",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				ReviewRequests: defaultAllowAccessReviewConditions(true)[teleport.PresetReviewerRoleName],
			},
		},
	}
	return role
}

// NewPresetRequesterRole returns a new pre-defined role for requester. The
// requester will be able to request all resources.
func NewPresetRequesterRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetRequesterRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Request all resources",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Request: defaultAllowAccessRequestConditions(true)[teleport.PresetRequesterRoleName],
			},
		},
	}
	return role
}

// NewPresetGroupAccessRole returns a new pre-defined role for group access -
// a role used for requesting and reviewing user group access.
func NewPresetGroupAccessRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetGroupAccessRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Have access to all user groups",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Namespaces: []string{apidefaults.Namespace},
				GroupLabels: types.Labels{
					types.Wildcard: []string{types.Wildcard},
				},
				Rules: []types.Rule{
					types.NewRule(types.KindUserGroup, RO()),
				},
			},
		},
	}
	return role
}

// NewPresetDeviceAdminRole returns the preset "device-admin" role, or nil for
// non-Enterprise builds.
// The role is used to administer trusted devices.
func NewPresetDeviceAdminRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	return &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetDeviceAdminRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Administer trusted devices",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Rules: []types.Rule{
					types.NewRule(types.KindDevice, append(RW(), types.VerbCreateEnrollToken, types.VerbEnroll)),
					types.NewRule(types.KindMobileDevice, []string{types.VerbCreateEnrollToken}),
				},
			},
		},
	}
}

// NewPresetDeviceEnrollRole returns the preset "device-enroll" role, or nil for
// non-Enterprise builds.
// The role is used to grant device enrollment powers to users.
func NewPresetDeviceEnrollRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	return &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetDeviceEnrollRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Grant permission to enroll trusted devices",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Rules: []types.Rule{
					types.NewRule(types.KindDevice, []string{types.VerbEnroll}),
				},
			},
		},
	}
}

// NewPresetRequireTrustedDeviceRole returns the preset "require-trusted-device"
// role, or nil for non-Enterprise builds.
// The role is used as a basis for requiring trusted device access to
// resources.
func NewPresetRequireTrustedDeviceRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	return &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetRequireTrustedDeviceRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Require trusted device to access resources",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Options: types.RoleOptions{
				DeviceTrustMode: constants.DeviceTrustModeRequired,
			},
			Allow: types.RoleConditions{
				// All SSH nodes.
				Logins: []string{"{{internal.logins}}"},
				NodeLabels: types.Labels{
					types.Wildcard: []string{types.Wildcard},
				},

				// All k8s nodes.
				KubeGroups: []string{
					"{{internal.kubernetes_groups}}",
					// Common/example groups.
					"system:masters",
					"developers",
					"viewers",
				},
				KubernetesLabels: types.Labels{
					types.Wildcard: []string{types.Wildcard},
				},

				// All DB nodes.
				DatabaseLabels: types.Labels{
					types.Wildcard: []string{types.Wildcard},
				},
				DatabaseNames: []string{types.Wildcard},
				DatabaseUsers: []string{types.Wildcard},
			},
		},
	}
}

// NewPresetWildcardWorkloadIdentityIssuerRole returns a new pre-defined role
// for issuing workload identities.
func NewPresetWildcardWorkloadIdentityIssuerRole() types.Role {
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetWildcardWorkloadIdentityIssuerRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Issue workload identities",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				WorkloadIdentityLabels: types.Labels{
					types.Wildcard: []string{types.Wildcard},
				},
				Rules: []types.Rule{
					types.NewRule(types.KindWorkloadIdentity, RO()),
				},
			},
		},
	}
	return role
}

// NewPresetAccessPluginRole returns a new pre-defined role for self-hosted
// access request plugins.
func NewPresetAccessPluginRole() types.Role {
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetAccessPluginRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Default access plugin role",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Rules: []types.Rule{
					types.NewRule(types.KindAccessRequest, RO()),
					types.NewRule(types.KindAccessPluginData, RW()),
					types.NewRule(types.KindAccessMonitoringRule, RO()),
					types.NewRule(types.KindAccessList, RO()),
					types.NewRule(types.KindRole, RO()),
					types.NewRule(types.KindUser, RO()),
					types.NewRule(types.KindUserLoginState, RO()),
				},
				ReviewRequests: &types.AccessReviewConditions{
					PreviewAsRoles: []string{
						teleport.PresetListAccessRequestResourcesRoleName,
					},
				},
			},
		},
	}
	return role
}

// NewPresetAccessPluginWithReviewRole returns a new pre-defined role for self-hosted
// access request plugins that permits review.
func NewPresetAccessPluginWithReviewRole() types.Role {
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V8,
		Metadata: types.Metadata{
			Name:        teleport.PresetAccessPluginWithReviewRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Default access plugin with review role",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Rules: []types.Rule{
					types.NewRule(types.KindAccessRequest, RO()),
					types.NewRule(types.KindAccessPluginData, RW()),
					types.NewRule(types.KindAccessMonitoringRule, RO()),
					types.NewRule(types.KindAccessList, RO()),
					types.NewRule(types.KindRole, RO()),
					types.NewRule(types.KindUser, RO()),
					types.NewRule(types.KindUserLoginState, RO()),
				},
				ReviewRequests: &types.AccessReviewConditions{
					PreviewAsRoles: []string{
						teleport.PresetListAccessRequestResourcesRoleName,
					},
					SubmitForUsers: []string{"*"},
				},
			},
		},
	}
	return role
}

// NewPresetListAccessRequestResourcesRole returns a new pre-defined role that
// allows reading access request resources.
func NewPresetListAccessRequestResourcesRole() types.Role {
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetListAccessRequestResourcesRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Default list access request resources role",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Rules: []types.Rule{
					types.NewRule(types.KindNode, RO()),
					types.NewRule(types.KindApp, RO()),
					types.NewRule(types.KindDatabase, RO()),
					types.NewRule(types.KindKubernetesCluster, RO()),
				},
				// To enable all access plugin features, the role requires read
				// access to all of the following resources.
				AppLabels:        types.Labels{types.Wildcard: []string{types.Wildcard}},
				DatabaseLabels:   types.Labels{types.Wildcard: []string{types.Wildcard}},
				GroupLabels:      types.Labels{types.Wildcard: []string{types.Wildcard}},
				KubernetesLabels: types.Labels{types.Wildcard: []string{types.Wildcard}},
				NodeLabels:       types.Labels{types.Wildcard: []string{types.Wildcard}},
			},
		},
	}
	return role
}

// SystemOktaAccessRoleName is the name of the system role that allows
// access to Okta resources. This will be used by the Okta requester role to
// search for Okta resources.
func NewSystemOktaAccessRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.SystemOktaAccessRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Request Okta resources",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.SystemResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				AppLabels: types.Labels{
					types.OriginLabel: []string{types.OriginOkta},
				},
				GroupLabels: types.Labels{
					types.OriginLabel: []string{types.OriginOkta},
				},
				Rules: []types.Rule{
					types.NewRule(types.KindUserGroup, RO()),
				},
			},
		},
	}
	return role
}

// NewSystemOktaRequesterRole is a system role that allows
// for requesting access to Okta resources. This differs from the requester role
// in that it allows for requesting longer lived access.
func NewSystemOktaRequesterRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.SystemOktaRequesterRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Request Okta resources",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.SystemResource,
				types.OriginLabel:                  types.OriginOkta,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Request: defaultAllowAccessRequestConditions(true)[teleport.SystemOktaRequesterRoleName],
			},
		},
	}
	return role
}

// NewSystemIdentityCenterAccessRole creates a role that allows access to AWS
// IdentityCenter resources via Access Requests
func NewSystemIdentityCenterAccessRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	return &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.SystemIdentityCenterAccessRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Access AWS IAM Identity Center resources",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.SystemResource,
				// OriginLabel should not be set to AWS Identity center because:
				// - identity center is not the one owning this role, this role
				//   is part of the Teleport system requirements
				// - setting the label to a value not support in older agents
				//   (v16) will cause them to crash.
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				AccountAssignments: defaultAllowAccountAssignments(true)[teleport.SystemIdentityCenterAccessRoleName],
			},
		},
	}
}

// NewPresetTerraformProviderRole returns a new pre-defined role for the Teleport Terraform provider.
// This role can edit any Terraform-supported resource.
func NewPresetTerraformProviderRole() types.Role {
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V7,
		Metadata: types.Metadata{
			Name:        teleport.PresetTerraformProviderRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Default Terraform provider role",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				// In Teleport, you can only see what you have access to. To be able to reconcile
				// Apps, Databases, Dynamic Windows Desktops, and Nodes, Terraform must be able to
				// access them all.
				// For Databases and Nodes, Terraform cannot actually access them because it has no
				// Login/user set.
				AppLabels:            map[string]apiutils.Strings{types.Wildcard: []string{types.Wildcard}},
				DatabaseLabels:       map[string]apiutils.Strings{types.Wildcard: []string{types.Wildcard}},
				KubernetesLabels:     map[string]apiutils.Strings{types.Wildcard: []string{types.Wildcard}},
				NodeLabels:           map[string]apiutils.Strings{types.Wildcard: []string{types.Wildcard}},
				WindowsDesktopLabels: map[string]apiutils.Strings{types.Wildcard: []string{types.Wildcard}},
				// Every resource currently supported by the Terraform provider.
				Rules: []types.Rule{
					// You must add new resources as separate rules for the
					// default rule addition logic to work properly.
					types.NewRule(types.KindAccessList, RW()),
					types.NewRule(types.KindApp, RW()),
					types.NewRule(types.KindClusterAuthPreference, RW()),
					types.NewRule(types.KindClusterMaintenanceConfig, RW()),
					types.NewRule(types.KindClusterNetworkingConfig, RW()),
					types.NewRule(types.KindDatabase, RW()),
					types.NewRule(types.KindDevice, RW()),
					types.NewRule(types.KindDiscoveryConfig, RW()),
					types.NewRule(types.KindGithub, RW()),
					types.NewRule(types.KindKubernetesCluster, RW()),
					types.NewRule(types.KindLock, RW()),
					types.NewRule(types.KindLoginRule, RW()),
					types.NewRule(types.KindNode, RW()),
					types.NewRule(types.KindOIDC, RW()),
					types.NewRule(types.KindOktaImportRule, RW()),
					types.NewRule(types.KindRole, RW()),
					types.NewRule(types.KindSAML, RW()),
					types.NewRule(types.KindSessionRecordingConfig, RW()),
					types.NewRule(types.KindToken, RW()),
					types.NewRule(types.KindTrustedCluster, RW()),
					types.NewRule(types.KindUIConfig, RW()),
					types.NewRule(types.KindUser, RW()),
					types.NewRule(types.KindBot, RW()),
					types.NewRule(types.KindInstaller, RW()),
					types.NewRule(types.KindAccessMonitoringRule, RW()),
					types.NewRule(types.KindDynamicWindowsDesktop, RW()),
					types.NewRule(types.KindStaticHostUser, RW()),
					types.NewRule(types.KindWorkloadIdentity, RW()),
					types.NewRule(types.KindGitServer, RW()),
					types.NewRule(types.KindAutoUpdateConfig, RW()),
					types.NewRule(types.KindAutoUpdateVersion, RW()),
					types.NewRule(types.KindHealthCheckConfig, RW()),
					types.NewRule(types.KindVnetConfig, RW()),
					types.NewRule(types.KindIntegration, RW()),
					types.NewRule(types.KindInferenceModel, RW()),
					types.NewRule(types.KindInferenceSecret, RW()),
					types.NewRule(types.KindInferencePolicy, RW()),
					types.NewRule(types.KindClassifier, RW()),
					types.NewRule(types.KindRetrievalModel, RW()),
					types.NewRule(types.KindSAMLIdPServiceProvider, RW()),
					types.NewRule(types.KindScopedToken, RW()),
					types.NewRule(access.KindScopedRole, RW()),
					types.NewRule(access.KindScopedRoleAssignment, RW()),
					types.NewRule(types.KindDatabaseObjectImportRule, RW()),
					types.NewRule(types.KindBeamsConfig, RW()),
					types.NewRule(types.KindCertAuthorityOverride, RW()),
					types.NewRule(types.KindCrownJewel, RW()),
				},
			},
		},
	}
	return role
}

// NewPresetMCPUserRole returns a new pre-defined role for accessing MCP
// servers.
func NewPresetMCPUserRole() types.Role {
	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V8,
		Metadata: types.Metadata{
			Name:        teleport.PresetMCPUserRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Access to MCP servers",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				AppLabels: map[string]apiutils.Strings{
					types.AppSubKindLabel: []string{types.SubKindMCP},
				},
				MCP: &types.MCPPermissions{
					Tools: []string{types.Wildcard},
				},
			},
		},
	}
	return role
}

// NewPresetBeamUserRole returns a new pre-defined role for accessing your own
// beam resources.
func NewPresetBeamUserRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	allowLLMApps := fmt.Sprintf(`labels[%q] == %q`, types.BeamAppTypeLabel, types.SubKindLLM)

	allowOwned := beamOwnerLabelsExpression()
	allowInitiated := fmt.Sprintf(`labels[%q] == user.metadata.name`, types.PhaseBuildInitiatorLabel)

	// Phases keep their root user or bot owner when created inside a Beam.
	// This trait is derived from the authenticated delegation chain.
	allowOwnedPhases := fmt.Sprintf(
		`contains(user.spec.traits[%q], labels[%q])`,
		types.PhaseOwnerLabel, types.PhaseOwnerLabel,
	)

	or := func(conds ...string) string { return strings.Join(conds, " || ") }

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V8,
		Metadata: types.Metadata{
			Name:        teleport.PresetBeamUserRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Use the Beams feature",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Logins: []string{types.BeamsLogin},
				Delegation: &types.DelegationConditions{
					Roles: []string{types.Wildcard},
				},
				AppLabelsExpression: or(
					allowLLMApps,
					allowOwned,
				),
				NodeLabelsExpression: or(
					allowOwned,
					allowInitiated,
				),
				BeamLabelsExpression: or(
					allowOwned,
					allowOwnedPhases,
					allowInitiated,
				),
				Rules: []types.Rule{
					{
						Resources: []string{types.KindBeam},
						Verbs:     []string{types.Wildcard},
					},
					{
						Resources: []string{types.KindPhase},
						Verbs:     []string{types.Wildcard},
					},
					types.NewRule(types.KindBeamsConfig, RO()),
					{
						Resources: []string{types.KindSession},
						Verbs:     []string{types.VerbList, types.VerbRead},
						// session.event maps to events.Metadata.Type (json:"event").
						// events.BeamDestroyedEvent.
						Where: `equals(session.event, "beam.destroyed") && equals(session.user, user.metadata.name)`,
					},
				},
			},
		},
	}
	return role
}

// beamOwnerLabelsExpression matches direct owners and users whose Beams created
// a resource.
func beamOwnerLabelsExpression() string {
	return fmt.Sprintf(
		`labels[%q] == user.metadata.name || contains(labels_matching(%q), user.metadata.name)`,
		types.BeamOwnerLabel, types.BeamDelegatorLabelPrefix+"*",
	)
}

// NewPresetBeamAdminRole returns a new pre-defined role for administering beams
// belonging to other users.
func NewPresetBeamAdminRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V8,
		Metadata: types.Metadata{
			Name:        teleport.PresetBeamAdminRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Administer beams belonging to other users",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.PresetResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				BeamLabels: types.Labels{
					types.BeamOwnerLabel: {types.Wildcard},
				},
				Rules: []types.Rule{
					{
						Resources: []string{types.KindBeam, types.KindPhase},
						Verbs:     []string{types.Wildcard},
					},
					types.NewRule(types.KindBeamsConfig, RW()),
					{
						Resources: []string{types.KindSession},
						Verbs:     []string{types.VerbList, types.VerbRead},
						// session.event maps to events.Metadata.Type (json:"event").
						// events.BeamDestroyedEvent.
						Where: `equals(session.event, "beam.destroyed")`,
					},
				},
			},
		},
	}
	return role
}

// NewSystemBeamRole returns a new pre-defined role for the beam to issue itself
// credentials.
func NewSystemBeamRole(buildType string) types.Role {
	if buildType != modules.BuildEnterprise {
		return nil
	}

	// Only allow the bot to generate host certificates for the Beam's OpenSSH
	// server. tbot explicitly sends a blank HostID, HostName and the Node role.
	hostCertConstraints := strings.Join([]string{
		fmt.Sprintf(`contains_all(user.spec.traits[%q], host_cert.principals)`, types.BeamIDLabel),
		`host_cert.host_id == ""`,
		`host_cert.node_name == ""`,
	}, " && ")

	role := &types.RoleV6{
		Kind:    types.KindRole,
		Version: types.V8,
		Metadata: types.Metadata{
			Name:        teleport.SystemBeamRoleName,
			Namespace:   apidefaults.Namespace,
			Description: "Used by a beam to issue itself credentials",
			Labels: map[string]string{
				types.TeleportInternalResourceType: types.SystemResource,
			},
		},
		Spec: types.RoleSpecV6{
			Allow: types.RoleConditions{
				Rules: []types.Rule{
					{
						Resources: []string{types.KindHostCert},
						Verbs:     []string{types.VerbCreate},
						Where:     hostCertConstraints,
					},
					{
						Resources: []string{types.KindWorkloadIdentity},
						Verbs: []string{
							types.VerbList,
							types.VerbRead,
						},
					},
				},
				WorkloadIdentityLabels: types.Labels{
					types.BeamIDLabel: []string{fmt.Sprintf(`{{external[%q]}}`, types.BeamIDLabel)},
				},
			},
		},
	}
	return role
}

// VirtualDefaultHealthCheckConfigDB returns a health_check_config enabling
// health checks for all databases resources, and is intended to be used as a
// virtual default resource. Its name is "default" for historical reasons.
func VirtualDefaultHealthCheckConfigDB() *healthcheckconfigv1.HealthCheckConfig {
	return healthcheckconfigv1.HealthCheckConfig_builder{
		Kind:    types.KindHealthCheckConfig,
		Version: types.V1,
		Metadata: headerv1.Metadata_builder{
			Name:        teleport.VirtualDefaultHealthCheckConfigDBName,
			Description: "Enables health checks for all databases by default",
			// this revision MUST be changed every time we change the contents
			// of the preset so that conditional updates can check against it
			Revision: "af391615-1e42-4237-aa2b-155e6abbd41a",
		}.Build(),
		Spec: healthcheckconfigv1.HealthCheckConfigSpec_builder{
			Match: healthcheckconfigv1.Matcher_builder{
				// match all databases
				DbLabels: []*labelv1.Label{labelv1.Label_builder{
					Name:   types.Wildcard,
					Values: []string{types.Wildcard},
				}.Build()},
			}.Build(),
		}.Build(),
	}.Build()
}

// VirtualDefaultHealthCheckConfigKube returns a health_check_config enabling
// health checks for all Kubernetes resources. It's intended to be used as a
// virtual default resource.
func VirtualDefaultHealthCheckConfigKube() *healthcheckconfigv1.HealthCheckConfig {
	return healthcheckconfigv1.HealthCheckConfig_builder{
		Kind:    types.KindHealthCheckConfig,
		Version: types.V1,
		Metadata: headerv1.Metadata_builder{
			Name:        teleport.VirtualDefaultHealthCheckConfigKubeName,
			Description: "Enables health checks for all Kubernetes clusters by default.",
			// this revision MUST be changed every time we change the contents
			// of the preset so that conditional updates can check against it
			Revision: "d796f007-e60c-4747-8dde-f479aff6b743",
		}.Build(),
		Spec: healthcheckconfigv1.HealthCheckConfigSpec_builder{
			Match: healthcheckconfigv1.Matcher_builder{
				// match all kubernetes clusters
				KubernetesLabels: []*labelv1.Label{labelv1.Label_builder{
					Name:   types.Wildcard,
					Values: []string{types.Wildcard},
				}.Build()},
			}.Build(),
		}.Build(),
	}.Build()
}

// bootstrapRoleMetadataLabels are metadata labels that will be applied to each role.
// These are intended to add labels for older roles that didn't previously have them.
func bootstrapRoleMetadataLabels() map[string]map[string]string {
	return map[string]map[string]string{
		teleport.PresetAccessRoleName: {
			types.TeleportInternalResourceType: types.PresetResource,
		},
		teleport.PresetEditorRoleName: {
			types.TeleportInternalResourceType: types.PresetResource,
		},
		teleport.PresetAuditorRoleName: {
			types.TeleportInternalResourceType: types.PresetResource,
		},
		teleport.SystemOktaRequesterRoleName: {
			types.TeleportInternalResourceType: types.SystemResource,
			types.OriginLabel:                  types.OriginOkta,
		},
		// We unset the OriginLabel on the system AWS IC role because this value
		// was not supported on v16 agents and this crashes them.
		teleport.SystemIdentityCenterAccessRoleName: {
			types.TeleportInternalResourceType: types.SystemResource,
		},
		// These roles are intentionally not added here as there may be existing
		// customer defined roles that have these labels:
		// group-access, reviewer, requester, mcp-user
	}
}

// defaultAllowRules has the Allow rules that should be set as default when
// they were not explicitly defined. This is used to update the current cluster
// roles when deploying a new resource. It will also update all existing roles
// on auth server restart. Rules defined in preset template should be
// exactly the same rule when added here.
func defaultAllowRules(buildType string) map[string][]types.Rule {
	roles := []types.Role{
		NewPresetAuditorRole(),
		NewPresetEditorRole(),
		NewPresetAccessRole(),
		NewPresetTerraformProviderRole(),
		NewPresetAccessPluginRole(),
		NewPresetAccessPluginWithReviewRole(),
		NewPresetListAccessRequestResourcesRole(),
		NewPresetDeviceAdminRole(buildType),
		NewPresetBeamUserRole(buildType),
		NewPresetBeamAdminRole(buildType),
	}

	allowRules := make(map[string][]types.Rule, len(roles))
	for _, role := range roles {
		if role == nil {
			continue
		}
		allowRules[role.GetName()] = role.GetRules(types.Allow)
	}
	return allowRules
}

// defaultAllowLabels has the Allow labels that should be set as default when they were not explicitly defined.
// This is used to update existing builtin preset roles with new permissions during cluster upgrades.
// The following Labels are supported:
// - AppLabels
// - DatabaseServiceLabels (db_service_labels)
// - GroupLabels
func defaultAllowLabels(enterprise bool) map[string]types.RoleConditions {
	wildcardLabels := types.Labels{types.Wildcard: []string{types.Wildcard}}
	conditions := map[string]types.RoleConditions{
		teleport.PresetAccessRoleName: {
			DatabaseServiceLabels: wildcardLabels,
			DatabaseRoles:         []string{teleport.TraitInternalDBRolesVariable},
		},
		teleport.PresetTerraformProviderRoleName: {
			AppLabels:            wildcardLabels,
			DatabaseLabels:       wildcardLabels,
			NodeLabels:           wildcardLabels,
			KubernetesLabels:     wildcardLabels,
			WindowsDesktopLabels: wildcardLabels,
		},
		teleport.PresetListAccessRequestResourcesRoleName: {
			AppLabels:        wildcardLabels,
			DatabaseLabels:   wildcardLabels,
			GroupLabels:      wildcardLabels,
			KubernetesLabels: wildcardLabels,
			NodeLabels:       wildcardLabels,
		},
	}

	if enterprise {
		conditions[teleport.SystemOktaAccessRoleName] = types.RoleConditions{
			AppLabels:   types.Labels{types.OriginLabel: []string{types.OriginOkta}},
			GroupLabels: types.Labels{types.OriginLabel: []string{types.OriginOkta}},
		}
	}

	return conditions
}

// defaultAllowAccessRequestConditions has the access request conditions that should be set as default when they were
// not explicitly defined.
func defaultAllowAccessRequestConditions(enterprise bool) map[string]*types.AccessRequestConditions {
	if enterprise {
		return map[string]*types.AccessRequestConditions{
			teleport.PresetRequesterRoleName: {
				SearchAsRoles: []string{
					teleport.PresetAccessRoleName,
					teleport.PresetGroupAccessRoleName,
					teleport.SystemIdentityCenterAccessRoleName,
				},
			},
			teleport.SystemOktaRequesterRoleName: {
				SearchAsRoles: []string{
					teleport.SystemOktaAccessRoleName,
				},
				MaxDuration: types.NewDuration(MaxAccessDuration),
			},
		}
	}

	return map[string]*types.AccessRequestConditions{}
}

// defaultAllowAccessReviewConditions has the access review conditions that should be set as default when they were
// not explicitly defined.
func defaultAllowAccessReviewConditions(enterprise bool) map[string]*types.AccessReviewConditions {
	if enterprise {
		return map[string]*types.AccessReviewConditions{
			teleport.PresetReviewerRoleName: {
				PreviewAsRoles: []string{
					teleport.PresetAccessRoleName,
					teleport.PresetGroupAccessRoleName,
					teleport.SystemIdentityCenterAccessRoleName,
				},
				Roles: []string{
					teleport.PresetAccessRoleName,
					teleport.PresetGroupAccessRoleName,
					teleport.SystemIdentityCenterAccessRoleName,
				},
			},
		}
	}

	return map[string]*types.AccessReviewConditions{}
}

func defaultAllowAccountAssignments(enterprise bool) map[string][]types.IdentityCenterAccountAssignment {
	if enterprise {
		return map[string][]types.IdentityCenterAccountAssignment{
			teleport.SystemIdentityCenterAccessRoleName: {
				{
					Account:       types.Wildcard,
					PermissionSet: types.Wildcard,
				},
			},
		}
	}

	return map[string][]types.IdentityCenterAccountAssignment{}
}

// AddRoleDefaults adds default role attributes to a preset role.
// Only attributes whose resources are not already defined (either allowing or denying) are added.
func AddRoleDefaults(ctx context.Context, buildType string, role types.Role) (types.Role, error) {
	changed := false

	oldLabels := role.GetAllLabels()

	// Role labels
	defaultRoleLabels, ok := bootstrapRoleMetadataLabels()[role.GetName()]
	if ok {
		metadata := role.GetMetadata()

		if metadata.Labels == nil {
			metadata.Labels = make(map[string]string, len(defaultRoleLabels))
		}
		for label, value := range defaultRoleLabels {
			if _, ok := metadata.Labels[label]; !ok {
				metadata.Labels[label] = value
				changed = true
			}
		}

		if changed {
			role.SetMetadata(metadata)
		}
	}

	labels := role.GetMetadata().Labels
	// We're specifically checking the old labels version of the Okta requester role here
	// because we're bootstrapping new labels onto the role above. By checking the old labels,
	// we can be assured that we're looking at the role as it existed before bootstrapping. If
	// the role was user-created, then this won't have the internal-resource type attached,
	// and we'll skip the rest of adding in default values.
	if role.GetName() == teleport.SystemOktaRequesterRoleName {
		labels = oldLabels
	}

	// Check if the role has a TeleportInternalResourceType attached. We do this after setting the role metadata
	// labels because we set the role metadata labels for roles that have been well established (access,
	// editor, auditor) that may not already have this label set, but we don't set it for newer roles
	// (group-access, reviewer, requester, mcp-user) that may have customer definitions.
	resourceType := labels[types.TeleportInternalResourceType]
	if resourceType != types.PresetResource && resourceType != types.SystemResource {
		return nil, trace.AlreadyExists("not modifying user created role")
	}

	// Resource Rules
	defaultRules, ok := defaultAllowRules(buildType)[role.GetName()]
	if ok {
		existingRules := append(role.GetRules(types.Allow), role.GetRules(types.Deny)...)

		for _, defaultRule := range defaultRules {
			if resourceBelongsToRules(existingRules, defaultRule.Resources) {
				continue
			}

			slog.DebugContext(ctx, "Adding default allow rule to role",
				"rule", defaultRule,
				"role", role.GetName(),
			)
			rules := role.GetRules(types.Allow)
			rules = append(rules, defaultRule)
			role.SetRules(types.Allow, rules)
			changed = true
		}
	}

	enterprise := buildType == modules.BuildEnterprise

	// Labels
	defaultLabels, ok := defaultAllowLabels(enterprise)[role.GetName()]
	if ok {
		for _, kind := range []string{
			types.KindApp,
			types.KindDatabase,
			types.KindDatabaseService,
			types.KindNode,
			types.KindUserGroup,
			types.KindWindowsDesktop,
			types.KindKubernetesCluster,
		} {
			var labels types.Labels
			switch kind {
			case types.KindApp:
				labels = defaultLabels.AppLabels
			case types.KindDatabase:
				labels = defaultLabels.DatabaseLabels
			case types.KindDatabaseService:
				labels = defaultLabels.DatabaseServiceLabels
			case types.KindNode:
				labels = defaultLabels.NodeLabels
			case types.KindUserGroup:
				labels = defaultLabels.GroupLabels
			case types.KindWindowsDesktop:
				labels = defaultLabels.WindowsDesktopLabels
			case types.KindKubernetesCluster:
				labels = defaultLabels.KubernetesLabels
			}
			labelsUpdated, err := updateAllowLabels(role, kind, labels)
			if err != nil {
				return nil, trace.Wrap(err)
			}
			changed = changed || labelsUpdated
		}
		if len(defaultLabels.DatabaseRoles) > 0 && len(role.GetDatabaseRoles(types.Allow)) == 0 {
			role.SetDatabaseRoles(types.Allow, defaultLabels.DatabaseRoles)
			changed = true
		}
	}

	if roleUpdated := applyAccessRequestConditionDefaults(role, enterprise); roleUpdated {
		changed = true
	}

	if roleUpdated := applyAccessReviewConditionDefaults(role, enterprise); roleUpdated {
		changed = true
	}

	if len(role.GetIdentityCenterAccountAssignments(types.Allow)) == 0 {
		assignments := defaultAllowAccountAssignments(enterprise)[role.GetName()]
		if assignments != nil {
			role.SetIdentityCenterAccountAssignments(types.Allow, assignments)
			changed = true
		}
	}

	// GitHub permissions.
	if len(role.GetGitHubPermissions(types.Allow)) == 0 {
		if githubOrgs := defaultGitHubOrgs()[role.GetName()]; len(githubOrgs) > 0 {
			role.SetGitHubPermissions(types.Allow, []types.GitHubPermission{{
				Organizations: githubOrgs,
			}})
			changed = true
		}
	}

	if role.GetMCPPermissions(types.Allow) == nil {
		if mcpTools := defaultMCPTools()[role.GetName()]; len(mcpTools) > 0 {
			role.SetMCPPermissions(types.Allow, &types.MCPPermissions{
				Tools: mcpTools,
			})
			changed = true
		}
	}

	if !changed {
		return nil, trace.AlreadyExists("no change")
	}

	return role, nil
}

func mergeStrings(dst, src []string) (merged []string, changed bool) {
	items := set.New[string](dst...)
	items.Add(src...)
	if len(items) == len(dst) {
		return dst, false
	}
	dst = items.Elements()
	slices.Sort(dst)
	return dst, true
}

func applyAccessRequestConditionDefaults(role types.Role, enterprise bool) bool {
	defaults := defaultAllowAccessRequestConditions(enterprise)[role.GetName()]
	if defaults == nil {
		return false
	}

	target := role.GetAccessRequestConditions(types.Allow)
	changed := false
	if target.IsEmpty() {
		target = *defaults
		changed = true
	} else {
		var rolesUpdated bool

		target.Roles, rolesUpdated = mergeStrings(target.Roles, defaults.Roles)
		changed = changed || rolesUpdated

		target.SearchAsRoles, rolesUpdated = mergeStrings(target.SearchAsRoles, defaults.SearchAsRoles)
		changed = changed || rolesUpdated
	}

	if changed {
		role.SetAccessRequestConditions(types.Allow, target)
	}

	return changed
}

func applyAccessReviewConditionDefaults(role types.Role, enterprise bool) bool {
	defaults := defaultAllowAccessReviewConditions(enterprise)[role.GetName()]
	if defaults == nil {
		return false
	}

	target := role.GetAccessReviewConditions(types.Allow)
	changed := false
	if target.IsEmpty() {
		target = *defaults
		changed = true
	} else {
		var rolesUpdated bool

		target.Roles, rolesUpdated = mergeStrings(target.Roles, defaults.Roles)
		changed = changed || rolesUpdated

		target.PreviewAsRoles, rolesUpdated = mergeStrings(target.PreviewAsRoles, defaults.PreviewAsRoles)
		changed = changed || rolesUpdated
	}

	if changed {
		role.SetAccessReviewConditions(types.Allow, target)
	}
	return changed
}

func labelMatchersUnset(role types.Role, kind string) (bool, error) {
	for _, cond := range []types.RoleConditionType{types.Allow, types.Deny} {
		labelMatchers, err := role.GetLabelMatchers(cond, kind)
		if err != nil {
			return false, trace.Wrap(err)
		}
		if !labelMatchers.Empty() {
			return false, nil
		}
	}
	return true, nil
}

func resourceBelongsToRules(rules []types.Rule, resources []string) bool {
	for _, rule := range rules {
		for _, ruleResource := range rule.Resources {
			if slices.Contains(resources, ruleResource) {
				return true
			}
		}
	}

	return false
}

func updateAllowLabels(role types.Role, kind string, defaultLabels types.Labels) (bool, error) {
	var changed bool
	if unset, err := labelMatchersUnset(role, kind); err != nil {
		return false, trace.Wrap(err)
	} else if unset && len(defaultLabels) > 0 {
		role.SetLabelMatchers(types.Allow, kind, types.LabelMatchers{
			Labels: defaultLabels,
		})
		changed = true
	}

	return changed, nil
}

func defaultGitHubOrgs() map[string][]string {
	return map[string][]string{
		teleport.PresetAccessRoleName: {teleport.TraitInternalGitHubOrgs},
	}
}

func defaultMCPTools() map[string][]string {
	return map[string][]string{
		teleport.PresetAccessRoleName: {teleport.TraitInternalMCPTools},
	}
}

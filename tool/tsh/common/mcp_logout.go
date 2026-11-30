/*
 * Teleport
 * Copyright (C) 2026  Gravitational, Inc.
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

package common

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alecthomas/kingpin/v2"
	"github.com/gravitational/trace"

	usercredpb "github.com/gravitational/teleport/api/gen/proto/go/teleport/userexternalcredentials/v1"
	"github.com/gravitational/teleport/api/profile"
	"github.com/gravitational/teleport/api/scopes"
	"github.com/gravitational/teleport/api/utils/keypaths"
	"github.com/gravitational/teleport/lib/client"
	"github.com/gravitational/teleport/lib/utils"
)

type mcpLogoutCommand struct {
	*kingpin.CmdClause
	cf *CLIConf
	// deleteInCluster is replaced in tests.
	deleteInCluster func(context.Context, *client.TeleportClient, scopes.QualifiedName) error
}

func newMCPLogoutCommand(parent *kingpin.CmdClause, cf *CLIConf) *mcpLogoutCommand {
	cmd := &mcpLogoutCommand{
		CmdClause: parent.Command("logout", "Remove stored OAuth credentials for an MCP server."),
		cf:        cf,
	}
	cmd.Arg("name", "Name of the MCP server. Removes credentials for all MCP servers that aren't scoped when omitted.").SetValue(&cf.AppSQN)
	return cmd
}

// Avoid an app lookup so credentials remain removable after an app is deleted.
func (c *mcpLogoutCommand) run() error {
	tc, err := makeClient(c.cf)
	if err != nil {
		return trace.Wrap(err)
	}
	// the tokens on this machine go first, so they're gone even if the cluster
	// call fails or gets canceled
	lockPath := mcpOAuthMutationLockPath(c.cf.HomePath)
	var localErr error
	loggedOut := "Logged out of all MCP servers that aren't scoped"
	if c.cf.AppSQN.Name == "" {
		dir := keypaths.MCPOAuthCredentialDir(profile.FullProfilePath(c.cf.HomePath), tc.WebProxyHost(), tc.Username, tc.SiteName)
		localErr = removeAllMCPOAuthCredentials(c.cf.Context, dir, lockPath)
	} else {
		loggedOut = fmt.Sprintf("Logged out of MCP server %q", c.cf.AppSQN.String())
		credsPath, err := mcpOAuthTokenPath(c.cf.HomePath, tc.WebProxyHost(), tc.Username, tc.SiteName, c.cf.AppSQN)
		if err != nil {
			return trace.Wrap(err)
		}
		if localErr = removeMCPOAuthCredentials(c.cf.Context, credsPath, lockPath); trace.IsNotFound(localErr) {
			localErr = nil
		}
	}

	deleteInCluster := c.deleteInCluster
	if deleteInCluster == nil {
		deleteInCluster = deleteMCPOAuthCredentialsInCluster
	}
	clusterErr := deleteInCluster(c.cf.Context, tc, c.cf.AppSQN)
	if err := trace.NewAggregate(localErr, clusterErr); err != nil {
		return trace.Wrap(err)
	}
	fmt.Fprintln(c.cf.Stdout(), loggedOut)
	return nil
}

func deleteMCPOAuthCredentialsInCluster(ctx context.Context, tc *client.TeleportClient, app scopes.QualifiedName) error {
	// the Proxy only reads stored tokens from the root cluster's Auth
	if rootCluster, err := tc.RootClusterName(ctx); err != nil {
		return trace.Wrap(err)
	} else if tc.SiteName != "" && tc.SiteName != rootCluster {
		return nil
	}
	clusterClient, err := tc.ConnectToCluster(ctx)
	if err != nil {
		return trace.Wrap(err)
	}
	defer clusterClient.Close()
	_, err = clusterClient.AuthClient.UserExternalCredentialClient().DeleteMCPOAuthCredentials(ctx, usercredpb.DeleteMCPOAuthCredentialsRequest_builder{
		AppName:  app.Name,
		AppScope: app.Scope,
	}.Build())
	// TODO(avatus): DELETE IN v20.0.0, the NotImplemented check for older clusters
	if trace.IsNotImplemented(err) {
		return nil
	}
	return trace.Wrap(err)
}

// Keep the lock inode stable so concurrent refreshers cannot recreate credentials.
func removeMCPOAuthCredentials(ctx context.Context, path, mutationLockPath string) error {
	unlock, err := utils.FSTryWriteLockTimeout(ctx, path+".lock", mcpOAuthAuthorizationTimeout+mcpOAuthRefreshLockTimeout)
	if err != nil {
		return trace.Wrap(err)
	}
	defer unlock()
	return withMCPOAuthMutationLock(ctx, mutationLockPath, func() error {
		return trace.ConvertSystemError(os.Remove(path))
	})
}

// removeAllMCPOAuthCredentials removes every credentials file in dir. A missing
// dir means there is nothing to remove.
func removeAllMCPOAuthCredentials(ctx context.Context, dir, mutationLockPath string) error {
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return trace.ConvertSystemError(err)
	}
	var errs []error
	for _, entry := range entries {
		if !keypaths.IsMCPOAuthCredentialsFile(entry.Name()) {
			continue
		}
		if err := removeMCPOAuthCredentials(ctx, filepath.Join(dir, entry.Name()), mutationLockPath); err != nil {
			errs = append(errs, trace.Wrap(err))
		}
	}
	return trace.NewAggregate(errs...)
}

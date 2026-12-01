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
	"strings"

	"github.com/gravitational/trace"

	"github.com/gravitational/teleport/api/types/userloginstate"
	"github.com/gravitational/teleport/lib/utils"
)

// UserLoginStatesGetter is the interface for reading user login states.
type UserLoginStatesGetter interface {
	// GetUserLoginStates returns the all user login state resources.
	GetUserLoginStates(context.Context) ([]*userloginstate.UserLoginState, error)
	// GetUserLoginState returns the specified user login state resource.
	GetUserLoginState(context.Context, string) (*userloginstate.UserLoginState, error)
	// ListUserLoginStates returns a paginated list of user login state resources.
	ListUserLoginStates(ctx context.Context, pageSize int, nextToken string) ([]*userloginstate.UserLoginState, string, error)
}

// UserLoginStates is the interface for managing with user login states.
type UserLoginStates interface {
	UserLoginStatesGetter

	// UpsertUserLoginState creates or updates a user login state resource.
	UpsertUserLoginState(context.Context, *userloginstate.UserLoginState) (*userloginstate.UserLoginState, error)

	// DeleteUserLoginState removes the specified user login state resource.
	DeleteUserLoginState(context.Context, string) error

	// DeleteAllUserLoginStates removes all user login state resources.
	DeleteAllUserLoginStates(context.Context) error
}

// MarshalUserLoginState marshals the user login state resource to JSON.
func MarshalUserLoginState(userLoginState *userloginstate.UserLoginState, opts ...MarshalOption) ([]byte, error) {
	if err := userLoginState.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	cfg, err := CollectOptions(opts)
	if err != nil {
		return nil, trace.Wrap(err)
	}

	if !cfg.PreserveRevision {
		prevRev := userLoginState.GetRevision()
		defer func() {
			userLoginState.SetRevision(prevRev)
		}()
		userLoginState.SetRevision("")
	}
	return utils.FastMarshal(userLoginState)
}

// UnmarshalUserLoginState unmarshals the user login state resource from JSON.
func UnmarshalUserLoginState(data []byte, opts ...MarshalOption) (*userloginstate.UserLoginState, error) {
	cfg, err := CollectOptions(opts)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	uls := &userloginstate.UserLoginState{}
	if err := utils.FastUnmarshal(data, &uls); err != nil {
		return nil, trace.BadParameter("%s", err)
	}
	if err := uls.CheckAndSetDefaults(); err != nil {
		return nil, trace.Wrap(err)
	}

	if cfg.Revision != "" {
		uls.SetRevision(cfg.Revision)
	}
	if !cfg.Expires.IsZero() {
		uls.SetExpiry(cfg.Expires)
	}

	return uls, nil
}

// UserOrLoginStateGetter defines an interface that can get user login states or users.
type UserOrLoginStateGetter interface {
	UserLoginStatesGetter
	UserGetter
}

// GetUserWithLoginStateFallback returns the current user, or their standing
// permissions from login state if the user has expired or been deleted.
// Bots must have a current user. The returned login state excludes access-list grants.
func GetUserWithLoginStateFallback(
	ctx context.Context,
	getter UserOrLoginStateGetter,
	username string,
) (UserState, error) {
	user, err := getter.GetUser(ctx, username, false)
	if !trace.IsNotFound(err) {
		return user, trace.Wrap(err)
	}
	// A missing bot user cannot be distinguished from a login state whose
	// bot labels were lost. Require the user for names with the bot prefix.
	if strings.HasPrefix(username, BotUserPrefix) {
		return nil, trace.Wrap(err)
	}
	state, err := getter.GetUserLoginState(ctx, username)
	if err != nil {
		return nil, trace.Wrap(err)
	}
	if state.IsBot() {
		return nil, trace.NotFound("bot user %q no longer exists", username)
	}
	// RBAC expressions read fields directly, so the stored roles and traits
	// must agree with the standing permissions returned by the getters.
	state = state.Clone()
	state.Spec.Roles = state.GetOriginalRoles()
	state.Spec.Traits = state.GetOriginalTraits()
	state.Spec.AccessListRoles = nil
	state.Spec.AccessListTraits = nil
	return state, nil
}

// GetUserOrLoginState will return the given user login state or if not found, the user itself.
func GetUserOrLoginState(ctx context.Context, getter UserOrLoginStateGetter, username string) (UserState, error) {
	uls, err := getter.GetUserLoginState(ctx, username)
	if err != nil && !trace.IsNotFound(err) && !trace.IsAccessDenied(err) {
		return nil, trace.Wrap(err)
	}

	if err == nil {
		if strings.HasPrefix(username, BotUserPrefix) {
			// Bots should never have ULS, but bugs elsewhere can mistakenly
			// introduce it. If ULS happens to exist for a user with the bot
			// label, we need to ignore it and return the user instead.
			// Unfortunately, that means we can't trust the labels of the ULS we
			// just fetched - they might be invalid/empty and missing the bot
			// label.
			// However, if the user has the `bot-` prefix, we know the user is
			// plausibly a bot, so we can fetch the user early and check
			// directly.
			botUser, botErr := getter.GetUser(ctx, username, false)
			if botErr == nil && botUser.IsBot() {
				// User was fetchable and has the bot label, return it
				// immediately.
				return botUser, nil
			}

			// If the user was not fetchable or wasn't a bot, fall back to the
			// standard logic.
		}

		return uls, nil
	}

	user, err := getter.GetUser(ctx, username, false)
	return user, trace.Wrap(err)
}

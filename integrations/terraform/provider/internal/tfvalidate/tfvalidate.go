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

// Package tfvalidate has helpers for config validators. Validators reject
// configs that Teleport would rewrite (CheckAndSetDefaults, conversions,
// server-side mutations), which Terraform reports as an inconsistent result.
//
// Unknown values are always skipped: Terraform validates again once known.
package tfvalidate

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/gravitational/teleport/integrations/terraform/tfschema"
)

// Config reads a resource config and collects diagnostics.
type Config struct {
	ctx  context.Context
	req  resource.ValidateConfigRequest
	resp *resource.ValidateConfigResponse
}

// New returns a Config for a ValidateConfig call.
func New(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) Config {
	return Config{ctx: ctx, req: req, resp: resp}
}

func get[T any](c Config, p path.Path) T {
	var v T
	c.resp.Diagnostics.Append(c.req.Config.GetAttribute(c.ctx, p, &v)...)
	return v
}

func (c Config) String(p path.Path) types.String { return get[types.String](c, p) }
func (c Config) Bool(p path.Path) types.Bool     { return get[types.Bool](c, p) }
func (c Config) Int64(p path.Path) types.Int64   { return get[types.Int64](c, p) }
func (c Config) List(p path.Path) types.List     { return get[types.List](c, p) }
func (c Config) Map(p path.Path) types.Map       { return get[types.Map](c, p) }
func (c Config) Object(p path.Path) types.Object { return get[types.Object](c, p) }
func (c Config) Duration(p path.Path) tfschema.DurationValue {
	return get[tfschema.DurationValue](c, p)
}

// Error adds an error on p.
func (c Config) Error(p path.Path, summary, detail string) {
	c.resp.Diagnostics.AddAttributeError(p, summary, detail)
}

// HasError reports whether an error was added.
func (c Config) HasError() bool { return c.resp.Diagnostics.HasError() }

// IsSet reports whether v is neither null nor unknown.
func IsSet(v interface {
	IsNull() bool
	IsUnknown() bool
}) bool {
	return v != nil && !v.IsNull() && !v.IsUnknown()
}

// IsEmpty reports whether v is explicitly set to "".
func IsEmpty(v types.String) bool { return IsSet(v) && v.ValueString() == "" }

// IsNonEmpty reports whether v is set to a non-empty string.
func IsNonEmpty(v types.String) bool { return IsSet(v) && v.ValueString() != "" }

// IsEmptyList reports whether v is explicitly set to [].
func IsEmptyList(v types.List) bool { return IsSet(v) && len(v.Elements()) == 0 }

// IsEmptyMap reports whether v is explicitly set to {}.
func IsEmptyMap(v types.Map) bool { return IsSet(v) && len(v.Elements()) == 0 }

// IsZero reports whether v is explicitly set to 0.
func IsZero(v types.Int64) bool { return IsSet(v) && v.ValueInt64() == 0 }

// IsZeroDuration reports whether v is explicitly set to 0.
func IsZeroDuration(v tfschema.DurationValue) bool { return IsSet(v) && v.ValueDuration() == 0 }

// Raw returns the raw string at p. Custom types (timestamps, durations)
// normalize their value when decoded, so it's the only way to see what the
// user wrote. p must only hold attribute names. It returns false when the
// value or a parent is null or unknown.
func (c Config) Raw(p path.Path) (string, bool) {
	tfPath := tftypes.NewAttributePath()
	for _, step := range p.Steps() {
		name, ok := step.(path.PathStepAttributeName)
		if !ok {
			return "", false
		}
		tfPath = tfPath.WithAttributeName(string(name))
	}
	v, _, err := tftypes.WalkAttributePath(c.req.Config.Raw, tfPath)
	if err != nil {
		return "", false
	}
	val, ok := v.(tftypes.Value)
	if !ok || !val.IsKnown() || val.IsNull() {
		return "", false
	}
	var s string
	if err := val.As(&s); err != nil {
		return "", false
	}
	return s, true
}

// Time returns the raw RFC3339 timestamp at p and its parsed value. It returns
// false when unset, unknown or invalid (the time type reports invalid values).
func (c Config) Time(p path.Path) (string, time.Time, bool) {
	raw, ok := c.Raw(p)
	if !ok {
		return "", time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, raw)
	return raw, t, err == nil
}

// CheckCanonicalTime rejects a timestamp that isn't UTC with second
// precision. Teleport reads timestamps back in this form.
func (c Config) CheckCanonicalTime(p path.Path, summary string) {
	raw, t, ok := c.Time(p)
	if !ok {
		return
	}
	if canonical := t.UTC().Format(time.RFC3339); canonical != raw {
		c.Error(p, summary, fmt.Sprintf("%s is read back as %q, use it instead of %q", p, canonical, raw))
	}
}

// CheckRange rejects an integer outside [minVal, maxVal]. The conversion to
// the Teleport type narrows int64 without checks, so it would wrap around.
func (c Config) CheckRange(p path.Path, minVal, maxVal int64, summary string) {
	v := c.Int64(p)
	if IsSet(v) && (v.ValueInt64() < minVal || v.ValueInt64() > maxVal) {
		c.Error(p, summary, fmt.Sprintf("%s must be between %d and %d, got %d", p, minVal, maxVal, v.ValueInt64()))
	}
}

// CheckEnum rejects an integer that isn't a value of a proto enum. Unknown
// values are read back as a different value.
func (c Config) CheckEnum(p path.Path, names map[int32]string, summary string) {
	v := c.Int64(p)
	if !IsSet(v) {
		return
	}
	n := v.ValueInt64()
	if _, ok := names[int32(n)]; ok && n >= math.MinInt32 && n <= math.MaxInt32 {
		return
	}
	valid := make([]string, 0, len(names))
	for k, name := range names {
		valid = append(valid, fmt.Sprintf("%d (%s)", k, name))
	}
	slices.Sort(valid)
	c.Error(p, summary, fmt.Sprintf("%s must be one of %s, got %d", p, strings.Join(valid, ", "), n))
}

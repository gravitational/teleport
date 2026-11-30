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

package tfdriver

import (
	"context"
	"fmt"

	"github.com/gravitational/trace"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/gravitational/teleport/api/utils/retryutils"

	"github.com/gravitational/teleport/integrations/terraform/provider/internal/tfdiag"
)

var _ resource.Resource = &Resource[any, Identifier]{}

// Runtime provides provider settings for Terraform resources.
type Runtime interface {
	// IsConfigured reports whether the provider is ready to use.
	IsConfigured(diag.Diagnostics) bool
	// Retry returns the retry strategy for resource reads.
	Retry() (retryutils.Retry, error)
	// MaxRetries returns the maximum number of retry attempts.
	MaxRetries() int
}

// ResourceClient performs operations for a Terraform resource.
type ResourceClient[T any, I Identifier] interface {
	DataSourceClient[T, I]
	// Create creates a Teleport resource.
	Create(context.Context, *T) error
	// Upsert updates a Teleport resource.
	Upsert(context.Context, *T) error
	// Delete deletes a Teleport resource by identifier.
	Delete(context.Context, I) error
}

// UpdatePreparer prepares a resource before update.
type UpdatePreparer[T any] interface {
	// PrepareUpdate prepares a resource before update.
	PrepareUpdate(*T, *T) error
}

// ResourceType describes a Terraform resource.
type ResourceType[T any, I Identifier] struct {
	// NewResourceClient generates a ResoureClient used to alter
	// the Teleport resource.
	NewResourceClient func(provider.Provider) ResourceClient[T, I]
	// Kind determines the Teleport resource variant.
	Kind string
	// Name specifies the Teleport resource name.
	Name string
	// Codec converts Teleport resources to/from terraform resources.
	Codec ResourceCodec[T]
	// Normalizer prepares a Teleport resource prior to writes.
	Normalizer ResourceNormalizer[T]
	// ResourceRevision, optional, indicates whether resources have
	// support for revisions. If provided the revision is tracked
	// over time to determine when a change issued by terraform is
	// effective.
	ResourceRevision func(*T) string
	// Identifier represents the way to uniquely identify the Teleport resource.
	Identifier IdentifierPolicy[T, I]
	// Validator validates the resource config
	Validator func(context.Context, resource.ValidateConfigRequest, *resource.ValidateConfigResponse)
}

// Schema returns the resource schema.
func (r ResourceType[T, I]) Schema(ctx context.Context) (schema.Schema, diag.Diagnostics) {
	return r.Codec.Schema(ctx)
}

// NewResource creates the resource.
func (r ResourceType[T, I]) NewResource(_ context.Context, p provider.Provider) (resource.Resource, diag.Diagnostics) {
	return Resource[T, I]{
		resourceClient: r.NewResourceClient(p),
		resource:       r,
		runtime:        p.(Runtime),
	}, nil
}

// Resource handles Terraform actions for one Teleport resource type.
type Resource[T any, I Identifier] struct {
	resourceClient ResourceClient[T, I]
	resource       ResourceType[T, I]
	runtime        Runtime
}

// Metadata returns the full name of the resource.
func (r Resource[T, I]) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_" + r.resource.Name
}

// Schema returns the resource schema.
func (r Resource[T, I]) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	schema, diags := r.resource.Schema(ctx)
	resp.Schema = schema
	resp.Diagnostics = diags
}

func (r Resource[T, I]) normalizeCreate(ctx context.Context, resource *T) error {
	if r.resource.Normalizer == nil {
		return nil
	}

	return r.resource.Normalizer.NormalizeCreate(ctx, resource)
}

func (r Resource[T, I]) normalizeUpdate(ctx context.Context, resource *T) error {
	if r.resource.Normalizer == nil {
		return nil
	}

	return r.resource.Normalizer.NormalizeUpdate(ctx, resource)
}

// ModifyPlan modifies the Terraform plan.
func (r Resource[T, I]) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// If the entire plan is null, the resource is planned for destruction.
	if req.Plan.Raw.IsNull() {
		return
	}

	// If the state is null, the resource is being created. No need to modify plan.
	if req.State.Raw.IsNull() {
		return
	}

	var config types.Object
	diags := req.Config.Get(ctx, &config)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	var plan types.Object
	diags = req.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	plan, diags = r.resource.Codec.ModifyPlan(ctx, config, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

func (r Resource[T, I]) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if r.resource.Validator == nil {
		return
	}

	r.resource.Validator(ctx, req, resp)
}

// Create creates the Teleport resource.
func (r Resource[T, I]) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if !r.runtime.IsConfigured(resp.Diagnostics) {
		return
	}

	var plan types.Object
	diags := req.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	val := new(T)
	diags = r.resource.Codec.FromPlan(ctx, plan, val)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.normalizeCreate(ctx, val); err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error preparing %q", r.resource.Kind), err, r.resource.Kind))
		return
	}

	id := r.resource.Identifier.FromResource(val)
	_, singletonResource := any(id).(SingletonIdentifier)

	resourceBefore, err := r.resourceClient.Get(ctx, id)
	switch {
	case trace.IsNotFound(err):
	case err == nil && !singletonResource:
		resp.Diagnostics.Append(
			tfdiag.DiagFromErr(
				fmt.Sprintf("%q exists in Teleport", r.resource.Kind),
				trace.Errorf("%[1]s exists in Teleport. Either remove it (tctl rm %[1]s/%[2]v)"+
					" or import it to the existing state (terraform import teleport_%[1]s.%[2]v %[2]v)", r.resource.Kind, id),
			),
		)
		return
	case err != nil:
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error reading %q", r.resource.Kind), trace.Wrap(err), r.resource.Kind))
		return
	}

	if err := r.resourceClient.Create(ctx, val); err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error creating %q", r.resource.Kind), trace.Wrap(err), r.resource.Kind))
		return
	}

	retry, err := r.runtime.Retry()
	if err != nil {
		return
	}

	for tries := 1; ; tries++ {
		retrieved, err := r.resourceClient.Get(ctx, id)
		switch {
		case trace.IsNotFound(err):
		case err != nil:
			resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error reading %q", r.resource.Kind), trace.Wrap(err), r.resource.Kind))
			return
		case singletonResource &&
			resourceBefore != nil && r.resource.ResourceRevision != nil &&
			r.resource.ResourceRevision(resourceBefore) == r.resource.ResourceRevision(retrieved):
		default:
			plan, diags = r.resource.Codec.ToState(ctx, retrieved, &plan)
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}

			attrs := plan.Attributes()
			attrs["id"] = types.StringValue(id.String())
			plan, diags = types.ObjectValue(plan.AttributeTypes(ctx), attrs)
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}

			diags = resp.State.Set(ctx, &plan)
			resp.Diagnostics.Append(diags...)

			return
		}

		if tries >= r.runtime.MaxRetries() {
			diagMessage := fmt.Sprintf("Error reading %q (tried %d times) - state outdated, please import resource", r.resource.Kind, tries)
			resp.Diagnostics.AddError(diagMessage, r.resource.Kind)
			return
		}

		select {
		case <-ctx.Done():
			resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error reading %q", r.resource.Kind), trace.Wrap(ctx.Err()), r.resource.Kind))
			return
		case <-retry.After():
		}
	}
}

// Read reads the Teleport resource.
func (r Resource[T, I]) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state types.Object
	diags := req.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	id, diags := r.resource.Identifier.FromState(ctx, req.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	retrieved, err := r.resourceClient.Get(ctx, id)
	if trace.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error reading %q", r.resource.Kind), trace.Wrap(err), r.resource.Kind))
		return
	}

	state, diags = r.resource.Codec.ToState(ctx, retrieved, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	diags = resp.State.Set(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
}

// Update updates the Teleport resource.
func (r Resource[T, I]) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if !r.runtime.IsConfigured(resp.Diagnostics) {
		return
	}

	var plan types.Object
	diags := req.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	val := new(T)
	diags = r.resource.Codec.FromPlan(ctx, plan, val)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.normalizeUpdate(ctx, val); err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error preparing %q update", r.resource.Kind), err, r.resource.Kind))
		return
	}

	id := r.resource.Identifier.FromResource(val)
	resourceBefore, err := r.resourceClient.Get(ctx, id)
	if err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error reading %q", r.resource.Kind), err, r.resource.Kind))
		return
	}

	if updatePreparer, ok := r.resourceClient.(UpdatePreparer[T]); ok {
		if err := updatePreparer.PrepareUpdate(resourceBefore, val); err != nil {
			resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error preparing %q update", r.resource.Kind), err, r.resource.Kind))
			return
		}
	}

	if err := r.resourceClient.Upsert(ctx, val); err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error updating %q", r.resource.Kind), err, r.resource.Kind))
		return
	}

	retry, err := r.runtime.Retry()
	if err != nil {
		return
	}

	for tries := 1; ; tries++ {
		retrieved, err := r.resourceClient.Get(ctx, id)
		if err != nil {
			resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error reading %q", r.resource.Kind), err, r.resource.Kind))
			return
		}

		if r.resource.ResourceRevision == nil || r.resource.ResourceRevision(resourceBefore) != r.resource.ResourceRevision(retrieved) {
			plan, diags = r.resource.Codec.ToState(ctx, retrieved, &plan)
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}

			diags = resp.State.Set(ctx, plan)
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}

			return
		}

		if tries >= r.runtime.MaxRetries() {
			diagMessage := fmt.Sprintf("Error reading %q (tried %d times) - state outdated, please import resource", r.resource.Kind, tries)
			resp.Diagnostics.AddError(diagMessage, r.resource.Kind)
			return
		}

		select {
		case <-ctx.Done():
			resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error reading %q", r.resource.Kind), trace.Wrap(ctx.Err()), r.resource.Kind))
			return
		case <-retry.After():
		}
	}
}

// Delete deletes the Teleport resource.
func (r Resource[T, I]) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	id, diags := r.resource.Identifier.FromState(ctx, req.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.resourceClient.Delete(ctx, id); err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error deleting %q", r.resource.Kind), trace.Wrap(err), r.resource.Kind))
		return
	}

	resp.State.RemoveResource(ctx)
}

// ImportState imports the Teleport resource state.
func (r Resource[T, I]) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, err := r.resource.Identifier.FromImportID(req.ID)
	if err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Invalid identifier for %q", r.resource.Kind), trace.Wrap(err), r.resource.Kind))
		return
	}

	retrieved, err := r.resourceClient.Get(ctx, id)
	if err != nil {
		resp.Diagnostics.Append(tfdiag.DiagFromWrappedErr(fmt.Sprintf("Error reading %q", r.resource.Kind), trace.Wrap(err), r.resource.Kind))
		return
	}

	var state types.Object
	diags := resp.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	state, diags = r.resource.Codec.ToState(ctx, retrieved, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	attrs := state.Attributes()
	attrs["id"] = types.StringValue(req.ID)
	state, diags = types.ObjectValue(state.AttributeTypes(ctx), attrs)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	diags = resp.State.Set(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
}

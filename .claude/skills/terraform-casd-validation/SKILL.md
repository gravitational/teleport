---
name: terraform-casd-validation
description: Run when the user asks to convert a Teleport resource's CheckAndSetDefaults() into a Terraform provider config validator.
metadata:
  internal: true
---

# Terraform CheckAndSetDefaults Validation

Goal: reject at plan time configs that Teleport rewrites. A rewrite makes
Terraform report "Provider produced inconsistent result".

Only touch the resource file, its test and new fixtures. Stop and ask after
steps 2 and 4. Report anything odd.

## Setup

- Go from `go.mod`, Terraform v1.5.7.
- Tests need cgo: install gcc, set `CGO_ENABLED=1`.
- Enterprise tests: run `go generate testlib/plugin_test.go` in `integrations/terraform`.

## Steps

1. **Read what rewrites the resource.** Ask for the resource kind if missing.
   - CaSD in `api/types/` (or `e/api/types/`). Follow nested calls.
   - The codec in `provider/internal/resources/<resource>.go` or `provider/internal/legacy/`.
   - Proto conversions (`convert/v1`): dropped fields, empty structs to `nil`, int narrowing.
   - Schema in `tfschema/**/<resource>_terraform.go`: Required, Optional, Computed,
     `UseNonNullStateForUnknown`. Check `protoc-gen-terraform-*.yaml` excludes.
   - Server-side code that changes the resource (`lib/services`, `lib/auth`).

2. **List fields.** One table row per field Teleport rewrites: TF path, what
   rewrites it (overwrite, default, normalize, drop, dedupe), settable in TF.
   Skip `metadata.*`, `kind`, `version`. Skip fields that are only checked.

3. **Write the validator.** `validate<Resource>` in the resource file, set as
   `Validator:` on the `tfdriver.ResourceType`. Legacy resources implement
   `ValidateConfig` in `legacy/resource_teleport_<resource>_validator.go`.
   - Use `internal/tfvalidate`. Don't re-implement its helpers:
     - `c := tfvalidate.New(ctx, req, resp)`, then `c.String(p)`, `c.List(p)`, `c.Duration(p)`…
     - `tfvalidate.IsSet`, `IsEmpty`, `IsNonEmpty`, `IsEmptyList`, `IsEmptyMap`, `IsZero`, `IsZeroDuration`.
     - `c.CheckCanonicalTime`, `c.CheckRange`, `c.CheckEnum`, `c.Raw`, `c.Error`.
   - Reject what gets rewritten: overwritten constants, zero values CaSD
     defaults (keep its conditions), deprecated aliases, non-canonical
     timestamps, duplicates that get deduped, dropped fields, objects read
     back as `null`, ints the conversion wraps.
   - Unknown values are skipped, null is unset.
   - One unique error summary per rule. Tests match on it.
   - Keep it lean. Inline checks. Helpers used once take the fewest params.
   - Comments:
     - Every function: `// CaSD: <file>:<line>`. Add `// Auth server:` or
       `// Conversion:` lines when they rewrite too.
     - Every checked field: why it conflicts, e.g.
       `// spec.uri: CaSD replaces "" with X, which conflicts with an explicit "".`
   - Run `go build ./provider/...` and `go vet`.

4. **Report what the validator can't catch.** Rewrites that need state
   (immutable fields without `RequiresReplace`, stale Optional+Computed
   fields, update preparers keeping server fields), server-side drift, weird
   code (dead defaults, double CaSD).

5. **Test.**
   - One fixture per rule: `testlib/fixtures/<resource>_validation_<rule>.tf`,
     unique resource names. Add one valid edge-case fixture. Run `terraform fmt`.
   - Add `Test<Resource>Validation` in `testlib/<resource>_test.go`. Put it on
     the suite the resource's other tests use: `TerraformSuiteOSS` or
     `TerraformSuiteEnterprise` (Enterprise-only resources and features).
     ```go
     func (s *TerraformSuiteOSS) TestLockValidation() {
         s.runValidationTests([]validationTest{
             {fixture: "lock_validation_non_utc_offset.tf", expectError: "Non-canonical spec.expires"},
             {fixture: "lock_validation_valid.tf"},
         })
     }
     ```
   - Run the matching suite:
     ```
     CGO_ENABLED=1 TF_ACC_TERRAFORM_PATH=$(which terraform) go test ./testlib -run 'TestTerraform<OSS|Enterprise>$/Test<Resource>Validation' -v -count=1
     ```
   - Sanity check: unset `Validator`, every error case must fail. Restore it.

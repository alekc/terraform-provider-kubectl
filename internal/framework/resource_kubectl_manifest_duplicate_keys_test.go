package framework

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

const duplicateKeyBody = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  tags: old\n  tags: new\n"

// TestModifyPlan_DuplicateKeys pins the contract for a yaml_body that
// repeats a mapping key: tolerated with a warning only while it equals the
// body already in state, rejected with a hint when new or edited.
func TestModifyPlan_DuplicateKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := &manifestResource{}

	t.Run("unchanged body warns and plans", func(t *testing.T) {
		t.Parallel()
		m := baseModel()
		m.YAMLBody = types.StringValue(duplicateKeyBody)
		req, resp := newUpdatePlan(ctx, t, m, m)

		r.ModifyPlan(ctx, req, resp)

		if resp.Diagnostics.HasError() {
			t.Fatalf("unexpected error: %+v", resp.Diagnostics)
		}
		if resp.Diagnostics.WarningsCount() != 1 {
			t.Fatalf("expected one warning, got %+v", resp.Diagnostics)
		}
		detail := resp.Diagnostics.Warnings()[0].Detail()
		if !strings.Contains(detail, `line 7: mapping key "tags" already defined at line 6`) {
			t.Errorf("warning does not name the repeated key: %s", detail)
		}
	})

	t.Run("edited body is rejected with a hint", func(t *testing.T) {
		t.Parallel()
		state := baseModel()
		state.YAMLBody = types.StringValue(duplicateKeyBody)
		plan := baseModel()
		plan.YAMLBody = types.StringValue(duplicateKeyBody + "  other: 1\n")
		req, resp := newUpdatePlan(ctx, t, state, plan)

		r.ModifyPlan(ctx, req, resp)

		if !resp.Diagnostics.HasError() {
			t.Fatalf("expected an error for an edited duplicate-key body")
		}
		if !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "Remove the duplicate key") {
			t.Errorf("missing hint: %s", resp.Diagnostics.Errors()[0].Detail())
		}
	})

	t.Run("new resource is rejected", func(t *testing.T) {
		t.Parallel()
		m := baseModel()
		m.YAMLBody = types.StringValue(duplicateKeyBody)
		req, resp := newCreatePlan(ctx, t, m)

		r.ModifyPlan(ctx, req, resp)

		if !resp.Diagnostics.HasError() {
			t.Fatalf("expected an error for a new duplicate-key body")
		}
		if !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "Remove the duplicate key") {
			t.Errorf("missing hint: %s", resp.Diagnostics.Errors()[0].Detail())
		}
	})
}

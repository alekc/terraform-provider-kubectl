package framework

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// TestDocumentDataSources_LegacyDocument checks both document data sources
// accept a repeated key with a warning, as versions before 3.0.2 did.
func TestDocumentDataSources_LegacyDocument(t *testing.T) {
	t.Parallel()
	content := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  tags: old\n  tags: new\n"
	file := filepath.Join(t.TempDir(), "a.yaml")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		ds        datasource.DataSource
		attribute string
		value     string
		source    string
	}{
		"file": {NewFileDocumentsDataSource(), "content", content, "/api/v1/configmaps/x"},
		"path": {NewPathDocumentsDataSource(), "pattern", file, file},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			schemaResp := &datasource.SchemaResponse{}
			tc.ds.Schema(ctx, datasource.SchemaRequest{}, schemaResp)
			objType := schemaResp.Schema.Type().TerraformType(ctx).(tftypes.Object)
			attrs := map[string]tftypes.Value{}
			for k, attrType := range objType.AttributeTypes {
				attrs[k] = tftypes.NewValue(attrType, nil)
			}
			attrs[tc.attribute] = tftypes.NewValue(tftypes.String, tc.value)

			resp := &datasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema}}
			tc.ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config{
				Schema: schemaResp.Schema, Raw: tftypes.NewValue(objType, attrs),
			}}, resp)

			if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 1 {
				t.Fatalf("want one warning and no error, got %+v", resp.Diagnostics)
			}
			detail := resp.Diagnostics.Warnings()[0].Detail()
			if !strings.Contains(detail, `mapping key "tags" already defined at line 6`) || !strings.Contains(detail, tc.source) {
				t.Errorf("warning does not name the repeated key and its source: %s", detail)
			}
			var manifests types.Map
			resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("manifests"), &manifests)...)
			for _, v := range manifests.Elements() {
				if s := v.String(); !strings.Contains(s, "tags: new") || strings.Contains(s, "old") {
					t.Errorf("want only the last value, got %s", s)
				}
			}
			if len(manifests.Elements()) != 1 {
				t.Errorf("want one manifest, got %v", manifests)
			}
		})
	}
}

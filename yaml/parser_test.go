package yaml

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseYAMLFromState(t *testing.T) {
	t.Run("nested duplicate keys and aliases use last values", func(t *testing.T) {
		body := `apiVersion: v1
kind: ConfigMap
metadata:
  name: old
  name: example
data:
  values: &values
    tags: first
    tags: second
  copy: *values
`
		_, err := ParseYAML(body)
		require.Error(t, err)

		manifest, err := ParseYAMLFromState(body)
		require.NoError(t, err)
		assert.Equal(t, "example", manifest.GetName())
		assert.Equal(t, map[string]interface{}{
			"values": map[string]interface{}{"tags": "second"},
			"copy":   map[string]interface{}{"tags": "second"},
		}, manifest.Raw.Object["data"])
	})

	t.Run("valid state keeps YAML v3 semantics", func(t *testing.T) {
		manifest, err := ParseYAMLFromState("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\ndata:\n  value: yes\n")
		require.NoError(t, err)
		assert.Equal(t, map[string]interface{}{"value": "yes"}, manifest.Raw.Object["data"])
	})

	t.Run("malformed state is still rejected", func(t *testing.T) {
		_, err := ParseYAMLFromState("metadata: [")
		require.Error(t, err)
	})

	t.Run("duplicate keys do not conceal other errors", func(t *testing.T) {
		_, err := ParseYAMLFromState("metadata:\n  name: old\n  name: new\ndata: [")
		require.Error(t, err)
	})
}

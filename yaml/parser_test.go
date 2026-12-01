package yaml

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseYAMLFromState covers the tolerant parse of a stored body.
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
		assert.True(t, IsDuplicateKeyError(err))

		manifest, duplicateKeys, err := ParseYAMLFromState(body)
		require.NoError(t, err)
		assert.True(t, duplicateKeys)
		assert.Equal(t, "example", manifest.GetName())
		assert.Equal(t, map[string]interface{}{
			"values": map[string]interface{}{"tags": "second"},
			"copy":   map[string]interface{}{"tags": "second"},
		}, manifest.Raw.Object["data"])
	})

	t.Run("valid state keeps YAML v3 semantics and reports no duplicate", func(t *testing.T) {
		manifest, duplicateKeys, err := ParseYAMLFromState("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\ndata:\n  value: yes\n")
		require.NoError(t, err)
		assert.False(t, duplicateKeys)
		assert.Equal(t, map[string]interface{}{"value": "yes"}, manifest.Raw.Object["data"])
	})

	t.Run("float keys keep their full precision", func(t *testing.T) {
		manifest, _, err := ParseYAMLFromState("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  1.23456789: kept\n  tags: old\n  tags: new\n")
		require.NoError(t, err)
		assert.Equal(t, map[string]interface{}{"1.23456789": "kept", "tags": "new"}, manifest.Raw.Object["data"])
	})

	t.Run("merge keys resolve with the later duplicate winning", func(t *testing.T) {
		body := `apiVersion: v1
kind: ConfigMap
metadata:
  name: x
base: &base
  a: 1
data:
  <<: *base
  tags: old
  tags: new
`
		_, err := ParseYAML(body)
		require.Error(t, err)
		manifest, duplicateKeys, err := ParseYAMLFromState(body)
		require.NoError(t, err)
		assert.True(t, duplicateKeys)
		assert.Equal(t, "new", manifest.Raw.Object["data"].(map[string]interface{})["tags"])
	})

	t.Run("malformed state is still rejected", func(t *testing.T) {
		_, _, err := ParseYAMLFromState("metadata: [")
		require.Error(t, err)
		assert.False(t, IsDuplicateKeyError(err))
	})

	t.Run("a duplicate does not mask the next error", func(t *testing.T) {
		_, _, err := ParseYAMLFromState("apiVersion: v1\nmetadata:\n  name: old\n  name: new\n")
		require.Error(t, err)
		assert.False(t, IsDuplicateKeyError(err), "no duplicate-key hint for a missing kind")
		assert.Contains(t, err.Error(), "Kind")
	})

	t.Run("duplicate keys do not conceal other errors", func(t *testing.T) {
		_, _, err := ParseYAMLFromState("metadata:\n  name: old\n  name: new\ndata: [")
		require.Error(t, err)
	})
}

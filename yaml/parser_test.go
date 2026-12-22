package yaml

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlParser "gopkg.in/yaml.v3"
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
		assert.Equal(t, []string{
			`line 5: mapping key "name" already defined at line 4`,
			`line 9: mapping key "tags" already defined at line 8`,
		}, duplicateKeys)
		assert.Equal(t, "example", manifest.GetName())
		assert.Equal(t, map[string]interface{}{
			"values": map[string]interface{}{"tags": "second"},
			"copy":   map[string]interface{}{"tags": "second"},
		}, manifest.Raw.Object["data"])
	})

	t.Run("valid state keeps YAML v3 semantics and reports no duplicate", func(t *testing.T) {
		manifest, duplicateKeys, err := ParseYAMLFromState("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\ndata:\n  value: yes\n")
		require.NoError(t, err)
		assert.Empty(t, duplicateKeys)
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
		assert.NotEmpty(t, duplicateKeys)
		data := manifest.Raw.Object["data"].(map[string]interface{})
		assert.Equal(t, "new", data["tags"])
		assert.EqualValues(t, 1, data["a"], "the merged key must survive")
	})

	t.Run("a tag yaml.v3 rejects does not hide a duplicate", func(t *testing.T) {
		body := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n" +
			"immutable: !!bool yes\ndata:\n  tags: old\n  tags: new\n"
		_, err := ParseYAML(body)
		require.Error(t, err)
		assert.False(t, IsDuplicateKeyError(err), "yaml.v3 aborts on the tag")
		strictErr := err
		manifest, duplicateKeys, err := ParseYAMLFromState(body)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"line 8: mapping key \"tags\" already defined at line 7",
			strictErr.Error(),
		}, duplicateKeys, "the warning names the tag error the next edit hits")
		assert.Equal(t, true, manifest.Raw.Object["immutable"], "yaml.v2 read it")
		assert.Equal(t, "new", manifest.Raw.Object["data"].(map[string]interface{})["tags"])
	})

	t.Run("a tag error without a duplicate is tolerated too", func(t *testing.T) {
		manifest, problems, err := ParseYAMLFromState("apiVersion: v1\nkind: ConfigMap\n" +
			"metadata:\n  name: x\nimmutable: !!bool yes\n")
		require.NoError(t, err)
		require.Len(t, problems, 1)
		assert.Contains(t, problems[0], "cannot decode !!str <redacted> as a !!bool")
		assert.Equal(t, true, manifest.Raw.Object["immutable"])
	})

	t.Run("a repeated merge key is combined, not removed", func(t *testing.T) {
		head := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n" +
			"a: &a\n  k: a\n  onlyA: 1\nb: &b\n  k: b\n  onlyB: 2\ndata:\n"
		legacy, problems, err := ParseYAMLFromState(head + "  <<: *a\n  k: explicit\n  <<: *b\n")
		require.NoError(t, err)
		require.Len(t, problems, 1)
		assert.Contains(t, problems[0], "combine them into one list with this one first")
		assert.Contains(t, problems[0], "update or remove that key")
		assert.Equal(t, "b", legacy.Raw.Object["data"].(map[string]interface{})["k"])

		// Following that advice gives the same data under the strict parser.
		combined, err := ParseYAML(head + "  <<: [*b, *a]\n")
		require.NoError(t, err)
		assert.EqualValues(t, legacy.Raw.Object["data"], combined.Raw.Object["data"])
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

// TestParseErrorDetail adds the hint only to a duplicate-key error.
func TestParseErrorDetail(t *testing.T) {
	_, err := ParseYAML("metadata:\n  name: a\n  name: b\n")
	require.Error(t, err)
	assert.Contains(t, ParseErrorDetail(err), "Remove the duplicate key")

	_, err = ParseYAML("metadata: [")
	require.Error(t, err)
	assert.NotContains(t, ParseErrorDetail(err), "Remove the duplicate key")
}

func TestOtherParseErrors(t *testing.T) {
	duplicate := `line 3: mapping key "a" already defined at line 2`
	other := "line 5: cannot unmarshal !!seq into string"
	assert.Empty(t, otherParseErrors(&yamlParser.TypeError{Errors: []string{duplicate}}))
	assert.Equal(t, []string{other},
		otherParseErrors(&yamlParser.TypeError{Errors: []string{duplicate, other}}))
	assert.Equal(t, []string{"boom"}, otherParseErrors(errors.New("boom")))
}

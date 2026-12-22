package yaml

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseErrorsOmitValues covers each decode error that quotes the document.
func TestParseErrorsOmitValues(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"bare scalar":        {"s3cret-token-value", "cannot unmarshal !!str <redacted>"},
		"explicit tag":       {"password: !!int s3cret", "cannot decode !!str <redacted> as a !!int"},
		"backtick in value":  {"password: !!int 'a`s3cret'", "cannot decode !!str <redacted> as a !!int"},
		"unknown anchor":     {"password: *s3cret", "unknown anchor <redacted> referenced"},
		"recursive anchor":   {"a: &s3cret\n  b: *s3cret", "anchor <redacted> value contains itself"},
		"list holding a map": {"kind: A\nx:\n  ? [{s3cret: a}]\n  : b", "invalid map key: <redacted>"},
	} {
		t.Run(name, func(t *testing.T) {
			_, parseErr := ParseYAML(tc.body)
			_, splitErr := SplitMultiDocumentYAML(tc.body)
			for _, err := range []error{parseErr, splitErr} {
				require.ErrorContains(t, err, tc.want)
				assert.NotContains(t, err.Error(), "s3cret")
			}
		})
	}

	t.Run("missing kind", func(t *testing.T) {
		_, err := ParseYAML("data:\n  password: s3cret\n")
		require.EqualError(t, err, "Object 'Kind' is missing")
	})

	t.Run("stored body", func(t *testing.T) {
		head := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: x\nstringData:\n  a: 1\n  a: 2\n"
		_, warnings, err := ParseYAMLFromState(head + "immutable: !!bool yes\n")
		require.NoError(t, err)
		require.Len(t, warnings, 2)
		assert.Contains(t, warnings[1], "cannot decode !!str <redacted> as a !!bool")

		// Rejected by yaml.v2 as well, so its own error is returned.
		_, _, err = ParseYAMLFromState(head + "immutable: !!int s3cret\n")
		require.ErrorContains(t, err, "<redacted>")
		assert.NotContains(t, err.Error(), "s3cret")
	})
}

// TestSplitErrorDocumentNumber checks which document an error points at.
func TestSplitErrorDocumentNumber(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"first":                  {"kind: [\n", "document 1:"},
		"leading separator":      {"---\nkind: [\n", "document 1:"},
		"comment preamble":       {"# preface\n---\nkind: [\n", "document 1:"},
		"blank preamble":         {"\n---\nkind: [\n", "document 1:"},
		"comment after preamble": {"# a\n---\n# b\n---\nkind: [\n", "document 2:"},
		"empty document counts":  {"---\n---\nkind: [\n", "document 2:"},
		"later comment document": {"kind: A\n---\n# none\n---\nkind: [\n", "document 3:"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := SplitMultiDocumentYAML(tc.body)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

package yaml

import (
	"fmt"
	"io/ioutil"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestYAMLDocumentHelper(t *testing.T) {
	testCases := []struct {
		description  string
		yaml         string
		expectedDocs []string
	}{
		{
			description:  "Test single document",
			yaml:         buildTestData(1),
			expectedDocs: []string{"kind: Service1"},
		},
		{
			description:  "Test multi document",
			yaml:         buildTestData(2),
			expectedDocs: []string{"kind: Service1", "kind: Service2"},
		},
		{
			description: "Test multi document with empty document at end",
			yaml: buildTestData(2) + `
---
# just a comment
---
`,
			expectedDocs: []string{"kind: Service1", "kind: Service2"},
		},
		{
			description: "Test multi document with empty document at start",
			yaml: `
---
# just a comment
---
` + buildTestData(2),
			expectedDocs: []string{"kind: Service1", "kind: Service2"},
		},
		{
			description: "Test multi document with only empty documents",
			yaml: `
---
# just a comment
---
# more empty docs
---
`,
			expectedDocs: nil,
		},
	}

	for _, tcase := range testCases {
		t.Run(tcase.description, func(t *testing.T) {
			result, err := SplitMultiDocumentYAML(tcase.yaml)
			assert.NoError(t, err, "Expect to succeed")
			assert.Equal(t, len(tcase.expectedDocs), len(result), "Expect docs count to match")
			assert.Equal(t, tcase.expectedDocs, result, "Expect docs to match")
		})
	}
}

func TestYAMLDocumentHelperReadLargeFile(t *testing.T) {
	testCases := []struct {
		description  string
		yaml         string
		expectedDocs string
	}{
		{
			description:  "Test processing large file",
			yaml:         readTestFile(),
			expectedDocs: "storage: true",
		},
	}

	for _, tcase := range testCases {
		t.Run(tcase.description, func(t *testing.T) {
			result, err := SplitMultiDocumentYAML(tcase.yaml)
			assert.NoError(t, err, "Expect to succeed")
			assert.Equal(t, 6, len(result), "Expect docs count to match")
			assert.Contains(t, result[5], tcase.expectedDocs, "Expect docs to contain")
		})
	}
}

func buildTestData(count int) (content string) {
	for i := 1; i <= count; i++ {
		content += fmt.Sprintf("\nkind: Service%v\n---", i)
	}

	return content
}

func readTestFile() (content string) {

	path := "../_examples/cert-manager/01-cert-manager-crds.yaml"
	file, err := ioutil.ReadFile(path)
	check(err)

	return string(file)
}

// TestSplitKeepsLegacyDocument checks the splitter passes on a document with a
// repeated key unchanged, as versions before 3.0.2 did.
func TestSplitKeepsLegacyDocument(t *testing.T) {
	docs, err := SplitMultiDocumentYAML("kind: A\n---\ndata:\n  tags: a\n  tags: b\n")
	assert.NoError(t, err)
	assert.Equal(t, []string{"kind: A", "data:\n  tags: a\n  tags: b"}, docs)
}

// TestSplitErrorOmitsDocument checks a parse error names the document by
// number and does not repeat its content, which can hold secrets.
func TestSplitErrorOmitsDocument(t *testing.T) {
	_, err := SplitMultiDocumentYAML("kind: A\n---\npassword: s3cret\nbad: [\n")
	assert.ErrorContains(t, err, "yaml document 2:")
	assert.NotContains(t, err.Error(), "s3cret")
}

func check(e error) {
	if e != nil {
		panic(e)
	}
}

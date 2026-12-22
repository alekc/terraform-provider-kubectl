package yaml

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/icza/dyno"
	yamlLegacy "go.yaml.in/yaml/v2"
	yamlParser "gopkg.in/yaml.v3"
	meta_v1_unstruct "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// DuplicateKeyHint is appended to a strict parse error caused by a repeated
// mapping key, since provider versions before 3.0.2 accepted such a body.
const DuplicateKeyHint = "\n\nProvider versions before 3.0.2 accepted a repeated " +
	"mapping key and used the last value. Remove the duplicate key, or combine " +
	"repeated \"<<\" keys into one list."

// IsDuplicateKeyError reports whether err is a yaml.v3 error made only of
// duplicate mapping key complaints, which yaml.v2 (provider 3.0.1 and
// earlier) did not raise.
func IsDuplicateKeyError(err error) bool {
	var typeErr *yamlParser.TypeError
	if !errors.As(err, &typeErr) || len(typeErr.Errors) == 0 {
		return false
	}
	for _, message := range typeErr.Errors {
		if !strings.Contains(message, ": mapping key ") || !strings.Contains(message, " already defined at line ") {
			return false
		}
	}
	return true
}

// ParseErrorDetail is err's text plus DuplicateKeyHint when the only problem
// is a repeated mapping key.
func ParseErrorDetail(err error) string {
	if IsDuplicateKeyError(err) {
		return err.Error() + DuplicateKeyHint
	}
	return err.Error()
}

// ParseYAMLFromState is ParseYAML for a body an earlier provider version
// accepted. One only yaml.v2 can read is decoded as it did (last value wins);
// the returned list says what the strict parser rejects, for a warning.
func ParseYAMLFromState(body string) (*Manifest, []string, error) {
	raw, problems, err := decodeLegacy(body)
	if err != nil {
		return nil, nil, err
	}
	manifest, err := newManifest(raw)
	if err != nil {
		return nil, nil, err
	}
	return manifest, problems, nil
}

// decodeLegacy decodes body with yaml.v3, then with yaml.v2 if that fails,
// and lists what yaml.v3 rejected.
func decodeLegacy(body string) (map[string]interface{}, []string, error) {
	raw := map[string]interface{}{}
	strictErr := redactError(yamlParser.Unmarshal([]byte(body), &raw))
	if strictErr == nil {
		return raw, nil, nil
	}
	problems := duplicateKeys(body)
	// A fresh map: the failed decode may have filled part of the first one.
	raw = map[string]interface{}{}
	if legacyErr := yamlLegacy.Unmarshal([]byte(body), &raw); legacyErr != nil {
		if len(problems) == 0 {
			return nil, nil, strictErr
		}
		// Not the duplicate-key error: this is what the user hits next, and
		// the hint would blame the wrong thing.
		return nil, nil, redactError(legacyErr)
	}
	return raw, append(problems, otherParseErrors(strictErr)...), nil
}

// otherParseErrors is the part of a strict parse error that is not a
// repeated mapping key, such as a tag error that aborts the whole decode.
func otherParseErrors(err error) []string {
	if IsDuplicateKeyError(err) {
		return nil
	}
	var typeErr *yamlParser.TypeError
	if !errors.As(err, &typeErr) {
		return []string{err.Error()}
	}
	var other []string
	for _, message := range typeErr.Errors {
		if !strings.Contains(message, ": mapping key ") || !strings.Contains(message, " already defined at line ") {
			other = append(other, message)
		}
	}
	return other
}

// mergeTag is the tag yaml.v3 resolves for a plain << key.
const mergeTag = "!!merge"

// duplicateKeys lists repeated mapping keys in yaml.v3's wording. It walks
// the node tree, so a tag error that aborts a decode (`!!bool yes`, which
// yaml.v2 accepted) cannot hide them.
func duplicateKeys(body string) []string {
	var root yamlParser.Node
	if yamlParser.Unmarshal([]byte(body), &root) != nil {
		return nil
	}
	var found []string
	var walk func(n *yamlParser.Node)
	walk = func(n *yamlParser.Node) {
		if n.Kind == yamlParser.MappingNode {
			for i := 0; i < len(n.Content); i += 2 {
				for j := i + 2; j < len(n.Content); j += 2 {
					ki, kj := n.Content[i], n.Content[j]
					if ki.Kind != kj.Kind || ki.Value != kj.Value {
						continue
					}
					if kj.Tag == mergeTag {
						// yaml.v2 applies every merge, so removing one loses keys.
						found = append(found, fmt.Sprintf("line %d: \"<<\" already used at line %d; both apply, "+
							"so combine them into one list with this one first. A key set above line %d that this merge "+
							"also has took the merged value, so update or remove that key", kj.Line, ki.Line, kj.Line))
					} else {
						found = append(found, fmt.Sprintf("line %d: mapping key %#v already defined at line %d", kj.Line, kj.Value, ki.Line))
					}
				}
			}
		}
		for _, child := range n.Content {
			walk(child)
		}
	}
	walk(&root)
	return found
}

// ParseYAML parses a yaml string into a Manifest.
//
// To make things play nice we need the JSON representation of the object as the `RawObj`
// 1. UnMarshal YAML into map
// 2. Marshal map into JSON
// 3. UnMarshal JSON into the Unstructured type so we get some K8s checking
func ParseYAML(yaml string) (*Manifest, error) {
	rawYamlParsed := &map[string]interface{}{}
	err := yamlParser.Unmarshal([]byte(yaml), rawYamlParsed)
	if err != nil {
		return nil, redactError(err)
	}
	return newManifest(*rawYamlParsed)
}

// newManifest runs steps 2 and 3 of ParseYAML on an already decoded map.
func newManifest(raw map[string]interface{}) (*Manifest, error) {
	rawJSON, err := json.Marshal(dyno.ConvertMapI2MapS(raw))
	if err != nil {
		return nil, err
	}

	unstruct := meta_v1_unstruct.Unstructured{}
	err = unstruct.UnmarshalJSON(rawJSON)
	if err != nil {
		return nil, redactError(err)
	}

	manifest := &Manifest{
		Raw: &unstruct,
	}

	// Identity only: the content can hold Secret values.
	log.Printf("[DEBUG] parsed YAML manifest %s %s\n", unstruct.GroupVersionKind(), manifest)
	return manifest, nil
}

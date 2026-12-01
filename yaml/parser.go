package yaml

import (
	"encoding/json"
	"errors"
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
	"mapping key and used the last value. Remove the duplicate key."

// IsDuplicateKeyError reports whether err is a yaml.v3 error made only of
// duplicate mapping key complaints, the one failure yaml.v2 (provider 3.0.1
// and earlier) did not raise.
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

// ParseYAMLFromState is ParseYAML for a body that an earlier provider
// version already accepted. A duplicate mapping key is tolerated with the
// last value winning, as yaml.v2 did, and reported through the bool so the
// caller can warn. Any other error is returned unchanged.
func ParseYAMLFromState(body string) (*Manifest, bool, error) {
	manifest, err := ParseYAML(body)
	if err == nil {
		return manifest, false, nil
	}
	if !IsDuplicateKeyError(err) {
		return nil, false, err
	}
	raw := map[string]interface{}{}
	// Return the tolerant decode's own error, not the duplicate-key one: it
	// is what the user hits next, and the hint would blame the wrong thing.
	if legacyErr := yamlLegacy.Unmarshal([]byte(body), &raw); legacyErr != nil {
		return nil, false, legacyErr
	}
	manifest, buildErr := newManifest(raw)
	if buildErr != nil {
		return nil, false, buildErr
	}
	return manifest, true, nil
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
		return nil, err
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
		return nil, err
	}

	manifest := &Manifest{
		Raw: &unstruct,
	}

	log.Printf("[DEBUG] %s Unstructed YAML: %+v\n", manifest, manifest.Raw.UnstructuredContent())
	return manifest, nil
}

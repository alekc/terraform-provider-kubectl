package yaml

import (
	"encoding/json"
	"log"
	"strings"

	"github.com/icza/dyno"
	yamlParser "gopkg.in/yaml.v3"
	meta_v1_unstruct "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlCompat "sigs.k8s.io/yaml"
)

// ParseYAMLFromState accepts duplicate keys in legacy state using the
// Kubernetes YAML converter's last-value-wins behavior.
func ParseYAMLFromState(body string) (*Manifest, error) {
	manifest, err := ParseYAML(body)
	if err == nil {
		return manifest, nil
	}
	typeErr, ok := err.(*yamlParser.TypeError)
	if !ok || len(typeErr.Errors) == 0 {
		return nil, err
	}
	for _, message := range typeErr.Errors {
		if !strings.Contains(message, ": mapping key ") || !strings.Contains(message, " already defined at line ") {
			return nil, err
		}
	}
	jsonBody, compatErr := yamlCompat.YAMLToJSON([]byte(body))
	if compatErr != nil {
		return nil, err
	}
	manifest, compatErr = ParseYAML(string(jsonBody))
	if compatErr != nil {
		return nil, err
	}
	return manifest, nil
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

	rawJSON, err := json.Marshal(dyno.ConvertMapI2MapS(*rawYamlParsed))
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

package yaml

import (
	"errors"
	"regexp"

	yamlParser "gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime"
)

// quotedContent matches the parts of yaml.v2 and yaml.v3 messages that quote
// the document. Matching is greedy since a value can hold the closing quote.
var quotedContent = []struct {
	pattern *regexp.Regexp
	replace string
}{
	{regexp.MustCompile("(?s)`.*`"), "<redacted>"},
	{regexp.MustCompile(`(?s)anchor '.*' (referenced|value contains itself)`), "anchor <redacted> $1"},
	{regexp.MustCompile(`(?s)invalid map key: .*`), "invalid map key: <redacted>"},
}

func redactMessage(message string) string {
	for _, q := range quotedContent {
		message = q.pattern.ReplaceAllString(message, q.replace)
	}
	return message
}

// redactError drops manifest values from a decode error, since they can be
// Secret data. Line numbers and repeated key names stay, and a yaml.v3
// TypeError keeps its type for IsDuplicateKeyError.
func redactError(err error) error {
	if err == nil {
		return nil
	}
	// This error prints the whole object.
	if runtime.IsMissingKind(err) {
		return errors.New("Object 'Kind' is missing")
	}
	var typeErr *yamlParser.TypeError
	if errors.As(err, &typeErr) {
		messages := make([]string, len(typeErr.Errors))
		for i, message := range typeErr.Errors {
			messages[i] = redactMessage(message)
		}
		return &yamlParser.TypeError{Errors: messages}
	}
	return errors.New(redactMessage(err.Error()))
}

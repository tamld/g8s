package outcome

import "regexp"

type Warning struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// These hints recognize path separators or extensions, literal JSON or named
// output formats, and list requests pinned to a scalar type or example.
var (
	pathToken   = regexp.MustCompile(`(?i)(?:[./\\\w-]*[/\\][\w.-]+|\b[\w-]+\.[a-z0-9]+\b)`)
	shape       = regexp.MustCompile(`(?i)\b(json schema|output (shape|format|schema)|(?:return|emit|output|produce|respond with) (?:an? )?(?:csv|table|array|object|list of)|json (?:object|array))\b`)
	example     = regexp.MustCompile(`\{[^{}]*:[^{}]*\}|\[\s*(?:"|[-0-9]|true|false|null)`)
	listRequest = regexp.MustCompile(`(?i)\b(list|enumerate|array of)\b`)
	valueType   = regexp.MustCompile(`(?i)\b(string|integer|int|float|number|boolean|bool|uuid|enum)s?\b|\bone per line\b`)
)

func Lint(prompt string) []Warning {
	warnings := []Warning{}
	if !pathToken.MatchString(prompt) {
		warnings = append(warnings, Warning{"no-file", "Name a file or path to inspect."})
	}
	pinned := example.MatchString(prompt)
	if !pinned && !shape.MatchString(prompt) {
		warnings = append(warnings, Warning{"no-schema", "Specify a JSON schema or an explicit output shape."})
	}
	if listRequest.MatchString(prompt) && !pinned && !valueType.MatchString(prompt) {
		warnings = append(warnings, Warning{"open-list", "Specify the value type or an example for each list item."})
	}
	return warnings
}

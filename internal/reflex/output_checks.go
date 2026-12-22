package reflex

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// OutputChecks holds the local requirements for reflex verify.
type OutputChecks struct {
	Contains []string
	schema   *jsonschema.Schema
}

// LoadSchema uses the worker's Draft 7 dialect and permits only local references.
func (c *OutputChecks) LoadSchema(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	obj, _ := doc.(map[string]any)
	if dialect, ok := obj["$schema"]; ok {
		switch dialect {
		case "http://json-schema.org/draft-07/schema", "http://json-schema.org/draft-07/schema#",
			"https://json-schema.org/draft-07/schema", "https://json-schema.org/draft-07/schema#":
		default:
			return fmt.Errorf("only JSON Schema Draft 7 is supported")
		}
	}
	const uri = "g8s://task/output-schema.json"
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft7)
	compiler.UseLoader(reflectionBlockedURLLoader{})
	if err := compiler.AddResource(uri, doc); err != nil {
		return err
	}
	c.schema, err = compiler.Compile(uri)
	return err
}

// Check rejects incomplete output or unmet expectations before consulting Jev.
func (c OutputChecks) Check(output string) error {
	text := strings.TrimSpace(output)
	if text == "" {
		return fmt.Errorf("empty output")
	}
	if (text[0] == '{' || text[0] == '[') && !balancedJSON(text) {
		return fmt.Errorf("unbalanced JSON delimiters")
	}
	if unclosedFence(text) {
		return fmt.Errorf("unclosed code fence")
	}
	for i, want := range c.Contains {
		if !strings.Contains(output, want) {
			return fmt.Errorf("missing required text (--expect-contains #%d)", i+1)
		}
	}
	if c.schema == nil {
		return nil
	}
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(output))
	if err != nil {
		return fmt.Errorf("schema check requires valid JSON: %w", err)
	}
	if err := c.schema.Validate(value); err != nil {
		return fmt.Errorf("output schema mismatch: %w", err)
	}
	return nil
}

// Check delimiters only. A balanced prefix such as "[info]" can introduce prose.
func balancedJSON(text string) bool {
	var stack []byte
	quoted := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if quoted && ch == '\\' {
			i++
			continue
		}
		if ch == '"' {
			quoted = !quoted
			continue
		}
		if quoted {
			continue
		}
		switch ch {
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) == 0 || stack[len(stack)-1] != ch {
				return false
			}
			stack = stack[:len(stack)-1]
		}
	}
	return !quoted && len(stack) == 0
}

func unclosedFence(text string) bool {
	var fence string
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(line, fence) && strings.TrimLeft(line, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			info := strings.TrimLeft(line, line[:1])
			if line[0] == '`' && strings.Contains(info, "`") {
				continue
			}
			fence = line[:len(line)-len(info)]
		}
	}
	return fence != ""
}

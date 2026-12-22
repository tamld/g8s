package reflex

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOutputChecks(t *testing.T) {
	for _, tc := range []struct {
		output string
		valid  bool
	}{
		{`[{"value":"\"}["}]`, true},
		{`[{"value":"\"}["}`, false},
		{`{"x":[1}`, false},
		{"ordinary text {", true},
		{"[info] finished", true},
		{"```go\r\nx := 1\r\n```\r\n", true},
		{"````go\n```\n", false},
		{"~~~go\n```\n", false},
		{"```\nx\n```\n  ~~~go", false},
		{"see ```inline```", true},
	} {
		if err := (OutputChecks{}).Check(tc.output); (err == nil) != tc.valid {
			t.Errorf("Check(%q) = %v, want valid=%v", tc.output, err, tc.valid)
		}
	}
}

func TestOutputChecksSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "schema.json")
	var checks OutputChecks
	if err := checks.LoadSchema(path); err == nil {
		t.Fatal("missing file accepted")
	}
	for _, schema := range []string{
		"{", `{"$ref":"file:///external.json"}`, `{"$schema":"https://json-schema.org/draft/2020-12/schema"}`,
	} {
		if err := os.WriteFile(path, []byte(schema), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := checks.LoadSchema(path); err == nil {
			t.Errorf("accepted invalid or unsupported schema %s", schema)
		}
	}
	schema := `{"definitions":{"n":{"type":"integer"}},"items":{"$ref":"#/definitions/n"},"type":"array"}`
	if err := os.WriteFile(path, []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checks.LoadSchema(path); err != nil {
		t.Fatal(err)
	}
	if err := checks.Check("[1]"); err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{`["1"]`, "null", "text", "[1] []"} {
		if err := checks.Check(output); err == nil {
			t.Errorf("accepted %q", output)
		}
	}
}

package config

import (
	"os"
	"reflect"
	"testing"
)

// config.example.yaml is what an operator copies on the first day, so it must
// parse with the current rules and show the defaults the code actually uses.
// A field that drifts from its default is either a stale example or a stale
// comment, and both mislead.
func TestExampleConfigParsesWithDefaults(t *testing.T) {
	raw, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatalf("read example: %v", err)
	}
	got, err := Parse(raw, "test")
	if err != nil {
		t.Fatalf("config.example.yaml does not parse: %v", err)
	}

	// The example deliberately differs here: a placeholder key shows where to
	// put one, and the data paths are resolved against data_dir on load.
	allowed := map[string]string{
		"APIKeys":          "the example carries an sk-replace-with-your-key placeholder",
		"APIKeyFile":       "resolved into the data directory",
		"APIKeyPolicyFile": "resolved into the data directory",
		"AccountsDir":      "resolved into the data directory",
		"RequestLogDir":    "resolved into the data directory",
	}

	want := Default()
	gv, wv := reflect.ValueOf(got), reflect.ValueOf(want)
	for i := 0; i < gv.NumField(); i++ {
		name := gv.Type().Field(i).Name
		if why, ok := allowed[name]; ok {
			if why == "" {
				t.Fatalf("%s is skipped without a reason", name)
			}
			continue
		}
		have, expect := gv.Field(i), wv.Field(i)
		// A nil slice and an empty one mean the same setting; the YAML
		// decoder keeps whichever the document wrote.
		if have.Kind() == reflect.Slice && expect.Kind() == reflect.Slice && have.Len() == 0 && expect.Len() == 0 {
			continue
		}
		if !reflect.DeepEqual(have.Interface(), expect.Interface()) {
			t.Errorf("%s = %v in config.example.yaml, default is %v", name, have.Interface(), expect.Interface())
		}
	}
}

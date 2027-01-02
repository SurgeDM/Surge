package config

import (
	"os"
	"reflect"
	"testing"
)

func TestMissingKeyBindingsPreservesOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	if err := os.MkdirAll(GetSurgeDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	path := GetKeyMapConfigPath()
	const original = "{\n\t\"dashboard\": {\"down\": {\"keys\":[\"j\"]}, \"Up\": {\"keys\":[]}},\n\t\"other\": true\n}\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	check := func() {
		t.Helper()
		keys, err := LoadKeyMap()
		if err != nil {
			t.Fatal(err)
		}
		if keys.Dashboard.Up.Enabled() || !reflect.DeepEqual(keys.Dashboard.Down.Keys(), []string{"j"}) || !keys.Dashboard.TabAll.Enabled() {
			t.Fatal("keymap did not retain disabled, customized, and default bindings")
		}
	}
	check()
	missing, err := MissingKeyBindings(false)
	if err != nil {
		t.Fatal(err)
	}
	dashboard := missing["dashboard"]
	if dashboard["Up"] != nil || dashboard["Down"] != nil || dashboard["TabAll"] == nil {
		t.Fatalf("unexpected missing dashboard bindings: %v", dashboard)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != original {
		t.Fatalf("reading the keymap modified it: %s (%v)", got, err)
	}
	if _, err := MissingKeyBindings(true); err != nil {
		t.Fatal(err)
	}
	check()
	missing, err = MissingKeyBindings(false)
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing bindings after write: %v (%v)", missing, err)
	}
}

func TestMissingKeyBindingsKeepsEffectiveKeys(t *testing.T) {
	type keys struct{ search, categoryFilter, assignCategory, up, back []string }
	for _, tc := range []struct {
		name, file string
		want       keys
	}{
		{
			name: "former defaults",
			file: `{"dashboard":{"Search":{"keys":["f"],"help":"find"},"CategoryFilter":{"keys":["c"]}},"file_picker":{"Back":{"keys":["left"]}}}`,
			want: keys{[]string{"f", "/"}, []string{"C", "shift+c"}, []string{"c"}, []string{"up", "k"}, []string{"left", "backspace"}},
		},
		{
			name: "same keys chosen in a current file",
			file: `{"search":{},"dashboard":{"Search":{"keys":["f"]},"CategoryFilter":{"keys":["c"]},"AssignCategory":{"keys":["a"]}},"file_picker":{"Back":{"keys":["left"]}}}`,
			want: keys{[]string{"f"}, []string{"c"}, []string{"a"}, []string{"up", "k"}, []string{"left"}},
		},
		{
			name: "section in two capitalizations",
			file: `{"Dashboard":{"Up":{"keys":["w"]}},"dashboard":{"Search":{"keys":["s"]}}}`,
			want: keys{[]string{"s"}, []string{"C", "shift+c"}, []string{"c"}, []string{"w"}, []string{"left", "backspace"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("APPDATA", dir)
			if err := os.MkdirAll(GetSurgeDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(GetKeyMapConfigPath(), []byte(tc.file), 0o600); err != nil {
				t.Fatal(err)
			}
			check := func(when string) {
				t.Helper()
				k, err := LoadKeyMap()
				if err != nil {
					t.Fatal(err)
				}
				got := keys{k.Dashboard.Search.Keys(), k.Dashboard.CategoryFilter.Keys(), k.Dashboard.AssignCategory.Keys(), k.Dashboard.Up.Keys(), k.FilePicker.Back.Keys()}
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("%s: got %v, want %v", when, got, tc.want)
				}
			}
			check("before write")
			if _, err := MissingKeyBindings(true); err != nil {
				t.Fatal(err)
			}
			check("after write")
			if missing, err := MissingKeyBindings(false); err != nil || len(missing) != 0 {
				t.Errorf("missing after write: %v (%v)", missing, err)
			}
		})
	}
}

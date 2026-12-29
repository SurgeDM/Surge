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

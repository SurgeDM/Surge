package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// MissingKeyBindings reports defaults absent from the user's keymap.
// With write enabled, it adds those defaults to the file.
func MissingKeyBindings(write bool) (map[string]map[string]json.RawMessage, error) {
	path := GetKeyMapConfigPath()
	current := make(map[string]json.RawMessage)
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &current); err != nil {
			return nil, fmt.Errorf("read keymap: %w", err)
		}
	case !os.IsNotExist(err):
		return nil, err
	}
	if current == nil {
		current = make(map[string]json.RawMessage)
	}

	data, err = json.Marshal(DefaultKeyMap().ToConfig())
	if err != nil {
		return nil, err
	}
	var defaults map[string]map[string]json.RawMessage
	if err := json.Unmarshal(data, &defaults); err != nil {
		return nil, err
	}
	// Loading migrates former defaults in memory, partly based on which entries
	// are absent. Adding entries must also save those migrations.
	keys, err := LoadKeyMap()
	if err != nil {
		return nil, err
	}
	data, err = json.Marshal(keys.ToConfig())
	if err != nil {
		return nil, err
	}
	var effective map[string]map[string]KeyBindingConfig
	if err := json.Unmarshal(data, &effective); err != nil {
		return nil, err
	}

	missing := make(map[string]map[string]json.RawMessage)
	for section, bindings := range defaults {
		// The loader merges every capitalization of a section name.
		sections := make(map[string]map[string]json.RawMessage)
		present := make(map[string]bool)
		for name, raw := range current {
			if !strings.EqualFold(name, section) {
				continue
			}
			entries := make(map[string]json.RawMessage)
			if err := json.Unmarshal(raw, &entries); err != nil {
				return nil, fmt.Errorf("read keymap section %s: %w", name, err)
			}
			if entries == nil {
				entries = make(map[string]json.RawMessage)
			}
			sections[name] = entries
			for entry := range entries {
				present[strings.ToLower(entry)] = true
			}
		}
		target := section
		if len(sections) == 0 {
			sections[section] = make(map[string]json.RawMessage)
		} else if sections[section] == nil {
			target = slices.Min(slices.Collect(maps.Keys(sections)))
		}

		for name, binding := range bindings {
			if !present[strings.ToLower(name)] {
				if missing[section] == nil {
					missing[section] = make(map[string]json.RawMessage)
				}
				missing[section][name] = binding
				sections[target][name] = binding
				continue
			}
			for _, entries := range sections {
				if err := saveMigratedKeys(entries, name, effective[section][name].Keys); err != nil {
					return nil, err
				}
			}
		}
		if write {
			for name, entries := range sections {
				if len(entries) == 0 {
					continue
				}
				raw, err := json.Marshal(entries)
				if err != nil {
					return nil, err
				}
				current[name] = raw
			}
		}
	}
	if write && len(missing) > 0 {
		return missing, writeJSONAtomic(path, current)
	}
	return missing, nil
}

// saveMigratedKeys updates entries that set keys the loader no longer uses as
// written. Entries without keys already follow the defaults.
func saveMigratedKeys(entries map[string]json.RawMessage, name string, keys []string) error {
	for entry, raw := range entries {
		if !strings.EqualFold(entry, name) {
			continue
		}
		fields := make(map[string]json.RawMessage)
		var binding KeyBindingConfig
		if err := json.Unmarshal(raw, &binding); err != nil {
			return fmt.Errorf("read keybinding %s: %w", entry, err)
		}
		if len(binding.Keys) == 0 || slices.Equal(binding.Keys, keys) {
			continue
		}
		if err := json.Unmarshal(raw, &fields); err != nil {
			return fmt.Errorf("read keybinding %s: %w", entry, err)
		}
		for field := range fields {
			if strings.EqualFold(field, "keys") {
				delete(fields, field)
			}
		}
		var err error
		if fields["keys"], err = json.Marshal(keys); err != nil {
			return err
		}
		if entries[entry], err = json.Marshal(fields); err != nil {
			return err
		}
	}
	return nil
}

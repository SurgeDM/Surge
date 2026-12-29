package config

import (
	"encoding/json"
	"fmt"
	"os"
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
	missing := make(map[string]map[string]json.RawMessage)
	for section, bindings := range defaults {
		sectionName := section
		for name := range current {
			if name == section || (current[sectionName] == nil && strings.EqualFold(name, section)) {
				sectionName = name
			}
		}
		existing := make(map[string]json.RawMessage)
		if raw, ok := current[sectionName]; ok {
			if err := json.Unmarshal(raw, &existing); err != nil {
				return nil, fmt.Errorf("read keymap section %s: %w", sectionName, err)
			}
			if existing == nil {
				existing = make(map[string]json.RawMessage)
			}
		}
		present := make(map[string]bool, len(existing))
		for name := range existing {
			present[strings.ToLower(name)] = true
		}
		for name, binding := range bindings {
			if present[strings.ToLower(name)] {
				continue
			}
			if missing[section] == nil {
				missing[section] = make(map[string]json.RawMessage)
			}
			missing[section][name] = binding
			existing[name] = binding
		}
		if write && len(missing[section]) > 0 {
			raw, err := json.Marshal(existing)
			if err != nil {
				return nil, err
			}
			current[sectionName] = raw
		}
	}
	if write && len(missing) > 0 {
		return missing, writeJSONAtomic(path, current)
	}
	return missing, nil
}

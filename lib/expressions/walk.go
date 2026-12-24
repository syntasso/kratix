package expressions

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// replaceExpressions returns a copy of a manifest in which every text is replaced with what replace gives
// for its parts. It carries on after a problem, and returns all of them with the field each is in.
func replaceExpressions(manifest map[string]any, replace func([]part) (any, error)) (map[string]any, error) {
	return replaceInMap("", manifest, replace)
}

func replaceInMap(path string, fields map[string]any, replace func([]part) (any, error)) (map[string]any, error) {
	replaced := make(map[string]any, len(fields))
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		literalKey, err := keyWithoutExpressions(key)
		if err != nil {
			errs = append(errs, inField(path, err))
			continue
		}
		fieldPath := key
		if path != "" {
			fieldPath = path + "." + key
		}
		replaced[literalKey], err = replaceInValue(fieldPath, fields[key], replace)
		errs = append(errs, err)
	}
	return replaced, errors.Join(errs...)
}

func replaceInValue(path string, value any, replace func([]part) (any, error)) (any, error) {
	switch typed := value.(type) {
	case string:
		parts, err := parse(typed)
		if err != nil {
			return nil, inField(path, err)
		}
		replaced, err := replace(parts)
		return replaced, inField(path, err)
	case []any:
		items := make([]any, len(typed))
		var errs []error
		for i, item := range typed {
			var err error
			items[i], err = replaceInValue(fmt.Sprintf("%s[%d]", path, i), item, replace)
			errs = append(errs, err)
		}
		return items, errors.Join(errs...)
	case map[string]any:
		return replaceInMap(path, typed, replace)
	default:
		return value, nil
	}
}

func keyWithoutExpressions(key string) (string, error) {
	parts, err := parse(key)
	if err != nil {
		return "", fmt.Errorf("key %w", err)
	}
	literalKey := ""
	for _, p := range parts {
		if p.expression != "" {
			return "", fmt.Errorf(`key "%s": expressions can only be used in values`, key)
		}
		literalKey += p.literal
	}
	return literalKey, nil
}

func inField(path string, err error) error {
	if err == nil || path == "" {
		return err
	}
	return fmt.Errorf("%s: %w", path, err)
}

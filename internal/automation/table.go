package automation

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/BurntSushi/toml"
)

// supportedVersion is the only value of the version key this package reads.
const supportedVersion = 1

// problemList collects the errors of one file, so that a person sees all of
// them at once and not only the first.
type problemList struct {
	file string
	errs []error
}

// add records one error. where names the task or workspace it is in and is
// empty for the top level of the file.
func (p *problemList) add(where string, err error) {
	if where != "" {
		err = fmt.Errorf("%s: %w", where, err)
	}
	p.errs = append(p.errs, fmt.Errorf("%s: %w", p.file, err))
}

// err returns all recorded errors joined, nil when there are none.
func (p *problemList) err() error {
	return errors.Join(p.errs...)
}

// table is one TOML table whose keys and values are checked while they are
// read. The getters report a value of a wrong type and return ok false; for a
// missing key they only return ok false, because checkKeys reports it.
type table struct {
	where    string
	values   map[string]any
	problems *problemList
}

// readFile parses a TOML file and checks its version key. The generic form is
// used instead of decoding into structs, because that stops at the first value
// of a wrong type.
func readFile(path string) (*table, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var values map[string]any
	if err := toml.Unmarshal(content, &values); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	top := &table{values: values, problems: &problemList{file: path}}
	if version, ok := top.integer("version"); ok && version != supportedVersion {
		top.report("version %d is not supported, only %d is", version, supportedVersion)
	}
	return top, nil
}

func (t *table) report(format string, args ...any) {
	t.problems.add(t.where, fmt.Errorf(format, args...))
}

// checkKeys reports every required key that is missing and every key that is
// neither required nor optional.
func (t *table) checkKeys(required, optional []string) {
	for _, key := range required {
		if _, found := t.values[key]; !found {
			t.report("missing key %q", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(t.values)) {
		if !slices.Contains(required, key) && !slices.Contains(optional, key) {
			t.report("unknown key %q", key)
		}
	}
}

// value returns the value of key as a T. wanted describes a T to the person
// who wrote the file.
func value[T any](t *table, key, wanted string) (result T, ok bool) {
	raw, found := t.values[key]
	if !found {
		return result, false
	}
	result, ok = raw.(T)
	if !ok {
		t.report("%s must be %s", key, wanted)
	}
	return result, ok
}

func (t *table) integer(key string) (int64, bool) {
	return value[int64](t, key, "a whole number")
}

// integerBetween returns a whole number from lowest to highest.
func (t *table) integerBetween(key string, lowest, highest int64) (int, bool) {
	number, ok := t.integer(key)
	if !ok {
		return 0, false
	}
	if number < lowest || number > highest {
		t.report("%s is %d, it must be from %d to %d", key, number, lowest, highest)
		return 0, false
	}
	return int(number), true
}

// text returns a text that is not empty.
func (t *table) text(key string) (string, bool) {
	text, ok := value[string](t, key, "a text in quotes")
	if ok && text == "" {
		t.report("%s must not be empty", key)
		return "", false
	}
	return text, ok
}

// texts returns a list with at least one text and no empty ones.
func (t *table) texts(key string) ([]string, bool) {
	const wanted = "a list of texts in quotes"
	items, ok := value[[]any](t, key, wanted)
	if !ok {
		return nil, false
	}
	if len(items) == 0 {
		t.report("%s must not be empty", key)
		return nil, false
	}
	texts := make([]string, 0, len(items))
	for _, item := range items {
		text, isText := item.(string)
		if !isText {
			t.report("%s must be %s", key, wanted)
			return nil, false
		}
		if text == "" {
			t.report("%s must not hold an empty text", key)
			return nil, false
		}
		texts = append(texts, text)
	}
	return texts, true
}

// duration returns a duration above zero.
func (t *table) duration(key string) (time.Duration, bool) {
	const wanted = `a duration such as "15s", "30m" or "1h30m"`
	text, ok := value[string](t, key, wanted)
	if !ok {
		return 0, false
	}
	duration, err := time.ParseDuration(text)
	if err != nil {
		t.report("%s is %q, it must be %s", key, text, wanted)
		return 0, false
	}
	if duration <= 0 {
		t.report("%s is %q, it must be above zero", key, text)
		return 0, false
	}
	return duration, true
}

// table returns the table under key. where names it in errors.
func (t *table) table(key, where string) (*table, bool) {
	values, ok := value[map[string]any](t, key, "a table")
	if !ok {
		return nil, false
	}
	return &table{where: where, values: values, problems: t.problems}, true
}

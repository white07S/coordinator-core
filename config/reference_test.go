package config

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The README's configuration reference lists every option of both files, and nothing else: the
// schema (these types' JSON keys) and the reference are checked against each other.
func TestReadmeReferenceMatchesTheSchema(t *testing.T) {
	readme, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		heading string
		schema  reflect.Type
	}{
		{"### The service's file", reflect.TypeOf(Config{})},
		{"### The runner's file", reflect.TypeOf(Runner{})},
	} {
		var want []string
		options(c.schema, "", &want)
		got := documented(t, string(readme), c.heading)
		for _, k := range want {
			if !slices.Contains(got, k) {
				t.Errorf("%s: the option %s is not in the README's reference", c.heading, k)
			}
		}
		for _, k := range got {
			if !slices.Contains(want, k) {
				t.Errorf("%s: the README documents %s, which the configuration does not have", c.heading, k)
			}
		}
	}
}

// options collects the settable keys of a configuration type: the JSON names of its fields (a
// field without a tag under its Go name, as the decoder accepts it), descending into nested
// objects; an entry of a list of objects is written "[]", of a map of objects ".<>.".
func options(t reflect.Type, prefix string, out *[]string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" || !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		key, ft := prefix+name, f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch {
		case ft == reflect.TypeOf(Duration{}):
			*out = append(*out, key)
		case ft.Kind() == reflect.Struct:
			options(ft, key+".", out)
		case ft.Kind() == reflect.Slice && elem(ft).Kind() == reflect.Struct:
			options(elem(ft), key+"[].", out)
		case ft.Kind() == reflect.Map && elem(ft).Kind() == reflect.Struct:
			options(elem(ft), key+".<>.", out)
		default:
			*out = append(*out, key)
		}
	}
}

// elem is a list's or a map's element type, through a pointer.
func elem(t reflect.Type) reflect.Type {
	e := t.Elem()
	for e.Kind() == reflect.Pointer {
		e = e.Elem()
	}
	return e
}

// documented reads the option names of the table under heading: the first column's code span,
// with a map's named entry (".<provider>.") written ".<>.". A key documented twice is an error.
func documented(t *testing.T, readme, heading string) []string {
	i := strings.Index(readme, heading+"\n")
	if i < 0 {
		t.Fatalf("the README has no %q", heading)
	}
	section := readme[i+len(heading):]
	if j := strings.Index(section, "\n#"); j >= 0 {
		section = section[:j]
	}
	var keys []string
	for _, m := range regexp.MustCompile("(?m)^\\| `([^`]+)` \\|").FindAllStringSubmatch(section, -1) {
		k := regexp.MustCompile(`\.<[a-z]+>\.`).ReplaceAllString(m[1], ".<>.")
		if slices.Contains(keys, k) {
			t.Errorf("%s: %s is documented twice", heading, m[1])
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		t.Fatalf("no options under %q", heading)
	}
	return keys
}

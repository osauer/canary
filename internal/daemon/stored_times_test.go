// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// The test stands here because the root links every owner of a stored kind.
//
// A time added to a stored document changes its bytes at every reading, and
// so saves it at every reading. Its author says here which it is: a time of
// reading, which may wait, or one that means something.
func TestEveryStoredTimeIsDecided(t *testing.T) {
	for kind, k := range corestore.StoredKinds() {
		if k.EveryCall {
			continue // no save of it waits
		}
		if k.Type == nil {
			t.Errorf("%s: its owner does not name its type; add var _ = corestore.StoredAs[T](kind) beside the kind", kind)
			continue
		}
		for _, problem := range undecidedTimes(k) {
			t.Errorf("%s (%v): %s", kind, k.Type, problem)
		}
	}
}

// stands says whether a path in times takes the field at path: the field
// itself, or the whole part it is in.
func stands(named, path string) bool { return named == path || strings.HasPrefix(path, named+".") }

func undecidedTimes(k corestore.StoredKind) []string {
	var out []string
	var paths, fields []string
	eachField(k.Type, "", nil, func(path string, isTime bool) {
		fields = append(fields, path)
		if isTime {
			paths = append(paths, path)
		}
	})
	for _, path := range paths {
		read := slices.ContainsFunc(k.Times, func(named string) bool { return stands(named, path) })
		if _, counts := k.Counts[path]; counts == read {
			out = append(out, path+" must be in either times or counts of its save rule")
		}
	}
	for _, named := range k.Times {
		// A time inside a text is named here too, and only a reader can tell.
		if !slices.ContainsFunc(fields, func(path string) bool { return stands(named, path) }) {
			out = append(out, named+" is in times and is no field of the type")
		}
	}
	for named, why := range k.Counts {
		if why == "" || !slices.Contains(paths, named) {
			out = append(out, named+" is in counts without a reason, or is no time of the type")
		}
	}
	slices.Sort(out)
	return out
}

// eachField visits the values in the JSON of doc by the path a save rule names
// them with, and says which are times. What the type does not show counts as
// one: a value of any type, or one that writes its own JSON. A struct that does is
// read by its fields all the same: those stored check themselves and then write
// them as they are.
func eachField(doc reflect.Type, at string, above []reflect.Type, visit func(path string, isTime bool)) {
	below := func(name string) string { return strings.TrimPrefix(at+"."+name, ".") }
	for doc.Kind() == reflect.Pointer {
		doc = doc.Elem()
	}
	if slices.Contains(above, doc) {
		return
	}
	above = append(slices.Clone(above), doc)
	switch {
	case doc == reflect.TypeFor[time.Time](), doc.Kind() == reflect.Interface, doc.Kind() != reflect.Struct && writesItself(doc):
		visit(at, true)
	case doc.Kind() == reflect.Map, doc.Kind() == reflect.Slice, doc.Kind() == reflect.Array:
		eachField(doc.Elem(), below("*"), above, visit)
	case doc.Kind() == reflect.Struct:
		for field := range doc.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			switch {
			case name == "-" || !field.IsExported() && !field.Anonymous:
			case name == "" && field.Anonymous:
				eachField(field.Type, at, above, visit)
			case name == "":
				eachField(field.Type, below(field.Name), above, visit)
			default:
				eachField(field.Type, below(name), above, visit)
			}
		}
	default:
		visit(at, false)
	}
}

func writesItself(doc reflect.Type) bool {
	return slices.ContainsFunc([]reflect.Type{doc, reflect.PointerTo(doc)}, func(t reflect.Type) bool {
		return t.Implements(reflect.TypeFor[json.Marshaler]()) || t.Implements(reflect.TypeFor[encoding.TextMarshaler]())
	})
}

func TestATimeOfAStoredTypeIsFoundWhereverItStands(t *testing.T) {
	type row struct {
		SeenAt *time.Time `json:"seen_at"`
		Next   []row      `json:"next"`
	}
	type Base struct {
		AsOf time.Time `json:"as_of"`
	}
	type document struct {
		Base
		Days    map[string][]row `json:"days"`
		Raw     json.RawMessage  `json:"raw"`
		Skipped time.Time        `json:"-"`
		Plain   time.Time
		Count   int `json:"count"`
	}
	want := []string{"as_of", "days.*.*.seen_at", "raw", "Plain"}
	var got []string
	eachField(reflect.TypeFor[document](), "", nil, func(path string, isTime bool) {
		if isTime {
			got = append(got, path)
		}
	})
	if !slices.Equal(got, want) {
		t.Fatalf("the times are %v, want %v", got, want)
	}
	k := corestore.StoredKind{Type: reflect.TypeFor[document](), Times: []string{"as_of"}, Counts: map[string]string{
		"days": "a test", "raw": "a test", "Plain": "a test"}}
	if got := undecidedTimes(k); len(got) != 2 || !strings.HasPrefix(got[0], "days is") || !strings.HasPrefix(got[1], "days.*.*.seen_at must") {
		t.Fatalf("a path stands for itself and not for what is below it: %v", got)
	}
}

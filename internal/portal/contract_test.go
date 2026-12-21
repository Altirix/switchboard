package portal

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/authz"
	"github.com/Altirix/switchboard/internal/gateway"
)

// The hub and its peers run the same binary, and the hub renders the peers' pages (docs/design.md, section 12.7).
// This test pins the JSON shape of each type that goes between them, so that a change of the wire is a change of
// testdata/contract.txt that a reviewer sees. Run go test ./internal/portal -run TestTheWireContract -update after a
// change on purpose.

var update = flag.Bool("update", false, "write testdata/contract.txt")

// wireTypes are the types that the hub and a peer send each other, by what carries them.
func wireTypes() map[string]any {
	out := map[string]any{
		"GET /api/v1/version":        VersionInfo{},
		"GET /api/v1/host":           HostInfo{},
		"POST /api/v1/projects (in)": gateway.Project{},
		"POST /api/v1/projects":      ProjectCreated{},
		"PUT /api/v1/scopes/held":    map[string][]string{},
		"error":                      map[string]string{},
		"page":                       pageData{},
		"scope":                      authz.Issued{},
	}
	for name, newData := range pageTypes {
		out["page "+name] = newData()
	}
	return out
}

// shape writes the JSON shape of t: each field by its JSON name, with its own shape. A type seen before on the path
// is named only.
func shape(b *strings.Builder, t reflect.Type, indent string, seen []reflect.Type) {
	switch {
	case t == reflect.TypeFor[time.Time]():
		b.WriteString("time")
		return
	case t == reflect.TypeFor[json.RawMessage]():
		b.WriteString("raw")
		return
	case slices.Contains(seen, t):
		b.WriteString(t.String())
		return
	}
	switch t.Kind() {
	case reflect.Pointer:
		b.WriteString("?")
		shape(b, t.Elem(), indent, seen)
	case reflect.Slice, reflect.Array:
		b.WriteString("[]")
		shape(b, t.Elem(), indent, seen)
	case reflect.Map:
		b.WriteString("map[" + t.Key().String() + "]")
		shape(b, t.Elem(), indent, seen)
	case reflect.Struct:
		b.WriteString("{\n")
		fields(b, t, indent+"  ", append(seen, t))
		b.WriteString(indent + "}")
	case reflect.Interface:
		b.WriteString("any")
	default:
		b.WriteString(t.Kind().String())
	}
}

// fields writes the JSON fields of a struct, those of embedded structs in place.
func fields(b *strings.Builder, t reflect.Type, indent string, seen []reflect.Type) {
	for i := range t.NumField() {
		f := t.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case !f.IsExported() && !f.Anonymous || name == "-":
			continue
		case f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct:
			fields(b, f.Type, indent, seen)
			continue
		}
		fmt.Fprintf(b, "%s%s", indent, cmp.Or(name, f.Name))
		if opts != "" {
			b.WriteString(" (" + opts + ")")
		}
		b.WriteString(": ")
		shape(b, f.Type, indent, seen)
		b.WriteString("\n")
	}
}

func TestTheWireContract(t *testing.T) {
	t.Parallel()
	types := wireTypes()
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(types)) {
		b.WriteString("## " + name + "\n")
		shape(&b, reflect.TypeOf(types[name]), "", nil)
		b.WriteString("\n\n")
	}
	const path = "testdata/contract.txt"
	if *update {
		if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("the wire between the hub and a peer changed. If it is on purpose, run the test with -update and review %s", path)
	}
}

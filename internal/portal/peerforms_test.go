package portal

import (
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

// fill puts the text for its field in every text of v, true in every flag, 1 in every number, and one entry in every list and map.
// So a page made of it shows each part that a peer can make it show.
func fill(v reflect.Value, text func(field string) string, field string, depth int) {
	if !v.CanSet() && v.Kind() != reflect.Struct || depth > 12 || v.Type() == reflect.TypeFor[time.Time]() {
		return
	}
	if v.Type() == reflect.TypeFor[json.RawMessage]() {
		v.SetBytes([]byte(`{}`))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(text(field))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), text, field, depth+1)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), text, field, depth+1)
	case reflect.Map:
		key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(key, text, field, depth+1)
		fill(value, text, field, depth+1)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, value)
	case reflect.Struct:
		for i := range v.NumField() {
			fill(v.Field(i), text, v.Type().Field(i).Name, depth+1)
		}
	default:
	}
}

// filledPeer gives a hub with the peer rea. It answers with the page of the query, with a text for each field.
func filledPeer(t *testing.T, text func(way, field string) string) *env {
	t.Helper()
	return fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
		name, way := r.URL.Query().Get("page"), r.URL.Query().Get("way")
		newData, ok := pageTypes[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		data := newData()
		fill(reflect.ValueOf(data).Elem(), func(field string) string { return text(way, field) }, "", 0)
		raw, err := json.Marshal(data)
		if err != nil {
			t.Error(err)
		}
		page, err := json.Marshal(pageData{Status: http.StatusOK, Name: name, Title: "x", Host: "local", Data: raw})
		if err != nil {
			t.Error(err)
		}
		hostileAnswer(pageType, string(page))(w, r)
	})
}

var linkRE = regexp.MustCompile(` (href|action|formaction|src|data-upload)="(/[^"]*)"`)

// The test takes the pages from pageTypes, so a new page is in it with no more work.
func TestEachAddressOnAPeersPageIsOfThatPeer(t *testing.T) {
	t.Parallel()
	hub := filledPeer(t, func(_, field string) string {
		switch field {
		case "Host", "Hosts":
			return "rea"
		case "URL":
			return "/rea/a-display"
		}
		return "a-good-name"
	})
	// These pages are the hub's own, and a peer's page may link to them.
	hubs := regexp.MustCompile(`^/($|static/|sessions\b|scopes/)`)
	for name := range pageTypes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := hub.do(http.MethodGet, "/rea/kinds?page="+name, nil, nil)

			if got.StatusCode != http.StatusOK {
				t.Fatalf("the page = %d %s", got.StatusCode, got.Body)
			}
			_, main, _ := strings.Cut(got.Body, "<main")
			for _, m := range linkRE.FindAllStringSubmatch(main, -1) {
				if !strings.HasPrefix(m[2], "/rea/") && (m[1] != "href" || !hubs.MatchString(m[2])) {
					t.Errorf("the page has%s", m[0])
				}
			}
		})
	}
}

func TestNoNameOfAPeerLeadsAnActionToAnotherHost(t *testing.T) {
	t.Parallel()
	browser := &url.URL{Scheme: "https", Host: "portal.example", Path: "/rea/kinds"}
	ways := map[string]string{
		"dots": "../../../../../../local/x", "backslashes": `..\..\..\..\..\..\local\x`, "path": "/local/x",
		"escaped-dots": "%2e%2e/%2e%2e/%2e%2e/%2e%2e/%2e%2e/local", "tabs": ".\t./.\t./.\t./.\t./.\t./local",
	}
	hub := filledPeer(t, func(way, _ string) string { return ways[way] })
	for name := range pageTypes {
		for way := range ways {
			t.Run(name+" with "+way, func(t *testing.T) {
				t.Parallel()

				got := hub.do(http.MethodGet, "/rea/kinds?page="+name+"&way="+way, nil, nil)

				_, main, _ := strings.Cut(got.Body, "<main")
				for _, m := range linkRE.FindAllStringSubmatch(main, -1) {
					// A browser drops a tab, and reads a backslash as a slash.
					addr := strings.NewReplacer("\t", "", "&#9;", "", `\`, "/").Replace(html.UnescapeString(m[2]))
					to, err := browser.Parse(addr)
					if m[1] != "href" && (err != nil || to.Host != browser.Host || !strings.HasPrefix(path.Clean(to.Path), "/rea/")) {
						t.Errorf("the page has%s, which leads to %v, %v", m[0], to, err)
					}
				}
			})
		}
	}
}

func TestOnlyAFrameOrAnImageOfAPeersPageMayNameAnotherSite(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ attr, addr, want string }{
		"a form of the peer":              {"action", "/rea/kinds", ""},
		"a form of another site":          {"action", "https://other.example/rea/x", "https://other.example/rea/x"},
		"a button for another site":       {"formaction", "https://other.example/rea/x", "https://other.example/rea/x"},
		"a form of a site with no scheme": {"action", "//other.example/rea/x", "//other.example/rea/x"},
		"a frame of another site":         {"src", "https://other.example/x", ""},
		"a frame of another host":         {"src", "/local/x", "/local/x"},
		"a frame with no valid address":   {"src", "/rea/%zz", "/rea/%zz"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := awayFrom("rea", []byte(`<main><p `+c.attr+`="`+c.addr+`"></p></main>`))

			if got != c.want {
				t.Errorf("awayFrom = %q, want %q", got, c.want)
			}
		})
	}
}

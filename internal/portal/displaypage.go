package portal

import (
	"bytes"
	"crypto/sha256"
	_ "embed" // displaysocket.js
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/Altirix/switchboard/internal/guard"
)

// This file makes the page of a display one document. The page runs in a sandbox with an origin of its own, as it
// reads the bytes of a hostile session (docs/design.md, section 12.6). A browser sends no sign-in cookie for the files
// that such a page loads, so the edge would refuse each one. So the portal puts the scripts, styles, images and sounds
// of view.web in the page itself, and the page loads nothing.

// The largest file of view.web that goes in a display's page, and the most of all files.
const (
	maxDisplayFile = 1 << 20
	maxDisplayPage = 8 << 20
)

// displaySocket is the script that takes the place of WebSocket in the page.
//
//go:embed displaysocket.js
var displaySocketScript string

var (
	errDisplayPage = errors.New("the display's page is too large")

	// scriptTag finds the scripts of a page, with their attributes and their text.
	scriptTag   = regexp.MustCompile(`(?is)<script\b([^>]*)>(.*?)</script\s*>`)
	sourceAttr  = regexp.MustCompile(`(?i)\ssrc\s*=\s*["']([^"']+)["']`)
	moduleAttr  = regexp.MustCompile(`(?i)\btype\s*=\s*["']?module\b`)
	linkTag     = regexp.MustCompile(`(?i)<link\b[^>]*>`)
	stylesheet  = regexp.MustCompile(`(?i)\brel\s*=\s*["']?stylesheet\b`)
	linkAddress = regexp.MustCompile(`(?i)\shref\s*=\s*["']([^"']+)["']`)
	cssAddress  = regexp.MustCompile(`url\(\s*["']?([^"')]+)["']?\s*\)`)
	// importPath finds the relative path of a static or dynamic import, or of an export from another module.
	importPath = regexp.MustCompile(`(\bfrom\s*|\bimport\s*\(?\s*)(["'])(\.{1,2}/[^"'\n]+)["']`)
)

// displayDoc makes one document of a page of dir. The first problem of a file that the page needs stays in err.
type displayDoc struct {
	dir  *os.Root
	size int
	// modules holds each module that the page imports, by its name in the import map.
	modules map[string]string
	err     error
}

// displayPageOf reads the page name of dir and gives it as one document, with the Content-Security-Policy that lets
// it run its own scripts only.
func displayPageOf(dir *os.Root, name string) (page []byte, csp string, err error) {
	d := &displayDoc{dir: dir, modules: map[string]string{}}
	src := d.read(name)
	var body bytes.Buffer
	var scripts []string
	at := 0
	head := -1
	for _, m := range scriptTag.FindAllSubmatchIndex(src, -1) {
		body.Write(d.markup(src[at:m[0]], path.Dir(name)))
		if head < 0 {
			head = body.Len()
		}
		attrs, text := src[m[2]:m[3]], d.script(src[m[2]:m[3]], src[m[4]:m[5]], path.Dir(name))
		kind := ""
		if moduleAttr.Match(attrs) {
			kind = ` type="module"`
		}
		body.WriteString("<script" + kind + ">" + text + "</script>")
		scripts = append(scripts, text)
		at = m[1]
	}
	body.Write(d.markup(src[at:], path.Dir(name)))
	if d.err != nil {
		return nil, "", d.err
	}
	if head < 0 {
		return body.Bytes(), displayCSP(nil), nil
	}
	imports, err := json.Marshal(map[string]any{"imports": d.modules})
	if err != nil {
		return nil, "", err
	}
	// The socket and the import map come before the first script of the page.
	first := "<script>" + displaySocketScript + `</script><script type="importmap">` + string(imports) + "</script>"
	page = append(append(append([]byte{}, body.Bytes()[:head]...), first...), body.Bytes()[head:]...)
	return page, displayCSP(append(scripts, displaySocketScript, string(imports))), nil
}

// displayCSP is the Content-Security-Policy of a display's page. The sandbox gives the page an origin of its own, also
// when it is not in a frame: it has no part in the portal's site or sign-in. It runs the given scripts and the
// modules in its import map, and connects to nothing. Only the portal's own pages may frame it.
func displayCSP(scripts []string) string {
	var hashes strings.Builder
	for _, s := range scripts {
		sum := sha256.Sum256([]byte(s))
		hashes.WriteString("'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "' ")
	}
	return "sandbox allow-scripts allow-forms; default-src 'none'; script-src " + hashes.String() + "data:; " +
		"style-src 'unsafe-inline'; img-src data: blob:; media-src data:; font-src data:; " +
		"frame-ancestors 'self'; form-action 'none'; base-uri 'none'"
}

// fail keeps the first problem.
func (d *displayDoc) fail(err error) {
	if d.err == nil {
		d.err = err
	}
}

// read reads a file that the page needs. A folder, a link out of dir and a missing file are problems.
func (d *displayDoc) read(name string) []byte {
	f, err := d.dir.Open(path.Clean(name))
	if err != nil {
		d.fail(err)
		return nil
	}
	defer func() { _ = f.Close() }()
	b, err := guard.ReadAll(f, maxDisplayFile)
	if errors.Is(err, guard.ErrTooLarge) {
		err = errDisplayPage
	}
	d.size += len(b)
	if err == nil && d.size > maxDisplayPage {
		err = errDisplayPage
	}
	if err != nil {
		d.fail(err)
		return nil
	}
	return b
}

// dataURL gives a file as an address that holds it.
func dataURL(ctype string, b []byte) string {
	return "data:" + ctype + ";base64," + base64.StdEncoding.EncodeToString(b)
}

// file gives a file of an address in dir as a data address. An address that is not a relative path stays: the policy
// of the page loads none.
func (d *displayDoc) file(dir, address string) string {
	if strings.ContainsAny(address, ":#") || strings.HasPrefix(address, "/") {
		return address
	}
	ctype := mime.TypeByExtension(path.Ext(address))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	return dataURL(ctype, d.read(path.Join(dir, address)))
}

// markup puts the styles, images and sounds of a part of the page without scripts in it. Another link, such as an
// icon, goes: a page in a frame shows none.
func (d *displayDoc) markup(b []byte, dir string) []byte {
	b = linkTag.ReplaceAllFunc(b, func(tag []byte) []byte {
		href := linkAddress.FindSubmatch(tag)
		if href == nil || !stylesheet.Match(tag) {
			return nil
		}
		return []byte("<style>" + d.style(path.Join(dir, string(href[1]))) + "</style>")
	})
	return sourceAttr.ReplaceAllFunc(b, func(attr []byte) []byte {
		return []byte(` src="` + d.file(dir, string(sourceAttr.FindSubmatch(attr)[1])) + `"`)
	})
}

// style gives a stylesheet with its images and fonts in it.
func (d *displayDoc) style(name string) string {
	css := cssAddress.ReplaceAllStringFunc(string(d.read(name)), func(u string) string {
		return `url("` + d.file(path.Dir(name), cssAddress.FindStringSubmatch(u)[1]) + `")`
	})
	return strings.ReplaceAll(css, "</", `<\/`)
}

// script gives the text of a script of the page, from its file when it has one.
func (d *displayDoc) script(attrs, text []byte, dir string) string {
	src := sourceAttr.FindSubmatch(attrs)
	switch {
	case src != nil && moduleAttr.Match(attrs):
		return `import "` + d.module(path.Join(dir, string(src[1]))) + `";`
	case src != nil:
		return strings.ReplaceAll(string(d.read(path.Join(dir, string(src[1])))), "</script", `<\/script`)
	case moduleAttr.Match(attrs):
		return d.imports(text, dir)
	}
	return string(text)
}

// module puts a module and all that it imports in the import map, and gives its name there.
func (d *displayDoc) module(name string) string {
	key := "display:/" + name
	if _, ok := d.modules[key]; !ok && d.err == nil {
		d.modules[key] = "" // Modules may import each other.
		d.modules[key] = dataURL("text/javascript", []byte(d.imports(d.read(name), path.Dir(name))))
	}
	return key
}

// imports gives a module's text with each relative import as a name of the import map: a module at a data address
// has no folder that a relative path could start from.
func (d *displayDoc) imports(text []byte, dir string) string {
	return importPath.ReplaceAllStringFunc(string(text), func(s string) string {
		m := importPath.FindStringSubmatch(s)
		return m[1] + `"` + d.module(path.Join(dir, m[3])) + `"`
	})
}

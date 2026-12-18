package portal

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"time"
)

// This file serves the portal's own files: styles, script, icons and fonts (docs/portal.md, section 9). They are in
// the binary, so a gateway without internet access still shows the portal in its own fonts.

//go:embed static/*
var staticFS embed.FS

// staticTypes are the types of the portal's files that the mime package does not know on every system.
var staticTypes = map[string]string{
	".woff2": "font/woff2",
	".txt":   "text/plain; charset=utf-8",
	".md":    "text/markdown; charset=utf-8",
}

// staticFile is one file of staticFS, with its type and its entity tag.
type staticFile struct {
	body        []byte
	contentType string
	etag        string
}

// staticFiles holds each file of staticFS by its path under static/.
var staticFiles = loadStatic(staticFS, "static")

// loadStatic reads each file under root once and gives it a tag from its content. The tag lets a browser keep a
// font and ask only if it changed: no-cache alone would fetch it again on each page.
func loadStatic(fsys fs.FS, root string) map[string]staticFile {
	files := map[string]staticFile{}
	_ = fs.WalkDir(fsys, root, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		ext := path.Ext(name)
		ctype, ok := staticTypes[ext]
		if !ok {
			ctype = mime.TypeByExtension(ext)
		}
		sum := sha256.Sum256(b)
		rel := name[len(root)+1:]
		files[rel] = staticFile{body: b, contentType: ctype, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
		return nil
	})
	return files
}

// static serves a file of staticFS. A request with the file's tag gets 304 Not Modified.
func (p *Portal) static(w http.ResponseWriter, r *http.Request) {
	f, ok := staticFiles[r.PathValue("file")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", f.contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", f.etag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.body))
}

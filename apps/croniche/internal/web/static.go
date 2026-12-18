package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"net/http"
	"path"
)

//go:embed static/app.css static/app.js static/*.woff2 static/favicon.svg
var staticFS embed.FS

var contentTypes = map[string]string{
	".css":   "text/css; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".woff2": "font/woff2",
	".svg":   "image/svg+xml",
}

// staticFiles maps each public URL path to the file content and its hash.
var staticFiles = func() map[string]staticFile {
	files := map[string]staticFile{}
	entries, err := staticFS.ReadDir("static")
	if err != nil {
		panic(err)
	}
	for _, e := range entries {
		b, err := staticFS.ReadFile("static/" + e.Name())
		if err != nil {
			panic(err)
		}
		sum := sha256.Sum256(b)
		files["/static/"+e.Name()] = staticFile{body: b, hash: hex.EncodeToString(sum[:4]), ctype: contentTypes[path.Ext(e.Name())]}
	}
	return files
}()

type staticFile struct {
	body        []byte
	hash, ctype string
}

// isStatic reports whether the request is a read of an embedded file. The path
// is matched as sent, never cleaned, so nothing else becomes public.
func isStatic(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	_, ok := staticFiles[r.URL.Path]
	return ok
}

func serveStatic(w http.ResponseWriter, r *http.Request) {
	f, ok := staticFiles[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", f.ctype)
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(f.body)
}

// asset is the URL of a static file with a content hash, so a changed file is refetched.
func asset(name string) string {
	f, ok := staticFiles["/static/"+name]
	if !ok {
		panic("unknown static asset " + name)
	}
	return "/static/" + name + "?v=" + f.hash
}

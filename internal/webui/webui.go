// Package webui embeds the kubes-aura web UI into the control plane binary.
//
// The built UI is copied into dist/ by `make ui` (or the Docker build and CI)
// before compiling. Only dist/.gitkeep is tracked, so a plain `go build` still
// works and the binary then reports that the UI is not bundled.
package webui

import (
	"bytes"
	"embed"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"

	"github.com/gin-gonic/gin"
)

//go:embed all:dist
var embedded embed.FS

// Assets returns the embedded UI files rooted at the dist directory.
func Assets() fs.FS {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil {
		// Unreachable: dist is embedded at compile time.
		panic(err)
	}
	return sub
}

// Available reports whether a built UI is bundled in assets.
func Available(assets fs.FS) bool {
	info, err := fs.Stat(assets, indexFile)
	return err == nil && !info.IsDir()
}

// IsAPIPath reports whether a request path belongs to the control plane's own
// endpoints rather than to the UI.
func IsAPIPath(p string) bool {
	for _, root := range []string{"/api", "/health", "/ready", "/install.sh", "/download"} {
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
	}
	return false
}

const (
	indexFile     = "index.html"
	errNotFound   = "Not Found"
	errInternal   = "Internal Server Error"
	immutableDirs = "assets/"
)

// Handler serves the UI for any route the API does not handle. Real files are
// served as-is; every other path falls back to index.html so client-side
// routes work on reload. API paths that match nothing still get a JSON 404.
func Handler(assets fs.FS) gin.HandlerFunc {
	available := Available(assets)
	// Request paths are only ever matched against this list of known files;
	// the text of a request is never used to open anything.
	known := map[string]string{}
	if available {
		_ = fs.WalkDir(assets, ".", func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				known[p] = p
			}
			return nil
		})
	}
	return func(c *gin.Context) {
		p := c.Request.URL.Path
		if IsAPIPath(p) || (c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead) {
			c.JSON(http.StatusNotFound, gin.H{"error": errNotFound, "message": "no such route"})
			return
		}
		if !available {
			c.Data(http.StatusNotFound, "text/plain; charset=utf-8",
				[]byte("The web UI is not bundled in this build. Run 'make ui' and rebuild, or use the API directly.\n"))
			return
		}
		name, ok := resolve(known, p)
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": errNotFound, "message": "no such file"})
			return
		}
		setCacheHeader(c, name)
		serveFile(c, assets, name)
	}
}

// resolve maps a request path to a known embedded file. A missing file with an
// extension is a real miss (a stale asset reference); anything else is a
// client-side route and gets the app shell.
func resolve(known map[string]string, requestPath string) (string, bool) {
	name := strings.TrimPrefix(path.Clean("/"+requestPath), "/")
	if name == "" {
		name = indexFile
	}
	if file, ok := known[name]; ok {
		return file, true
	}
	if path.Ext(name) != "" {
		return "", false
	}
	file, ok := known[indexFile]
	return file, ok
}

func setCacheHeader(c *gin.Context, name string) {
	switch {
	case name == indexFile:
		// The shell must always be revalidated so a new build is picked up.
		c.Header("Cache-Control", "no-cache")
	case strings.HasPrefix(name, immutableDirs):
		// Vite fingerprints these filenames.
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
	}
}

// serveFile writes name from assets. It uses ServeContent, which unlike
// FileFromFS never redirects index.html to "./".
func serveFile(c *gin.Context, assets fs.FS, name string) {
	f, err := assets.Open(name)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": errNotFound, "message": "no such file"})
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": errInternal, "message": "could not read file"})
		return
	}
	rs, ok := f.(io.ReadSeeker)
	if !ok {
		data, err := io.ReadAll(f)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": errInternal, "message": "could not read file"})
			return
		}
		rs = bytes.NewReader(data)
	}
	http.ServeContent(c.Writer, c.Request, name, info.ModTime(), rs)
}

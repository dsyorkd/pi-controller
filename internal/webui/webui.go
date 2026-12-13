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
	info, err := fs.Stat(assets, "index.html")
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
			c.JSON(http.StatusNotFound, gin.H{"error": "Not Found", "message": "no such route"})
			return
		}
		if !available {
			c.Data(http.StatusNotFound, "text/plain; charset=utf-8",
				[]byte("The web UI is not bundled in this build. Run 'make ui' and rebuild, or use the API directly.\n"))
			return
		}

		name := strings.TrimPrefix(path.Clean("/"+p), "/")
		if name == "" {
			name = "index.html"
		}
		file, ok := known[name]
		if !ok {
			// A missing file with an extension is a real 404 (a stale asset
			// reference); anything else is a client-side route.
			if path.Ext(name) != "" {
				c.JSON(http.StatusNotFound, gin.H{"error": "Not Found", "message": "no such file"})
				return
			}
			file = known["index.html"]
		}
		name = file
		if name == "index.html" {
			// The shell must always be revalidated so a new build is picked up.
			c.Header("Cache-Control", "no-cache")
		} else if strings.HasPrefix(name, "assets/") {
			// Vite fingerprints these filenames.
			c.Header("Cache-Control", "public, max-age=31536000, immutable")
		}
		f, err := assets.Open(name)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Not Found", "message": "no such file"})
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal Server Error", "message": "could not read file"})
			return
		}
		// ServeContent, unlike FileFromFS, never redirects index.html to "./".
		if rs, ok := f.(io.ReadSeeker); ok {
			http.ServeContent(c.Writer, c.Request, name, info.ModTime(), rs)
			return
		}
		data, err := io.ReadAll(f)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal Server Error", "message": "could not read file"})
			return
		}
		http.ServeContent(c.Writer, c.Request, name, info.ModTime(), bytes.NewReader(data))
	}
}

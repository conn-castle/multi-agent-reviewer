package management

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// The checked-in bundle is built from website/components/dashboard. Keeping it
// embedded makes the customer application independent of the public website.
//
//go:embed assets/dashboard.js assets/dashboard.css assets/sign-in.js assets/github.svg assets/providers/*
var workspaceAssets embed.FS

//go:embed workspace_shell.html
var workspaceShellHTML string

var workspaceVersion = func() string {
	h := sha256.New()
	for _, name := range []string{"assets/dashboard.js", "assets/dashboard.css", "assets/sign-in.js"} {
		data, err := workspaceAssets.ReadFile(name)
		if err != nil {
			panic(err)
		}
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}()

var workspaceTemplate = template.Must(template.Must(pageTemplate.Clone()).New("workspace-shell").Parse(workspaceShellHTML))

func serveWorkspaceAsset(w http.ResponseWriter, r *http.Request) bool {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name != "assets/dashboard.js" && name != "assets/dashboard.css" && name != "assets/sign-in.js" && name != "assets/github.svg" && !strings.HasPrefix(name, "assets/providers/") {
		return false
	}
	if !fs.ValidPath(name) || r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method or asset path not allowed.", http.StatusMethodNotAllowed)
		return true
	}
	data, err := workspaceAssets.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	types := map[string]string{".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml", ".webp": "image/webp"}
	w.Header().Set("Content-Type", types[path.Ext(name)])
	if r.URL.Query().Get("v") == workspaceVersion {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, path.Base(name), time.Time{}, bytes.NewReader(data))
	return true
}

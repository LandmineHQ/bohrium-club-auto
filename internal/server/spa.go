package server

import (
	"io/fs"
	"net/http"
	"strings"
)

func spaHandler(embedded fs.FS) http.Handler {
	distFS, err := fs.Sub(embedded, "dist")
	if err != nil {
		return unbuiltSPAHandler()
	}
	indexBytes, err := fs.ReadFile(distFS, "index.html")
	if err != nil || len(indexBytes) == 0 {
		return unbuiltSPAHandler()
	}
	fileServer := http.FileServer(http.FS(distFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqPath := strings.TrimPrefix(r.URL.Path, "/")
		if reqPath != "" {
			if f, err := distFS.Open(reqPath); err == nil {
				stat, statErr := f.Stat()
				_ = f.Close()
				if statErr == nil && !stat.IsDir() {
					if strings.HasPrefix(reqPath, "assets/") {
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					}
					fileServer.ServeHTTP(w, r)
					return
				}
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(indexBytes)
		}
	})
}

func unbuiltSPAHandler() http.Handler {
	const fallbackHTML = `<!doctype html><html lang="zh-CN"><head><meta charset="UTF-8" /><title>Bohrium Club Auto</title></head><body style="font-family:system-ui,sans-serif;padding:32px;max-width:640px;margin:0 auto;"><h1>Bohrium Club Auto</h1><p>前端尚未构建，请先在项目根目录执行 <code>npm ci --prefix web &amp;&amp; npm run build --prefix web</code> 后重新编译 Go 二进制。</p></body></html>`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(fallbackHTML))
		}
	})
}

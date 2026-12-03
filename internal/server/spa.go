package server

import (
	"io/fs"
	"log"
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
	log.Printf("[spa] web/dist is unavailable; serving placeholder page (build with: npm ci --prefix web && npm run build --prefix web)")
	const fallbackHTML = `<!doctype html><html lang="zh-CN"><head><meta charset="UTF-8" /><meta name="robots" content="noindex, nofollow" /><title>控制台</title></head><body style="font-family:system-ui,sans-serif;padding:32px;max-width:640px;margin:0 auto;"><h1>控制台</h1><p>页面资源尚未就绪，请稍后重试。</p></body></html>`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(fallbackHTML))
		}
	})
}

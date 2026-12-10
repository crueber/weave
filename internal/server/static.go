package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

type staticAsset struct {
	raw   []byte
	gz    []byte
	etag  string
	ctype string
}

var compressibleStaticExt = map[string]bool{
	".js":   true,
	".mjs":  true,
	".css":  true,
	".svg":  true,
	".json": true,
	".html": true,
	".txt":  true,
	".xml":  true,
	".map":  true,
}

func newStaticHandler(fsys fs.FS) http.Handler {
	assets := map[string]staticAsset{}
	_ = fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		raw, rerr := fs.ReadFile(fsys, name)
		if rerr != nil {
			return nil
		}
		sum := sha256.Sum256(raw)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		ctype := mime.TypeByExtension(path.Ext(name))
		if ctype == "" {
			ctype = http.DetectContentType(raw)
		}
		var gz []byte
		if compressibleStaticExt[strings.ToLower(path.Ext(name))] && len(raw) > 0 {
			var buf bytes.Buffer
			if zw, zerr := gzip.NewWriterLevel(&buf, gzip.BestCompression); zerr == nil {
				_, _ = zw.Write(raw)
				_ = zw.Close()
				if buf.Len() < len(raw) {
					gz = buf.Bytes()
				}
			}
		}
		assets[path.Clean(name)] = staticAsset{raw: raw, gz: gz, etag: etag, ctype: ctype}
		return nil
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		rel := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		a, ok := assets[rel]
		if !ok || rel == "" {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Cache-Control", "public, no-cache")
		h.Set("ETag", a.etag)
		h.Set("Content-Type", a.ctype)
		if len(a.gz) > 0 {
			addVary(h, "Accept-Encoding")
		}
		if etagMatches(r.Header.Get("If-None-Match"), a.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		body := a.raw
		if len(a.gz) > 0 && acceptsGzip(r) {
			h.Set("Content-Encoding", "gzip")
			body = a.gz
		}
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	})
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		name, params, hasSemi := strings.Cut(part, ";")
		if strings.TrimSpace(name) != "gzip" {
			continue
		}
		if hasSemi {
			// Skip gzip;q=0 / gzip;q=0.0
			for _, p := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.TrimSpace(k) == "q" {
					if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
						return false
					}
				}
			}
		}
		return true
	}
	return false
}

func addVary(h http.Header, val string) {
	for _, existing := range h.Values("Vary") {
		for _, tok := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), val) {
				return
			}
		}
	}
	h.Add("Vary", val)
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
		return w
	},
}

// gzipMiddleware compresses dynamic text/JSON/HTML/SVG responses when the client accepts gzip,
// skipping static files, SSE streams, auth/OAuth/backup paths, and any Cache-Control: no-store
// responses (BREACH protection).
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if r.Method == http.MethodHead ||
			!acceptsGzip(r) ||
			r.Header.Get("Upgrade") != "" ||
			strings.HasPrefix(p, "/static/") ||
			strings.HasPrefix(p, "/auth/") ||
			strings.HasPrefix(p, "/oauth/") ||
			strings.HasPrefix(p, "/admin/backup") ||
			p == "/events" ||
			strings.HasSuffix(p, "/events") {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{w: w}
		defer gw.close()
		next.ServeHTTP(gw, r)
	})
}

type gzipResponseWriter struct {
	w        http.ResponseWriter
	decided  bool
	compress bool
	gz       *gzip.Writer
}

func (gw *gzipResponseWriter) Header() http.Header { return gw.w.Header() }

func (gw *gzipResponseWriter) WriteHeader(code int) {
	if gw.decided {
		return
	}
	gw.decide(code, nil)
	gw.w.WriteHeader(code)
}

func (gw *gzipResponseWriter) Write(b []byte) (int, error) {
	if !gw.decided {
		gw.decide(http.StatusOK, b)
		gw.w.WriteHeader(http.StatusOK)
	}
	if gw.compress {
		return gw.gz.Write(b)
	}
	return gw.w.Write(b)
}

func (gw *gzipResponseWriter) Flush() {
	if gw.compress && gw.gz != nil {
		_ = gw.gz.Flush()
	}
	if f, ok := gw.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (gw *gzipResponseWriter) Unwrap() http.ResponseWriter { return gw.w }

func (gw *gzipResponseWriter) decide(code int, firstChunk []byte) {
	gw.decided = true
	h := gw.w.Header()
	if !shouldCompressDynamic(code, h, firstChunk) {
		return
	}
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	addVary(h, "Accept-Encoding")
	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(gw.w)
	gw.gz = zw
	gw.compress = true
}

func (gw *gzipResponseWriter) close() {
	if gw.gz != nil {
		_ = gw.gz.Close()
		gzipWriterPool.Put(gw.gz)
		gw.gz = nil
	}
}

func shouldCompressDynamic(code int, h http.Header, firstChunk []byte) bool {
	if code < 200 || code == http.StatusNoContent || code == http.StatusNotModified {
		return false
	}
	if h.Get("Content-Encoding") != "" {
		return false
	}
	for _, cc := range h.Values("Cache-Control") {
		for _, tok := range strings.Split(cc, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "no-store") {
				return false
			}
		}
	}
	ct := h.Get("Content-Type")
	if ct == "" && len(firstChunk) > 0 {
		ct = http.DetectContentType(firstChunk)
	}
	ct = strings.ToLower(strings.TrimSpace(ct))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	if ct == "" || ct == "text/event-stream" {
		return false
	}
	return strings.HasPrefix(ct, "text/") ||
		ct == "application/json" ||
		ct == "application/javascript" ||
		ct == "application/xml" ||
		ct == "image/svg+xml" ||
		strings.HasSuffix(ct, "+json") ||
		strings.HasSuffix(ct, "+xml")
}

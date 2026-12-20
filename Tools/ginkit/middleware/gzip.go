package middleware

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

type gzipResponseWriter struct {
	gin.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	shouldGzip  bool
}

func isCompressibleContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	return strings.HasPrefix(ct, "text/") ||
		ct == "application/json" ||
		ct == "application/javascript" ||
		ct == "application/x-javascript" ||
		ct == "application/xml" ||
		ct == "image/svg+xml"
}

func (g *gzipResponseWriter) decide(status int, sample []byte) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true

	h := g.ResponseWriter.Header()
	// 已有编码（如预压缩的 .json.gz）、无响应体状态码或非文本类型均跳过压缩
	if h.Get("Content-Encoding") != "" ||
		status == http.StatusNoContent ||
		status == http.StatusNotModified ||
		(status >= 100 && status < 200) {
		g.shouldGzip = false
		return
	}

	ct := h.Get("Content-Type")
	if ct == "" && len(sample) > 0 {
		ct = http.DetectContentType(sample)
		h.Set("Content-Type", ct)
	}
	if !isCompressibleContentType(ct) {
		g.shouldGzip = false
		return
	}

	g.shouldGzip = true
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	if vary := h.Get("Vary"); vary == "" {
		h.Set("Vary", "Accept-Encoding")
	} else if !strings.Contains(strings.ToLower(vary), "accept-encoding") {
		h.Set("Vary", vary+", Accept-Encoding")
	}

	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.ResponseWriter)
	g.gz = gz
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if !g.wroteHeader {
		// 仅当调用方已经显式设置 Content-Type 时立即决策；否则延后到首次 Write 嗅探
		if g.ResponseWriter.Header().Get("Content-Type") != "" ||
			code == http.StatusNoContent ||
			code == http.StatusNotModified ||
			(code >= 100 && code < 200) {
			g.decide(code, nil)
		}
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(data []byte) (int, error) {
	if !g.wroteHeader {
		status := g.ResponseWriter.Status()
		if status == 0 {
			status = http.StatusOK
		}
		g.decide(status, data)
	}
	if g.shouldGzip && g.gz != nil {
		return g.gz.Write(data)
	}
	return g.ResponseWriter.Write(data)
}

func (g *gzipResponseWriter) WriteString(s string) (int, error) {
	return g.Write([]byte(s))
}

func (g *gzipResponseWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	g.ResponseWriter.Flush()
}

func (g *gzipResponseWriter) close() {
	if g.gz != nil {
		_ = g.gz.Close()
		g.gz.Reset(io.Discard)
		gzipWriterPool.Put(g.gz)
		g.gz = nil
	}
}

// Gzip 为源站 -> Cloudflare 回源响应提供轻量级 Gzip 压缩（BestSpeed + sync.Pool）。
// 自动跳过已预压缩的 .gz 文件、非文本媒体、HEAD 与 WebSocket 请求。
func Gzip() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodHead ||
			!strings.Contains(c.GetHeader("Accept-Encoding"), "gzip") ||
			strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
			c.Next()
			return
		}
		lowerPath := strings.ToLower(c.Request.URL.Path)
		for _, ext := range []string{".gz", ".br", ".zip", ".jpg", ".jpeg", ".png", ".webp", ".gif", ".mp4", ".webm", ".woff2"} {
			if strings.HasSuffix(lowerPath, ext) {
				c.Next()
				return
			}
		}

		grw := &gzipResponseWriter{ResponseWriter: c.Writer}
		c.Writer = grw
		defer grw.close()

		c.Next()
	}
}

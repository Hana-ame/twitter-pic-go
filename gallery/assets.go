// Package gallery 提供 Twitter Pic 的 SSR 图库前端与 Web 交互路由。
//
// 本文件（assets.go）实现前端模板与静态资源的「双模加载器」：
//  1. 内嵌兜底（//go:embed）：编译进单一二进制，任何工作目录下（含单二进制部署、单元测试）开箱即用；
//  2. 磁盘实时热更新（Live Disk Reload）：面向频繁更新前端的开发与线上热更场景。
//     当检测到磁盘前端目录（GALLERY_FRONTEND_DIR，或默认 ./gallery / .）下的
//     templates/*.html、static/css/*.css、static/*.js 发生修改（mtime 变化）时，
//     无需重新编译 Go 二进制或重启进程，自动重新加载模板与 CSS/JS 并使首页 SSR 缓存失效，
//     浏览器刷新即刻生效。
package gallery

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed templates/*.html
var tmplFS embed.FS

//go:embed static
var staticFS embed.FS

// cssModuleOrder 定义模块化 CSS 的合并注入顺序：
// base.css（变量/重置/顶栏/弹窗）→ home.css（首页）→ account.css（账号页）→ lightbox.css（全屏查看器/响应式）
var cssModuleOrder = []string{
	"css/base.css",
	"css/home.css",
	"css/account.css",
	"css/lightbox.css",
}

// frontendBundle 持有一份已编译的 HTML 模板与内联静态资源快照。
type frontendBundle struct {
	templates  *template.Template
	appCSS     template.CSS
	appCSSRaw  []byte
	homeJS     template.JS
	appJS      template.JS
	cssHash    string
	homeJSHash string
	appJSHash  string
	mtime      time.Time
}

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:4])
}

// assetManager 管理内嵌资源与可选的磁盘热更新。
type assetManager struct {
	mu       sync.RWMutex
	diskDir  string
	embedded *frontendBundle
	current  *frontendBundle
}

var defaultAssets = newAssetManager()

func executableModTime() time.Time {
	exe, err := os.Executable()
	if err != nil {
		return time.Time{}
	}
	info, err := os.Stat(exe)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// shouldUseDiskBundle 判断是否应启用磁盘前端目录覆盖内置 //go:embed：
//  1. 显式设置 GALLERY_DEV=0 时强制禁用磁盘覆盖；
//  2. 显式设置 GALLERY_DEV=1 或 GALLERY_FRONTEND_DIR 非空时强制启用磁盘覆盖；
//  3. 默认情况下（GALLERY_DEV 未设置，默认视作 0），仅当磁盘前端文件的最新修改时间（mtime）
//     晚于当前二进制自身修改时间（os.Executable() 的 ModTime()）时才启用磁盘覆盖，
//     消除生产环境升级二进制后被工作目录下旧版磁盘模板静默覆盖的陷阱，同时保留 --frontend 免编译热更新能力。
func shouldUseDiskBundle(dir string, diskMtime, exeMtime time.Time) bool {
	if dir == "" {
		return false
	}
	dev := strings.TrimSpace(os.Getenv("GALLERY_DEV"))
	if dev == "0" {
		return false
	}
	if dev == "1" || strings.TrimSpace(os.Getenv("GALLERY_FRONTEND_DIR")) != "" {
		return true
	}
	if !exeMtime.IsZero() && diskMtime.After(exeMtime) {
		return true
	}
	return false
}

func newAssetManager() *assetManager {
	emb := loadEmbeddedBundle()
	emb.mtime = executableModTime()
	dir := resolveFrontendDiskDir()
	m := &assetManager{
		diskDir:  dir,
		embedded: emb,
		current:  emb,
	}
	if dir != "" {
		if b, mtime, err := loadDiskBundle(dir); err == nil {
			if shouldUseDiskBundle(dir, mtime, emb.mtime) {
				b.mtime = mtime
				m.current = b
			}
		}
	}
	return m
}

func resolveFrontendDiskDir() string {
	if strings.TrimSpace(os.Getenv("GALLERY_DEV")) == "0" {
		return ""
	}
	if explicit := strings.TrimSpace(os.Getenv("GALLERY_FRONTEND_DIR")); explicit != "" {
		if hasFrontendFiles(explicit) {
			return explicit
		}
	}
	for _, cand := range []string{"./gallery", "."} {
		if hasFrontendFiles(cand) {
			return cand
		}
	}
	return ""
}

func hasFrontendFiles(dir string) bool {
	if dir == "" {
		return false
	}
	st1, err1 := os.Stat(filepath.Join(dir, "templates", "home.html"))
	st2, err2 := os.Stat(filepath.Join(dir, "static", "home.js"))
	return err1 == nil && !st1.IsDir() && err2 == nil && !st2.IsDir()
}

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"sub": func(a, b int) int { return a - b },
	}
}

func loadEmbeddedBundle() *frontendBundle {
	tmpl := template.Must(
		template.New("").Funcs(templateFuncs()).ParseFS(tmplFS, "templates/*.html"),
	)
	var cssBuilder strings.Builder
	for _, rel := range cssModuleOrder {
		if b, err := staticFS.ReadFile("static/" + rel); err == nil {
			cssBuilder.Write(b)
			cssBuilder.WriteByte('\n')
		}
	}
	cssStr := cssBuilder.String()
	cssRaw := []byte(cssStr)
	homeStr := mustReadEmbeddedStatic("home.js")
	appStr := mustReadEmbeddedStatic("app.js")
	return &frontendBundle{
		templates:  tmpl,
		appCSS:     template.CSS(cssStr),
		appCSSRaw:  cssRaw,
		homeJS:     template.JS(homeStr),
		appJS:      template.JS(appStr),
		cssHash:    shortHash(cssRaw),
		homeJSHash: shortHash([]byte(homeStr)),
		appJSHash:  shortHash([]byte(appStr)),
	}
}

func mustReadEmbeddedStatic(name string) string {
	b, err := staticFS.ReadFile("static/" + name)
	if err != nil {
		log.Printf("gallery: read embedded static %s: %v", name, err)
		return ""
	}
	return string(b)
}

func scanDiskMaxMtime(dir string) (time.Time, error) {
	var latest time.Time
	patterns := []string{
		filepath.Join(dir, "templates", "*.html"),
		filepath.Join(dir, "static", "*.js"),
		filepath.Join(dir, "static", "css", "*.css"),
	}
	for _, pat := range patterns {
		matches, err := filepath.Glob(pat)
		if err != nil {
			return latest, err
		}
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil {
				return latest, err
			}
			if info.ModTime().After(latest) {
				latest = info.ModTime()
			}
		}
	}
	return latest, nil
}

func loadDiskBundle(dir string) (*frontendBundle, time.Time, error) {
	mtime, err := scanDiskMaxMtime(dir)
	if err != nil {
		return nil, time.Time{}, err
	}
	tmpl, err := template.New("").Funcs(templateFuncs()).ParseGlob(filepath.Join(dir, "templates", "*.html"))
	if err != nil {
		return nil, time.Time{}, err
	}
	var cssBuilder strings.Builder
	for _, rel := range cssModuleOrder {
		p := filepath.Join(dir, "static", filepath.FromSlash(rel))
		if b, err := os.ReadFile(p); err == nil {
			cssBuilder.Write(b)
			cssBuilder.WriteByte('\n')
		}
	}
	homeBytes, err := os.ReadFile(filepath.Join(dir, "static", "home.js"))
	if err != nil {
		return nil, time.Time{}, err
	}
	appBytes, err := os.ReadFile(filepath.Join(dir, "static", "app.js"))
	if err != nil {
		return nil, time.Time{}, err
	}
	cssStr := cssBuilder.String()
	cssRaw := []byte(cssStr)
	return &frontendBundle{
		templates:  tmpl,
		appCSS:     template.CSS(cssStr),
		appCSSRaw:  cssRaw,
		homeJS:     template.JS(string(homeBytes)),
		appJS:      template.JS(string(appBytes)),
		cssHash:    shortHash(cssRaw),
		homeJSHash: shortHash(homeBytes),
		appJSHash:  shortHash(appBytes),
		mtime:      mtime,
	}, mtime, nil
}

// bundle 获取当前最新的前端资源快照；若磁盘文件有更新则自动热重载并返回 changed=true。
func (m *assetManager) bundle() (b *frontendBundle, changed bool) {
	if m == nil {
		return loadEmbeddedBundle(), false
	}
	m.mu.RLock()
	dir := m.diskDir
	cur := m.current
	m.mu.RUnlock()

	if dir == "" {
		return cur, false
	}
	mtime, err := scanDiskMaxMtime(dir)
	if err != nil || !mtime.After(cur.mtime) {
		return cur, false
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !mtime.After(m.current.mtime) {
		return m.current, false
	}
	fresh, newMtime, err := loadDiskBundle(dir)
	if err != nil {
		log.Printf("gallery: 前端磁盘热重载失败（保留上一版本）: %v", err)
		return m.current, false
	}
	fresh.mtime = newMtime
	m.current = fresh
	log.Printf("gallery: 检测到前端文件变更，已从 %s 热重载模板与静态资源", dir)
	return fresh, true
}

// staticHandler 返回 /static/* 的文件处理器：优先服务磁盘目录（实时反映修改），回退至 embed.FS。
func (m *assetManager) staticHandler() http.Handler {
	var embeddedHandler http.Handler
	if sub, err := fs.Sub(staticFS, "static"); err == nil {
		embeddedHandler = http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m != nil && m.diskDir != "" {
			m.mu.RLock()
			usingDisk := m.current != m.embedded
			m.mu.RUnlock()
			if usingDisk {
				diskStatic := filepath.Join(m.diskDir, "static")
				if st, err := os.Stat(diskStatic); err == nil && st.IsDir() {
					if r.URL.Query().Get("v") != "" {
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					} else {
						w.Header().Set("Cache-Control", "no-cache")
					}
					http.StripPrefix("/static/", http.FileServer(http.Dir(diskStatic))).ServeHTTP(w, r)
					return
				}
			}
		}
		if embeddedHandler != nil {
			if r.URL.Query().Get("v") != "" {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "public, max-age=86400, s-maxage=604800")
			}
			embeddedHandler.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}

// cssHandler 输出合并后的模块化 CSS（/static/app.css），配合 ?v=<hash> 命中浏览器与 Cloudflare 永久强缓存。
func (m *assetManager) cssHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := m.bundle()
		cacheCtrl := "public, max-age=86400, s-maxage=604800"
		if r.URL.Query().Get("v") != "" {
			cacheCtrl = "public, max-age=31536000, immutable"
		}
		if m != nil && m.diskDir != "" {
			m.mu.RLock()
			usingDisk := m.current != m.embedded
			m.mu.RUnlock()
			if usingDisk && r.URL.Query().Get("v") == "" {
				cacheCtrl = "no-cache"
			}
		}
		writeBytesWithETag(w, r, "text/css; charset=utf-8", "", cacheCtrl, b.appCSSRaw)
	}
}

func etagOf(body []byte) string {
	sum := sha256.Sum256(body)
	return `W/"` + hex.EncodeToString(sum[:8]) + `"`
}

func writeBytesWithETag(w http.ResponseWriter, r *http.Request, contentType, contentEncoding, cacheControl string, body []byte) {
	etag := etagOf(body)
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	w.Header().Set("ETag", etag)
	if r != nil {
		if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" && (inm == etag || inm == "*") {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Type", contentType)
	if contentEncoding != "" {
		w.Header().Set("Content-Encoding", contentEncoding)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		log.Printf("gallery: write response: %v", err)
	}
}

func render(w http.ResponseWriter, r *http.Request, name string, data pageData, cacheControl string) {
	b, _ := defaultAssets.bundle()
	if data.AppCSSHash == "" {
		data.AppCSSHash = b.cssHash
	}
	if data.AppJSHash == "" {
		data.AppJSHash = b.appJSHash
	}
	if data.HomeJSHash == "" {
		data.HomeJSHash = b.homeJSHash
	}
	var buf bytes.Buffer
	if err := b.templates.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("gallery: render %s: %v", name, err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	writeBytesWithETag(w, r, "text/html; charset=utf-8", "", cacheControl, buf.Bytes())
}

func writeHTML(w http.ResponseWriter, r *http.Request, body []byte, cacheControl string) {
	writeBytesWithETag(w, r, "text/html; charset=utf-8", "", cacheControl, body)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(v)
}

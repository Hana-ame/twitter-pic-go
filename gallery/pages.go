package gallery

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Hana-ame/twitter-pic-go/tags"
)

type mediaItem struct {
	URL      string
	ThumbURL string
	OuoURL   string
	IsVideo  bool
	TweetID  int64
	Cover    string
}

type accountPage struct {
	Slug      string
	Name      string
	Nick      string
	Avatar    string
	Banner    string
	Media     []mediaItem
	Total     int
	Filter    string
	Cursor    int64
	PageSize  int
	HasPrev   bool
	HasNext   bool
	HrefAll   string
	HrefPhoto string
	HrefVideo string
	PrevHref  string
	NextHref  string
	JsonGzURL string
	RawJSON   template.JS
	ATagsJSON template.JS
	MediaBase string
	VideoBase string
	LegacyURL string
}

type acctItem struct {
	Name    string
	Initial string
	Hue     int
	Tags    []string
}

type acctEntry struct {
	Name   string   `json:"n"`
	Tags   []string `json:"t,omitempty"`
	U      string   `json:"u,omitempty"`
	Ver    string   `json:"v,omitempty"`
	Nick   string   `json:"i,omitempty"`
	Avatar string   `json:"a,omitempty"`
	Banner string   `json:"b,omitempty"`
}

type homeData struct {
	Total     int
	Preview   []acctItem
	Cloud     []tags.Count
	Untagged  int
	DataSrc   string
	MediaBase string
}

type pageData struct {
	Title      string
	Home       *homeData
	Account    *accountPage
	AppCSS     template.CSS
	AppJS      template.JS
	HomeJS     template.JS
	AppCSSHash string
	AppJSHash  string
	HomeJSHash string
	LegacyBase string
}

type userMetaRow struct {
	Nick   string
	Avatar string
	Banner string
	Ver    string
}

func hueOf(s string) int {
	h := 0
	for i := 0; i < len(s); i++ {
		h = (h*31 + int(s[i])) % 360
	}
	return h
}

func parseTimeUnixString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil && !t.IsZero() {
			return strconv.FormatInt(t.UTC().Unix(), 10)
		}
	}
	return ""
}

// loadUsersMetaMap 一次性从 SQLite users 表读取所有可见账号的轻量展示字段与版本时间戳，
// 供 /data/home.json.gz 携带，减少首页卡片滚动时逐个回源拉取单账号 .json.gz。
// 若旧库缺少冗余列（如单测最小 schema），自动静默降级返回 nil。
func loadUsersMetaMap(db *sql.DB) map[string]userMetaRow {
	if db == nil {
		return nil
	}
	rows, err := db.Query(`SELECT username, COALESCE(nick, ''), COALESCE(avatar, ''), COALESCE(banner, ''), COALESCE(CAST(last_modify AS TEXT), '') FROM users WHERE status = 'SUCCESS'`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make(map[string]userMetaRow)
	for rows.Next() {
		var uname, nick, avatar, banner, lm string
		if err := rows.Scan(&uname, &nick, &avatar, &banner, &lm); err != nil {
			continue
		}
		out[uname] = userMetaRow{
			Nick:   strings.TrimSpace(nick),
			Avatar: strings.TrimSpace(avatar),
			Banner: strings.TrimSpace(banner),
			Ver:    parseTimeUnixString(lm),
		}
	}
	return out
}

func loadHomeEntries(cfg config) ([]acctEntry, int, error) {
	names, err := listAccounts(cfg.jsonDir)
	if err != nil {
		return nil, 0, fmt.Errorf("read json dir: %w", err)
	}
	names = cfg.vis.filter(names)
	tagged := cfg.tags.ForUsers(names)
	lm := cfg.tags.LastModifyFor(names)
	metaMap := loadUsersMetaMap(cfg.db)

	entries := make([]acctEntry, 0, len(names))
	untagged := 0
	for _, n := range names {
		t := tagged[n]
		entry := acctEntry{Name: n, Tags: t, U: lm[n]}
		if m, ok := metaMap[n]; ok {
			entry.Nick = m.Nick
			entry.Avatar = m.Avatar
			entry.Banner = m.Banner
			entry.Ver = m.Ver
		}
		if entry.Ver == "" && entry.U != "" {
			entry.Ver = parseTimeUnixString(entry.U)
		}
		entries = append(entries, entry)
		if len(t) == 0 {
			untagged++
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].U != entries[j].U {
			return entries[i].U > entries[j].U
		}
		return entries[i].Name < entries[j].Name
	})
	return entries, untagged, nil
}

func handleHome(w http.ResponseWriter, r *http.Request, cfg config) {
	body, err := homeHTML(cfg)
	if err != nil {
		log.Printf("gallery: 首页构造失败: %v", err)
		http.Error(w, "home: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeHTML(w, r, body, "public, max-age=60, s-maxage=300, stale-while-revalidate=60")
}

func handleHomeDataGz(w http.ResponseWriter, r *http.Request, cfg config) {
	var gzBody []byte
	var err error
	if cfg.homeData == nil {
		gzBody, err = buildHomeDataGz(cfg)
	} else {
		gzBody, err = cfg.homeData.html()
	}
	if err != nil {
		log.Printf("gallery: 首页索引 home.json.gz 构造失败: %v", err)
		http.Error(w, "home data: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeBytesWithETag(w, r, "application/json; charset=utf-8", "gzip", "public, max-age=60, s-maxage=300, stale-while-revalidate=60", gzBody)
}

func homeHTML(cfg config) ([]byte, error) {
	if _, changed := defaultAssets.bundle(); changed {
		if cfg.home != nil {
			cfg.home.invalidate()
			return cfg.home.buildOnce()
		}
	}
	if cfg.home == nil {
		return buildHomeHTML(cfg)
	}
	return cfg.home.html()
}

func buildHomeDataGz(cfg config) ([]byte, error) {
	entries, _, err := loadHomeEntries(cfg)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return nil, fmt.Errorf("marshal home entries: %w", err)
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func buildHomeHTML(cfg config) ([]byte, error) {
	entries, untagged, err := loadHomeEntries(cfg)
	if err != nil {
		return nil, err
	}
	// 首屏只直出 20 个账号卡片（与 static/home.js 的 STEP 对齐）。
	// 全量账号索引已拆分至 /data/home.json.gz（触发 Cloudflare .gz 默认边缘缓存），
	// 不再明文内联进首页 HTML。
	const previewN = 20
	top := cfg.vis.cloud()
	if top == nil && cfg.tags != nil {
		top = cfg.tags.Cloud(cloudTopN, true)
	}
	preview := make([]acctItem, 0, previewN)
	for _, e := range entries[:min(len(entries), previewN)] {
		initial := "?"
		if e.Name != "" {
			initial = strings.ToUpper(e.Name[:1])
		}
		preview = append(preview, acctItem{Name: e.Name, Initial: initial, Hue: hueOf(e.Name), Tags: e.Tags})
	}
	b, _ := defaultAssets.bundle()
	var buf bytes.Buffer
	if err := b.templates.ExecuteTemplate(&buf, "home.html", pageData{
		Title: "首页",
		Home: &homeData{
			Total: len(entries), Preview: preview, Cloud: top, Untagged: untagged,
			DataSrc: "/data/home.json.gz", MediaBase: cfg.mediaBase,
		},
		AppCSSHash: b.cssHash,
		HomeJSHash: b.homeJSHash,
		LegacyBase: cfg.legacyBase,
	}); err != nil {
		return nil, fmt.Errorf("render home.html: %w", err)
	}
	return buf.Bytes(), nil
}

func resolveAccountVersion(cfg config, slug, fp string) string {
	if cfg.db != nil {
		var lm string
		if err := cfg.db.QueryRow(`SELECT COALESCE(CAST(last_modify AS TEXT), '') FROM users WHERE username = ?`, slug).Scan(&lm); err == nil {
			if v := parseTimeUnixString(lm); v != "" {
				return v
			}
		}
	}
	if st, err := os.Stat(fp); err == nil && !st.ModTime().IsZero() {
		return strconv.FormatInt(st.ModTime().UTC().Unix(), 10)
	}
	return ""
}

func formatAccountJsonGzURL(slug, ver string) string {
	u := "/api/twitter/" + url.PathEscape(slug) + ".json.gz"
	if ver != "" {
		u += "?t=" + ver
	}
	return u
}

func handleAccount(w http.ResponseWriter, r *http.Request, cfg config) {
	slug := r.PathValue("account")
	if !safeName(slug) || cfg.vis.hidden(slug) {
		http.NotFound(w, r)
		return
	}
	fp := filepath.Join(cfg.jsonDir, slug+".json.gz")
	doc, err := loadDocument(fp)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	typeParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	var filter string
	switch typeParam {
	case "all", "everything":
		filter = "all"
	case "video", "videos", "movie", "animated_gif", "gif":
		filter = "video"
	default:
		filter = "photo"
	}

	list := filterMedia(buildAll(doc, cfg.mediaBase, cfg.videoBase), filter)

	start := clampStart(list, int(parseCursorID(r.URL.Query().Get("cursor"))), cfg.pageSize)
	end := start + cfg.pageSize
	if end > len(list) {
		end = len(list)
	}

	var prevCursor, nextCursor int64
	if start > 0 {
		prevCursor = int64(clampStart(list, start-cfg.pageSize, cfg.pageSize))
	}
	if end < len(list) {
		nextCursor = int64(end)
	}

	var atagJSON []byte
	if b, err := json.Marshal(cfg.tags.Weights(slug)); err == nil {
		atagJSON = b
	}
	if atagJSON == nil {
		atagJSON = []byte("{}")
	}

	ver := resolveAccountVersion(cfg, slug, fp)

	acc := &accountPage{
		Slug:      slug,
		Name:      firstNonEmpty(strings.TrimSpace(doc.AccountInfo.Name), slug),
		Nick:      strings.TrimSpace(doc.AccountInfo.Nick),
		Avatar:    mediaURL(cfg.mediaBase, doc.AccountInfo.ProfileImage),
		Banner:    mediaURL(cfg.mediaBase, strings.TrimSpace(doc.AccountInfo.ProfileBanner)),
		Media:     list[start:end],
		Total:     len(list),
		Filter:    filter,
		Cursor:    int64(start),
		PageSize:  cfg.pageSize,
		HasPrev:   start > 0,
		HasNext:   end < len(list),
		HrefAll:   buildHref(slug, "all", 0),
		HrefPhoto: buildHref(slug, "photo", 0),
		HrefVideo: buildHref(slug, "video", 0),
		PrevHref:  buildHref(slug, filter, prevCursor),
		NextHref:  buildHref(slug, filter, nextCursor),
		JsonGzURL: formatAccountJsonGzURL(slug, ver),
		ATagsJSON: template.JS(atagJSON),
		MediaBase: cfg.mediaBase,
		VideoBase: cfg.videoBase,
		LegacyURL: legacyURL(cfg.legacyBase, slug),
	}
	render(w, r, "account.html", pageData{Title: acc.Name, Account: acc, LegacyBase: cfg.legacyBase}, "public, max-age=120, s-maxage=600, stale-while-revalidate=120")
}

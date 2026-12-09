// FileBridge — 手机 ⇄ 电脑，隔空丢文件。
//
// 一个可执行文件，自带网页。
// 编译一次，macOS / Windows / Linux 都能跑，不用装 Python、Node、任何东西。
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed static
var staticFS embed.FS

const (
	defaultPort = 8899
	maxNameLen  = 180
	staleSec    = 24 * 60 * 60
	chunkLimit  = 8 << 20
)

var (
	dataDir   string
	tmpDir    string
	port      int
	pin       string
	autoOpen  bool
	autostart string
	shortcut  string

	authMu  sync.Mutex
	authTok string
)

// ---------------------------------------------------------------- 文件类型

var extKind = map[string]string{}

var extraMime = map[string]string{}

func init() {
	set := func(kind string, exts string) {
		for _, e := range strings.Fields(exts) {
			if _, ok := extKind[e]; !ok {
				extKind[e] = kind
			}
		}
	}
	set("image", ".jpg .jpeg .png .gif .webp .bmp .svg .heic .heif .avif .tif .tiff .ico")
	set("video", ".mp4 .mov .m4v .webm .mkv .avi .wmv .flv .3gp .ts .mpeg .mpg")
	set("audio", ".mp3 .m4a .wav .flac .aac .ogg .opus .wma")
	set("text", ".txt .md .log .json .csv .xml .yml .yaml .py .js .ts .html .css .sh .ini .conf")
	set("archive", ".zip .rar .7z .tar .gz")

	extraMime = map[string]string{
		".heic": "image/heic",
		".heif": "image/heif",
		".avif": "image/avif",
		".m4v":  "video/x-m4v",
		".mkv":  "video/x-matroska",
		".webm": "video/webm",
		".m4a":  "audio/x-m4a",
		".flac": "audio/flac",
		".opus": "audio/ogg",
		".wma":  "audio/x-ms-wma",
		".md":   "text/markdown",
		".log":  "text/plain; charset=utf-8",
		".yml":  "text/yaml; charset=utf-8",
		".yaml": "text/yaml; charset=utf-8",
		".ini":  "text/plain; charset=utf-8",
		".conf": "text/plain; charset=utf-8",
	}
}

func kindOf(name string) string {
	if k, ok := extKind[strings.ToLower(filepath.Ext(name))]; ok {
		return k
	}
	return "file"
}

func mimeOf(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if m, ok := extraMime[ext]; ok {
		return m
	}
	if m := mime.TypeByExtension(ext); m != "" {
		return m
	}
	return "application/octet-stream"
}

// ---------------------------------------------------------------- 文件名安全

var (
	ctrlRe = regexp.MustCompile(`[\x00-\x1f\x7f]`)
	idRe   = regexp.MustCompile(`[^0-9a-zA-Z_-]`)
)

// safeName 只保留文件名本身，挡掉路径穿越与控制字符。
// 注意：不要在这里做 URL 解码 —— net/http 已经把 query/path 解好了，
// 再解一次会把文件名里的 "+" 变成空格。
func safeName(raw string) string {
	if raw == "" {
		return "unnamed"
	}
	name := strings.ReplaceAll(raw, "\\", "/")
	parts := strings.Split(name, "/")
	name = parts[len(parts)-1]
	name = ctrlRe.ReplaceAllString(name, "")
	name = strings.Trim(name, " .")
	if name == "" || name == "." || name == ".." {
		return "unnamed"
	}
	r := []rune(name)
	if len(r) > maxNameLen {
		ext := filepath.Ext(name)
		er := []rune(ext)
		keep := maxNameLen - len(er)
		if keep < 1 {
			keep = 1
		}
		stem := []rune(strings.TrimSuffix(name, ext))
		if len(stem) > keep {
			stem = stem[:keep]
		}
		name = string(stem) + ext
	}
	return name
}

func sanitizeID(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	return idRe.ReplaceAllString(s, "")
}

func inside(base, p string) bool {
	b, err1 := filepath.Abs(base)
	t, err2 := filepath.Abs(p)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(b, t)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// uniqueName 遇到重名就变成 "名字 (1).zip"。
func uniqueName(dir, name string) string {
	if _, err := os.Stat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i < 10000; i++ {
		cand := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if _, err := os.Stat(filepath.Join(dir, cand)); errors.Is(err, os.ErrNotExist) {
			return cand
		}
	}
	// 极端情况：加随机后缀
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s%s", stem, hex.EncodeToString(b[:]), ext)
}

// ---------------------------------------------------------------- 响应工具

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}

func noCache(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, max-age=0")
}

// ---------------------------------------------------------------- 网络信息

var virtualIface = regexp.MustCompile(`^(lo\d*|utun\d*|llw\d*|awdl\d*|bridge\d*|vnic\d*|vmnet\d*|docker\d*|veth\d*|anpi\d*|ap\d*)$`)

func localIPs() []string {
	out := []string{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		if virtualIface.MatchString(ifc.Name) {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if v4 := ipn.IP.To4(); v4 != nil {
					out = append(out, v4.String())
				}
			}
		}
	}
	rank := func(ip string) int {
		switch {
		case strings.HasPrefix(ip, "192.168."):
			return 0
		case strings.HasPrefix(ip, "10."):
			return 1
		case strings.HasPrefix(ip, "172."):
			return 2
		}
		return 3
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := rank(out[i]), rank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i] < out[j]
	})
	return out
}

func localHostname() string {
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("scutil", "--get", "LocalHostName").Output(); err == nil {
			if s := strings.TrimSpace(string(out)); s != "" {
				return s
			}
		}
	}
	h, err := os.Hostname()
	if err != nil {
		return "localhost"
	}
	h = strings.TrimSuffix(h, ".local")
	h = strings.TrimSuffix(h, ".")
	h = strings.Trim(h, " ")
	if h == "" {
		return "localhost"
	}
	return h
}

// ---------------------------------------------------------------- API

func apiInfo(w http.ResponseWriter, r *http.Request) {
	noCache(w)
	host := localHostname()
	mdns := fmt.Sprintf("http://%s.local:%d", host, port)
	all := append([]string{mdns}, func() []string {
		var u []string
		for _, ip := range localIPs() {
			u = append(u, fmt.Sprintf("http://%s:%d", ip, port))
		}
		return u
	}()...)
	writeJSON(w, 200, map[string]any{
		"ok":      true,
		"host":    host,
		"mdns":    mdns,
		"primary": mdns,
		"all":     all,
		"qr":      "", // 明说不用扫码，留空给前端降级
		"port":    port,
	})
}

func apiList(w http.ResponseWriter, r *http.Request) {
	noCache(w)
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	type item struct {
		Name  string  `json:"name"`
		Size  int64   `json:"size"`
		Mtime float64 `json:"mtime"`
		Kind  string  `json:"kind"`
		Mime  string  `json:"mime"`
	}
	items := []item{}
	var total int64
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.IsDir() {
			continue
		}
		items = append(items, item{
			Name:  e.Name(),
			Size:  info.Size(),
			Mtime: float64(info.ModTime().UnixNano()) / 1e9,
			Kind:  kindOf(e.Name()),
			Mime:  mimeOf(e.Name()),
		})
		total += info.Size()
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Mtime > items[j].Mtime })
	writeJSON(w, 200, map[string]any{"ok": true, "files": items, "total": total, "count": len(items)})
}

func apiUpload(w http.ResponseWriter, r *http.Request) {
	noCache(w)
	q := r.URL.Query()
	id := sanitizeID(q.Get("id"))
	if id == "" {
		writeErr(w, 400, "missing upload id")
		return
	}
	name := safeName(q.Get("name"))
	offset, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
	total, _ := strconv.ParseInt(q.Get("size"), 10, 64)
	if offset < 0 {
		offset = 0
	}

	part := filepath.Join(tmpDir, id+".part")
	meta := filepath.Join(tmpDir, id+".json")

	if _, err := os.Stat(part); errors.Is(err, os.ErrNotExist) {
		mb, _ := json.Marshal(map[string]any{
			"name":    name,
			"size":    total,
			"created": time.Now().Unix(),
		})
		_ = os.WriteFile(meta, mb, 0o644)
	}

	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer f.Close()

	r.Body = http.MaxBytesReader(w, r.Body, chunkLimit)
	buf := make([]byte, 256<<10)
	var written int64
	for {
		n, rerr := r.Body.Read(buf)
		if n > 0 {
			if _, werr := f.WriteAt(buf[:n], offset+written); werr != nil {
				writeErr(w, 500, werr.Error())
				return
			}
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			writeErr(w, 400, "read body: "+rerr.Error())
			return
		}
	}

	st, err := f.Stat()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":       true,
		"received": st.Size(),
		"offset":   offset,
		"len":      written,
	})
}

// ================= 上传历史 =================
//
// 每次上传完成记一条：文件名、大小、时间、来自哪台设备。
// 存成 data/.history.jsonl，一行一条 JSON，最新追加在末尾。
// 记录文件超过 10MB 就只留最近 histKeep 条（老大要的 10MB 上限落在这里）。

type histEntry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Time string `json:"time"`
	IP   string `json:"ip"`
}

var histMu sync.Mutex

const (
	histKeep    = 800
	histMaxSize = 10 * 1024 * 1024
)

func historyPath() string { return filepath.Join(dataDir, ".history.jsonl") }

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func appendHistory(e histEntry) {
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	histMu.Lock()
	defer histMu.Unlock()
	f, err := os.OpenFile(historyPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(append(b, '\n'))
	_ = f.Close()
	trimHistoryLocked()
}

// trimHistoryLocked 只在文件超过 10MB 时动手，平时不读不写。
// 调用方必须已经拿着 histMu。
func trimHistoryLocked() {
	p := historyPath()
	st, err := os.Stat(p)
	if err != nil || st.Size() <= histMaxSize {
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > histKeep {
		lines = lines[len(lines)-histKeep:]
	}
	_ = os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func readHistory(limit int) []histEntry {
	histMu.Lock()
	defer histMu.Unlock()
	data, err := os.ReadFile(historyPath())
	if err != nil {
		return []histEntry{}
	}
	out := make([]histEntry, 0, 64)
	for _, ln := range strings.Split(string(data), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var e histEntry
		if json.Unmarshal([]byte(ln), &e) == nil {
			out = append(out, e)
		}
	}
	// 最新的排最前
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func apiHistory(w http.ResponseWriter, r *http.Request) {
	noCache(w)
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	items := readHistory(limit)
	writeJSON(w, 200, map[string]any{"ok": true, "items": items, "total": len(items)})
}

func apiFinish(w http.ResponseWriter, r *http.Request) {
	noCache(w)
	id := sanitizeID(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, 400, "missing upload id")
		return
	}
	part := filepath.Join(tmpDir, id+".part")
	meta := filepath.Join(tmpDir, id+".json")

	st, err := os.Stat(part)
	if err != nil {
		writeErr(w, 404, "upload not found")
		return
	}

	var m struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if mb, err := os.ReadFile(meta); err == nil {
		_ = json.Unmarshal(mb, &m)
	}
	name := safeName(m.Name)
	if name == "unnamed" && m.Name == "" {
		name = "unnamed"
	}
	if m.Size > 0 && st.Size() < m.Size {
		writeErr(w, 400, fmt.Sprintf("incomplete: got %d of %d bytes", st.Size(), m.Size))
		return
	}

	final := uniqueName(dataDir, name)
	dst := filepath.Join(dataDir, final)
	if !inside(dataDir, dst) {
		writeErr(w, 400, "bad destination")
		return
	}
	if err := os.Rename(part, dst); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	_ = os.Remove(meta)
	appendHistory(histEntry{
		Name: final,
		Size: st.Size(),
		Time: time.Now().Format(time.RFC3339),
		IP:   clientIP(r),
	})
	writeJSON(w, 200, map[string]any{
		"ok":   true,
		"name": final,
		"size": st.Size(),
		"kind": kindOf(final),
	})
}

func apiAbort(w http.ResponseWriter, r *http.Request) {
	noCache(w)
	id := sanitizeID(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, 400, "missing upload id")
		return
	}
	_ = os.Remove(filepath.Join(tmpDir, id+".part"))
	_ = os.Remove(filepath.Join(tmpDir, id+".json"))
	writeJSON(w, 200, map[string]any{"ok": true})
}

func apiDelete(w http.ResponseWriter, r *http.Request) {
	noCache(w)
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	name := safeName(body.Name)
	p := filepath.Join(dataDir, name)
	if !inside(dataDir, p) {
		writeErr(w, 400, "bad path")
		return
	}
	if err := os.Remove(p); err != nil {
		if os.IsNotExist(err) {
			writeErr(w, 404, "not found")
		} else {
			writeErr(w, 500, err.Error())
		}
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "name": name})
}

// ---------------------------------------------------------------- 文件服务

func serveFile(w http.ResponseWriter, r *http.Request, rawName string, asDownload bool) {
	name := safeName(rawName)
	if name == "unnamed" {
		http.NotFound(w, r)
		return
	}
	p := filepath.Join(dataDir, name)
	if !inside(dataDir, p) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}

	ctype := mimeOf(name)
	if asDownload {
		// 中文名走 RFC 5987：filename*=utf-8''%E4%B8%AD...
		w.Header().Set("Content-Disposition",
			mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	// ServeContent 自带 Range / If-Modified-Since 支持
	http.ServeContent(w, r, name, st.ModTime(), f)
}

// ---------------------------------------------------------------- 静态资源

func serveStatic(w http.ResponseWriter, name, ctype string, maxAge int) {
	data, err := staticFS.ReadFile("static/" + name)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", ctype)
	if maxAge > 0 {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", maxAge))
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
	_, _ = w.Write(data)
}

func serveManifest(w http.ResponseWriter, r *http.Request) {
	body := fmt.Sprintf(`{
  "name": "FileBridge",
  "short_name": "FileBridge",
  "description": "手机与电脑之间的文件桥",
  "start_url": "/",
  "display": "standalone",
  "background_color": "#0b1220",
  "theme_color": "#0b1220",
  "icons": [
    {"src": "/icon-192.png", "sizes": "192x192", "type": "image/png"},
    {"src": "/icon-512.png", "sizes": "512x512", "type": "image/png"}
  ]
}`)
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(body))
}

// ---------------------------------------------------------------- 路由

func handler(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path

	// 放行：登录页、登录接口、静态资源；其余一律要已登录
	if !publicPath(p) && !authOK(r) {
		writeErr(w, 401, "需要 PIN")
		return
	}

	switch {
	case p == "/" || p == "/index.html":
		serveStatic(w, "index.html", "text/html; charset=utf-8", 0)

	case p == "/manifest.webmanifest":
		serveManifest(w, r)

	case strings.HasPrefix(p, "/icon-") && strings.HasSuffix(p, ".png"),
		p == "/apple-touch-icon.png":
		name := strings.TrimPrefix(p, "/")
		serveStatic(w, name, "image/png", 86400)

	case p == "/api/list":
		apiList(w, r)
	case p == "/api/history":
		apiHistory(w, r)
	case p == "/api/login":
		apiLogin(w, r)
	case p == "/api/info":
		apiInfo(w, r)

	case p == "/api/upload":
		if r.Method != http.MethodPost {
			writeErr(w, 405, "POST only")
			return
		}
		apiUpload(w, r)
	case p == "/api/finish":
		if r.Method != http.MethodPost {
			writeErr(w, 405, "POST only")
			return
		}
		apiFinish(w, r)
	case p == "/api/abort":
		if r.Method != http.MethodPost {
			writeErr(w, 405, "POST only")
			return
		}
		apiAbort(w, r)
	case p == "/api/delete":
		if r.Method != http.MethodPost {
			writeErr(w, 405, "POST only")
			return
		}
		apiDelete(w, r)

	case strings.HasPrefix(p, "/files/"):
		serveFile(w, r, strings.TrimPrefix(p, "/files/"), false)
	case strings.HasPrefix(p, "/download/"):
		serveFile(w, r, strings.TrimPrefix(p, "/download/"), true)

	default:
		http.NotFound(w, r)
	}
}

// publicPath 是不用登录就能看的：页面本身（里面只有登录框）、图标、清单。
func publicPath(p string) bool {
	if p == "/" || p == "/index.html" || p == "/api/login" ||
		p == "/manifest.webmanifest" || p == "/apple-touch-icon.png" {
		return true
	}
	return strings.HasPrefix(p, "/icon-") && strings.HasSuffix(p, ".png")
}

// authOK：登录成功时下发的 cookie 要和内存里的一致（重启后作废，要重新输 PIN）。
func authOK(r *http.Request) bool {
	if pin == "" {
		return true // 理论上不会，兜底
	}
	c, err := r.Cookie("fb_auth")
	if err != nil || c.Value == "" {
		return false
	}
	authMu.Lock()
	defer authMu.Unlock()
	return authTok != "" && c.Value == authTok
}

// loadOrCreatePIN：没有指定就用文件里存的那个；文件也没有就随机生成并记住。
func loadOrCreatePIN(dir string) string {
	p := filepath.Join(dir, ".pin")
	if b, err := os.ReadFile(p); err == nil {
		s := strings.TrimSpace(string(b))
		if len(s) >= 4 && len(s) <= 16 {
			return s
		}
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "123456"
	}
	n := (uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])) % 1000000
	s := fmt.Sprintf("%06d", n)
	_ = os.WriteFile(p, []byte(s+"\n"), 0o600)
	return s
}

func apiLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "POST only")
		return
	}
	var req struct {
		PIN string `json:"pin"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, 400, "格式不对")
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.PIN), []byte(pin)) != 1 {
		time.Sleep(400 * time.Millisecond) // 拖慢暴力猜
		writeErr(w, 401, "PIN 不对")
		return
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		writeErr(w, 500, "生成令牌失败")
		return
	}
	tok := hex.EncodeToString(b)
	authMu.Lock()
	authTok = tok
	authMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: "fb_auth", Value: tok, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		MaxAge: 86400 * 30,
	})
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- 开机自启
//
// 做成程序自带能力，而不是外部脚本：
//   macOS   LaunchAgent  (~/Library/LaunchAgents/com.filebridge.local.plist)
//   Windows 注册表 Run   (HKCU\Software\Microsoft\Windows\CurrentVersion\Run)
//   Linux   XDG autostart (~/.config/autostart/filebridge.desktop)
// 都只动当前用户，不需要管理员权限。

const (
	launchLabel = "com.filebridge.local"
	winRunKey   = `Software\Microsoft\Windows\CurrentVersion\Run`
	winRunName  = "FileBridge"
)

func exePath() string {
	p, err := os.Executable()
	if err != nil {
		p = os.Args[0]
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func progName() string { return filepath.Base(exePath()) }

func runAutostartCommand(cmd string) {
	switch strings.ToLower(strings.TrimSpace(cmd)) {
	case "install", "on", "enable":
		if err := installAutostart(); err != nil {
			log.Fatalf("装不上开机自启: %v", err)
		}
		fmt.Println("✅ 已开启开机自启")
		fmt.Println("   以后开机会自动在后台跑，不弹浏览器")
		fmt.Printf("   撤销：%s -autostart=remove\n", progName())
	case "remove", "off", "uninstall", "disable":
		if err := removeAutostart(); err != nil {
			log.Fatalf("卸不掉开机自启: %v", err)
		}
		fmt.Println("✅ 已关闭开机自启")
	case "dump":
		path, content, err := autostartPayload()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("会写到：%s\n\n%s\n", path, content)
	case "status":
		on, where := autostartStatus()
		if on {
			fmt.Printf("已开启\n  位置：%s\n", where)
		} else {
			fmt.Printf("未开启\n  查过：%s\n", where)
		}
	default:
		fmt.Fprintf(os.Stderr, "未知的 -autostart 值 %q，用 install / remove / status\n", cmd)
		os.Exit(2)
	}
}

func installAutostart() error {
	exe := exePath()
	dir := filepath.Dir(exe)
	switch runtime.GOOS {
	case "darwin":
		return installDarwin(exe, dir)
	case "windows":
		return installWindows(exe, dir)
	default:
		return installLinux(exe, dir)
	}
}

func removeAutostart() error {
	switch runtime.GOOS {
	case "darwin":
		return removeDarwin()
	case "windows":
		return removeWindows()
	default:
		return removeLinux()
	}
}

func autostartStatus() (bool, string) {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		p := filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist")
		_, err := os.Stat(p)
		return err == nil, p
	case "windows":
		out, err := exec.Command("reg", "query",
			`HKCU\`+winRunKey, "/v", winRunName).CombinedOutput()
		return err == nil && strings.Contains(string(out), winRunName),
			`HKCU\` + winRunKey + `\` + winRunName
	default:
		p := filepath.Join(home, ".config", "autostart", "filebridge.desktop")
		_, err := os.Stat(p)
		return err == nil, p
	}
}

// ---- 生成内容（install / dump 共用） ----

func darwinPlist(exe, dir, logDir string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>-open=false</string>
	</array>
	<key>WorkingDirectory</key>
	<string>%s</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<false/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`,
		launchLabel,
		html.EscapeString(exe),
		html.EscapeString(dir),
		html.EscapeString(filepath.Join(logDir, "stdout.log")),
		html.EscapeString(filepath.Join(logDir, "stderr.log")),
	)
}

func linuxDesktop(exe, dir string) string {
	return fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=FileBridge
Comment=手机与电脑之间的文件桥
Exec="%s" -open=false
Path=%s
Terminal=false
X-GNOME-Autostart-enabled=true
`, exe, dir)
}

// autostartPayload 返回「如果现在装，会写到哪、写什么」。只在 dump 时用。
func autostartPayload() (path, content string, err error) {
	exe := exePath()
	dir := filepath.Dir(exe)
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist"),
			darwinPlist(exe, dir, filepath.Join(home, "Library", "Logs", "FileBridge")), nil
	case "windows":
		return `HKCU\` + winRunKey + `\` + winRunName,
			fmt.Sprintf(`"%s" -open=false`, exe), nil
	default:
		return filepath.Join(home, ".config", "autostart", "filebridge.desktop"),
			linuxDesktop(exe, dir), nil
	}
}

// ---- macOS ----

func installDarwin(exe, dir string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	logDir := filepath.Join(home, "Library", "Logs", "FileBridge")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return err
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return err
	}

	plist := darwinPlist(exe, dir, logDir)
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return err
	}

	uid := os.Getuid()
	// 先卸掉同名旧任务，免得 bootstrap 报 already loaded
	_ = exec.Command("launchctl", "bootout",
		fmt.Sprintf("gui/%d/%s", uid, launchLabel)).Run()

	if out, err := exec.Command("launchctl", "bootstrap",
		fmt.Sprintf("gui/%d", uid), plistPath).CombinedOutput(); err != nil {
		// 老系统回退
		if out2, err2 := exec.Command("launchctl", "load", "-w", plistPath).CombinedOutput(); err2 != nil {
			return fmt.Errorf("launchctl bootstrap: %v (%s); load 回退也失败: %v (%s)",
				err, strings.TrimSpace(string(out)), err2, strings.TrimSpace(string(out2)))
		}
	}
	return nil
}

func removeDarwin() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	uid := os.Getuid()
	_ = exec.Command("launchctl", "bootout",
		fmt.Sprintf("gui/%d/%s", uid, launchLabel)).Run()
	_ = exec.Command("launchctl", "remove", launchLabel).Run()
	p := filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist")
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ---- Windows ----

func installWindows(exe, dir string) error {
	val := fmt.Sprintf(`"%s" -open=false`, exe)
	out, err := exec.Command("reg", "add",
		`HKCU\`+winRunKey,
		"/v", winRunName, "/t", "REG_SZ", "/d", val, "/f").CombinedOutput()
	if err != nil {
		return fmt.Errorf("reg add: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func removeWindows() error {
	out, err := exec.Command("reg", "delete",
		`HKCU\`+winRunKey, "/v", winRunName, "/f").CombinedOutput()
	if err == nil {
		return nil
	}
	// 本来就没有：删失败不算错（错误信息会被本地化，所以复查状态而不是匹配字符串）
	if on, _ := autostartStatus(); !on {
		return nil
	}
	return fmt.Errorf("reg delete: %v (%s)", err, strings.TrimSpace(string(out)))
}

// ---- Linux ----

func installLinux(exe, dir string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	d := filepath.Join(home, ".config", "autostart")
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(d, "filebridge.desktop"),
		[]byte(linuxDesktop(exe, dir)), 0o644)
}

func removeLinux() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	p := filepath.Join(home, ".config", "autostart", "filebridge.desktop")
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ---------------------------------------------------------------- 启动

// ================= 桌面快捷方式 =================
//
// 让程序“出现在设备里”，不用每次找命令：
//
//	macOS    生成 ~/Applications/FileBridge.app（真 .app，能拖进 Dock 和启动台），桌面放一个别名
//	Windows  桌面 .lnk（用 PowerShell 的 WScript.Shell 造，不依赖任何第三方）
//	Linux    ~/Desktop 和 ~/.local/share/applications 下的 .desktop
//
// 快捷方式双击时是“再跑一个实例”；如果已经有实例在跑，程序会探测到并
// 直接打开浏览器（main 里处理端口占用），两个入口不会打架。

const shortcutAppName = "FileBridge"

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func psQuote(s string) string { return strings.ReplaceAll(s, "'", "''") }

func runPowerShell(script string) (string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass",
		"-Command", script).CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return trimmed, fmt.Errorf("%v (%s)", err, trimmed)
	}
	return trimmed, nil
}

func runShortcutCommand(cmd string) {
	switch strings.ToLower(strings.TrimSpace(cmd)) {
	case "create", "install", "on", "enable":
		where, err := installShortcut()
		if err != nil {
			log.Fatalf("建不了快捷方式: %v", err)
		}
		fmt.Println("✅ 快捷方式已创建")
		fmt.Printf("   %s\n", where)
		fmt.Println("   双击就能开；macOS 还能把它拖进 Dock")
		fmt.Printf("   撤销：%s -shortcut=remove\n", progName())
	case "remove", "off", "uninstall", "disable":
		if err := removeShortcut(); err != nil {
			log.Fatalf("删不掉快捷方式: %v", err)
		}
		fmt.Println("✅ 快捷方式已删除")
	case "dump":
		lines, err := shortcutDump()
		if err != nil {
			log.Fatal(err)
		}
		for _, l := range lines {
			fmt.Println(l)
		}
	case "status":
		on, where := shortcutStatus()
		if on {
			fmt.Printf("已有快捷方式\n  位置：%s\n", where)
		} else {
			fmt.Printf("没有快捷方式\n  查过：%s\n", where)
		}
	default:
		fmt.Fprintf(os.Stderr, "未知的 -shortcut 值 %q，用 create / remove / status\n", cmd)
		os.Exit(2)
	}
}

func installShortcut() (string, error) {
	exe := exePath()
	switch runtime.GOOS {
	case "darwin":
		return installDarwinShortcut(exe)
	case "windows":
		return installWindowsShortcut(exe)
	default:
		return installLinuxShortcut(exe)
	}
}

func removeShortcut() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		_ = os.Remove(filepath.Join(home, "Desktop", shortcutAppName+".app"))
		return os.RemoveAll(filepath.Join(home, "Applications", shortcutAppName+".app"))
	case "windows":
		_, err := runPowerShell(`$ws = New-Object -ComObject WScript.Shell
$p = Join-Path $ws.SpecialFolders('Desktop') 'FileBridge.lnk'
Remove-Item $p -ErrorAction SilentlyContinue`)
		return err
	default:
		var firstErr error
		for _, p := range []string{
			filepath.Join(home, "Desktop", "FileBridge.desktop"),
			filepath.Join(home, ".local", "share", "applications", "filebridge.desktop"),
		} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
}

func shortcutStatus() (bool, string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return false, err.Error()
	}
	switch runtime.GOOS {
	case "darwin":
		p := filepath.Join(home, "Applications", shortcutAppName+".app")
		_, statErr := os.Stat(p)
		return statErr == nil, p
	case "windows":
		out, _ := runPowerShell(`$ws = New-Object -ComObject WScript.Shell
$p = Join-Path $ws.SpecialFolders('Desktop') 'FileBridge.lnk'
if (Test-Path $p) { 'yes' } else { 'no' }`)
		return strings.TrimSpace(out) == "yes", "Desktop\\FileBridge.lnk"
	default:
		p := filepath.Join(home, "Desktop", "FileBridge.desktop")
		_, statErr := os.Stat(p)
		return statErr == nil, p
	}
}

func shortcutDump() ([]string, error) {
	exe := exePath()
	switch runtime.GOOS {
	case "darwin":
		return []string{
			"Info.plist:\n" + darwinAppPlist(),
			"Contents/MacOS/" + shortcutAppName + ":\n" + darwinShortcutLauncher(exe),
		}, nil
	case "windows":
		return []string{"Windows 用 PowerShell 生成 Desktop\\FileBridge.lnk，指向 " + exe}, nil
	default:
		return []string{"FileBridge.desktop:\n" + linuxShortcutEntry(exe)}, nil
	}
}

// ---- macOS ----

func darwinAppPlist() string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleName</key><string>FileBridge</string>
	<key>CFBundleDisplayName</key><string>FileBridge</string>
	<key>CFBundleIdentifier</key><string>com.filebridge.launcher</string>
	<key>CFBundleVersion</key><string>1.0.0</string>
	<key>CFBundleShortVersionString</key><string>1.0.0</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleExecutable</key><string>FileBridge</string>
	<key>CFBundleIconFile</key><string>AppIcon</string>
	<key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
	<key>LSMinimumSystemVersion</key><string>11.0</string>
	<key>NSHighResolutionCapable</key><true/>
	<key>LSUIElement</key><false/>
</dict>
</plist>
`
}

// 启动器不再指向外部路径，而是启动被复制进 app 里的那份程序，
// 这样 .app 是自包含的：挪走/删掉下载的原文件也不影响桌面图标。
func darwinShortcutLauncher(_ string) string {
	return "#!/bin/sh\n# FileBridge 启动器\n# 数据放用户主目录，别藏进 .app 包里\nexec \"$(dirname \"$0\")/FileBridge-bin\" -open=true -data \"$HOME/FileBridge\"\n"
}

// copyFile 复制文件并保留可执行位。
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func installDarwinShortcut(exe string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	appDir := filepath.Join(home, "Applications", shortcutAppName+".app")
	contents := filepath.Join(appDir, "Contents")
	macOS := filepath.Join(contents, "MacOS")
	if err := os.MkdirAll(macOS, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"),
		[]byte(darwinAppPlist()), 0o644); err != nil {
		return "", err
	}
	// 把程序本体复制进 app，别让桌面图标只是个指向 dist 的快捷方式
	if err := copyFile(exe, filepath.Join(macOS, "FileBridge-bin")); err != nil {
		return "", fmt.Errorf("复制程序到 app 里失败: %w", err)
	}
	if err := os.WriteFile(filepath.Join(macOS, shortcutAppName),
		[]byte(darwinShortcutLauncher(exe)), 0o755); err != nil {
		return "", err
	}

	// 塞个图标，别让它在 Dock 里是一块白板
	if png, readErr := staticFS.ReadFile("static/icon-512.png"); readErr == nil {
		resources := filepath.Join(contents, "Resources")
		if os.MkdirAll(resources, 0o755) == nil {
			tmpPng := filepath.Join(os.TempDir(), "filebridge-icon.png")
			if os.WriteFile(tmpPng, png, 0o644) == nil {
				_ = exec.Command("sips", "-s", "format", "icns", tmpPng,
					"--out", filepath.Join(resources, "AppIcon.icns")).Run()
				_ = os.Remove(tmpPng)
			}
		}
	}

	// 顺手在桌面放个别名（桌面是 iCloud 托管时可能失败，不影响主流程）
	desk := filepath.Join(home, "Desktop")
	if mkErr := os.MkdirAll(desk, 0o755); mkErr == nil {
		link := filepath.Join(desk, shortcutAppName+".app")
		_ = os.Remove(link)
		_ = os.Symlink(appDir, link)
	}
	return appDir, nil
}

// ---- Windows ----

func installWindowsShortcut(exe string) (string, error) {
	dir := filepath.Dir(exe)
	ps := fmt.Sprintf(`$ws = New-Object -ComObject WScript.Shell
$desk = $ws.SpecialFolders('Desktop')
$p = Join-Path $desk 'FileBridge.lnk'
$lnk = $ws.CreateShortcut($p)
$lnk.TargetPath = '%s'
$lnk.WorkingDirectory = '%s'
$lnk.Arguments = '-open=true'
$lnk.Description = 'FileBridge 手机文件互传'
$lnk.Save()
Write-Output $p`, psQuote(exe), psQuote(dir))
	return runPowerShell(ps)
}

// ---- Linux ----

func linuxShortcutEntry(exe string) string {
	quoted := `"` + strings.ReplaceAll(exe, `"`, `\"`) + `"`
	return "[Desktop Entry]\n" +
		"Type=Application\n" +
		"Name=FileBridge\n" +
		"Comment=手机 ⇄ 电脑 文件互传\n" +
		"Exec=" + quoted + " -open=true\n" +
		"Terminal=false\n" +
		"Categories=Utility;Network;\n" +
		"StartupNotify=false\n"
}

func installLinuxShortcut(exe string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	entry := linuxShortcutEntry(exe)
	var made []string
	for _, dir := range []string{
		filepath.Join(home, "Desktop"),
		filepath.Join(home, ".local", "share", "applications"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			continue
		}
		name := "FileBridge.desktop"
		if strings.Contains(dir, "applications") {
			name = "filebridge.desktop"
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(entry), 0o755); err != nil {
			continue
		}
		made = append(made, p)
	}
	if len(made) == 0 {
		return "", errors.New("桌面和应用目录都写不进去")
	}
	return strings.Join(made, "\n   "), nil
}

func cleanupStale() {
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	cut := time.Now().Add(-staleSec * time.Second)
	for _, e := range entries {
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cut) {
			_ = os.Remove(filepath.Join(tmpDir, e.Name()))
		}
	}
}

// probeSelf 判断端口上跑的是不是另一个 FileBridge 实例。
func probeSelf(port int) bool {
	c := &http.Client{Timeout: 900 * time.Millisecond}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/info", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var v struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&v); err != nil {
		return false
	}
	return v.OK
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}

func banner() {
	host := localHostname()
	fmt.Println()
	fmt.Println("  ┌──────────────────────────────────────────────┐")
	fmt.Println("  │   FileBridge  手机 ⇄ 电脑                     │")
	fmt.Println("  └──────────────────────────────────────────────┘")
	fmt.Printf("    电脑本机   http://127.0.0.1:%d\n", port)
	fmt.Printf("    手机打开   http://%s.local:%d\n", host, port)
	for _, ip := range localIPs() {
		fmt.Printf("    备用 IP    http://%s:%d\n", ip, port)
	}
	fmt.Println()
	fmt.Printf("    访问 PIN   %s\n", pin)
	fmt.Printf("    文件目录   %s\n", dataDir)
	fmt.Println("    手机和电脑连同一个 Wi-Fi 就行，Ctrl+C 退出")
	fmt.Println()
}

func main() {
	flag.IntVar(&port, "port", defaultPort, "监听端口")
	flag.StringVar(&dataDir, "data", "", "文件存放目录（默认在程序旁边的 data/）")
	flag.StringVar(&pin, "pin", os.Getenv("FILEBRIDGE_PIN"), "访问 PIN（不填就自动生成，存在文件目录的 .pin 里）")
	flag.BoolVar(&autoOpen, "open", true, "启动后自动打开浏览器（服务器/无界面环境用 -open=false）")
	flag.StringVar(&autostart, "autostart", "", "开机自启管理：install 装 / remove 卸 / status 看状态（装完即退出，不启动服务）")
	flag.StringVar(&shortcut, "shortcut", "", "桌面快捷方式：create 建 / remove 删 / status 看（操作完即退出，不启动服务）")
	flag.Parse()

	// 只管管理类操作、不启动服务
	if autostart != "" {
		runAutostartCommand(autostart)
		return
	}
	if shortcut != "" {
		runShortcutCommand(shortcut)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	base := filepath.Dir(exe)
	if dataDir == "" {
		dataDir = filepath.Join(base, "data")
	}
	// 临时分片放在数据目录里面的隐藏文件夹：不往用户桌面上撒点
	tmpDir = filepath.Join(dataDir, ".uploading")

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		// 程序放在 /Applications、C:\Program Files 这类只读位置时，退到用户目录
		if dataDir != filepath.Join(base, "data") {
			log.Fatalf("建不了文件目录 %s: %v", dataDir, err)
		}
		home, herr := os.UserHomeDir()
		if herr != nil {
			log.Fatalf("建不了文件目录 %s: %v", dataDir, err)
		}
		dataDir = filepath.Join(home, "FileBridge")
		tmpDir = filepath.Join(dataDir, ".uploading")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			log.Fatalf("建不了文件目录 %s: %v", dataDir, err)
		}
		fmt.Printf("⚠️  程序所在目录不能写，文件改放：%s\n\n", dataDir)
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		log.Fatalf("建不了临时目录 %s: %v", tmpDir, err)
	}

	if pin == "off" || pin == "none" {
		pin = "" // 明确关掉
	} else if pin == "" {
		pin = loadOrCreatePIN(dataDir)
	}

	cleanupStale()

	srv := &http.Server{
		Handler:           http.HandlerFunc(handler),
		ReadHeaderTimeout: 10 * time.Second,
		// 不设 WriteTimeout：大文件下载/上传要跑很久
	}

	url := fmt.Sprintf("http://127.0.0.1:%d/", port)

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		// 端口被占：如果占着的是另一个 FileBridge（双击了两次快捷方式、或者自启已经在跑），
		// 不报错，直接把页面打开。
		if probeSelf(port) {
			fmt.Printf("FileBridge 已经在跑了（端口 %d），直接给你打开页面。\n", port)
			if autoOpen {
				openBrowser(url)
			}
			return
		}
		log.Fatalf("端口 %d 用不了: %v", port, err)
	}

	banner()
	if autoOpen {
		go func() {
			time.Sleep(300 * time.Millisecond)
			openBrowser(url)
		}()
	}

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

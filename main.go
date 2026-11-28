// ArrListServer: shares the sonarr_*.json / radarr_*.json list files that sit
// next to this program (loose or inside .zip files) over HTTP, so Sonarr's
// "Custom List" and Radarr's "StevenLu Custom" import lists can read them,
// and opens a control panel in the browser.
//
// Standard library only. Build for Windows (no console window) with:
//
//	GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui" -o ArrListServer.exe
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed ui.html
var uiHTML string

const (
	appName       = "ArrListServer"
	appVersion    = "2.0"
	firstPort     = 8787
	portAttempts  = 100
	maxFileBytes  = 200 << 20
	summaryName   = "list_urls.txt"
	optionalToken = "series_level_optional"
	maxLog        = 300
)

type listKind string

const (
	sonarr listKind = "sonarr"
	radarr listKind = "radarr"
)

// Groups of served lists.
const (
	groupMain     = "main"     // all regular files merged
	groupOptional = "optional" // all optional files merged
	groupBoth     = "both"     // main + optional merged
	groupFile     = "file"     // a single file
)

type listFile struct {
	Name     string
	Kind     listKind
	Source   string // "folder", the zip name, or "combined"
	Group    string
	Files    int    // for combined lists: how many files went in
	Warning  string // bad entries that were left out
	Optional bool
	Body     []byte
	Entries  []json.RawMessage
	IDs      []string
}

type skipped struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Reason string `json:"reason"`
}

type fetchInfo struct {
	Time   time.Time `json:"time"`
	Client string    `json:"client"`
	Agent  string    `json:"agent"`
}

type logEntry struct {
	Time   time.Time `json:"time"`
	Client string    `json:"client"`
	Method string    `json:"method"`
	Path   string    `json:"path"`
	Status int       `json:"status"`
	Agent  string    `json:"agent"`
}

type app struct {
	dir   string
	token string
	stop  chan struct{}

	mu        sync.Mutex
	port      int
	lanIP     string
	otherIPs  []string
	files     []*listFile // individual files, sorted
	combined  []*listFile
	served    map[string]*listFile
	skips     []skipped
	scannedAt time.Time
	lastFetch map[string]fetchInfo
	log       []logEntry
	stopOnce  sync.Once
}

var (
	listNameRe = regexp.MustCompile(`(?i)^(sonarr|radarr)_.+\.json$`)
	imdbRe     = regexp.MustCompile(`^tt\d+$`)
)

func main() {
	noBrowser := flag.Bool("no-browser", false, "don't open the control panel in the browser")
	flag.Parse()

	dir, err := programDir()
	if err != nil {
		fatal("Could not work out which folder this program is in:\n" + err.Error())
	}

	a := &app{dir: dir, token: randomToken(), stop: make(chan struct{}), lastFetch: map[string]fetchInfo{}}

	ln, port, existing, err := listen(dir)
	if existing != "" {
		// Already running for this folder: just show its control panel again.
		fmt.Println("Already running, opening the control panel:", existing)
		if !*noBrowser {
			openBrowser(existing)
		}
		return
	}
	if err != nil {
		fatal(err.Error())
	}
	a.port = port
	a.rescan()

	srv := &http.Server{Handler: a, ReadHeaderTimeout: 15 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	panel := fmt.Sprintf("http://localhost:%d/", port)
	fmt.Println("Control panel:", panel)
	if !*noBrowser {
		openBrowser(panel)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	select {
	case err := <-serveErr:
		fatal("The web server stopped unexpectedly:\n" + err.Error())
	case <-sig:
	case <-a.stop:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = srv.Shutdown(ctx)
	cancel()
	fmt.Println("Stopped.")
}

func programDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Dir(exe), nil
}

func randomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}

// ---------------------------------------------------------------- scanning

// rescan reads the folder again and rebuilds every served list.
func (a *app) rescan() {
	files, skips := scanFolder(a.dir)
	var combined []*listFile
	for _, k := range []listKind{sonarr, radarr} {
		var main, opt []*listFile
		for _, f := range files {
			if f.Kind != k {
				continue
			}
			if f.Optional {
				opt = append(opt, f)
			} else {
				main = append(main, f)
			}
		}
		if len(main) > 0 {
			combined = append(combined, merge("all_"+string(k)+".json", k, groupMain, main))
		}
		if len(opt) > 0 {
			combined = append(combined, merge("all_"+string(k)+"_optional.json", k, groupOptional, opt))
		}
		if len(main) > 0 && len(opt) > 0 {
			combined = append(combined, merge("all_"+string(k)+"_main_and_optional.json", k, groupBoth, append(append([]*listFile{}, main...), opt...)))
		}
	}
	served := map[string]*listFile{}
	for _, f := range combined {
		served[f.Name] = f
	}
	for _, f := range files {
		served[f.Name] = f
	}
	lan, others := detectLANIPs()

	a.mu.Lock()
	a.files, a.combined, a.served, a.skips = files, combined, served, skips
	a.lanIP, a.otherIPs = lan, others
	a.scannedAt = time.Now()
	summary := a.summaryLocked()
	a.mu.Unlock()

	nl := "\n"
	if runtime.GOOS == "windows" {
		nl = "\r\n"
	}
	_ = os.WriteFile(filepath.Join(a.dir, summaryName), []byte(strings.ReplaceAll(summary, "\n", nl)), 0o644)
	fmt.Printf("Scanned %s: %d files OK, %d skipped\n", a.dir, len(files), len(skips))
}

func scanFolder(dir string) ([]*listFile, []skipped) {
	var files []*listFile
	var skips []skipped
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, []skipped{{Name: dir, Source: "folder", Reason: "could not read the folder: " + err.Error()}}
	}

	var loose, zips []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch name := e.Name(); {
		case listNameRe.MatchString(name):
			loose = append(loose, name)
		case strings.EqualFold(filepath.Ext(name), ".zip"):
			zips = append(zips, name)
		}
	}
	sort.Strings(loose)
	sort.Strings(zips)

	seen := map[string]string{}
	add := func(name, source string, data []byte, readErr error) {
		if readErr != nil {
			skips = append(skips, skipped{name, source, readErr.Error()})
			return
		}
		key := strings.ToLower(name)
		if prev, ok := seen[key]; ok {
			skips = append(skips, skipped{name, source, "a file with the same name was already loaded from " + where(prev)})
			return
		}
		f, reason := parseList(name, source, data)
		if f == nil {
			skips = append(skips, skipped{name, source, reason})
			return
		}
		seen[key] = source
		files = append(files, f)
	}

	for _, name := range loose {
		data, err := readFileCapped(filepath.Join(dir, name))
		add(name, "folder", data, err)
	}
	for _, zname := range zips {
		zr, err := zip.OpenReader(filepath.Join(dir, zname))
		if err != nil {
			skips = append(skips, skipped{zname, "folder", "not a readable zip file: " + err.Error()})
			continue
		}
		for _, zf := range zr.File {
			if zf.FileInfo().IsDir() || strings.Contains(zf.Name, "__MACOSX") {
				continue
			}
			base := path.Base(strings.ReplaceAll(zf.Name, `\`, "/"))
			if strings.HasPrefix(base, "._") || !listNameRe.MatchString(base) {
				continue
			}
			data, err := readZipEntry(zf)
			add(base, zname, data, err)
		}
		zr.Close()
	}

	sort.SliceStable(files, func(i, j int) bool {
		if files[i].Kind != files[j].Kind {
			return files[i].Kind == sonarr
		}
		if files[i].Optional != files[j].Optional {
			return !files[i].Optional
		}
		return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
	})
	return files, skips
}

func where(source string) string {
	if source == "folder" {
		return "the folder"
	}
	return source
}

func readFileCapped(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("could not read file: %w", err)
	}
	defer f.Close()
	return readCapped(f)
}

func readZipEntry(zf *zip.File) ([]byte, error) {
	if zf.Flags&0x1 != 0 {
		return nil, errors.New("the file in the zip is password-protected")
	}
	rc, err := zf.Open()
	if err != nil {
		return nil, fmt.Errorf("could not read from zip: %w", err)
	}
	defer rc.Close()
	return readCapped(rc)
}

func readCapped(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("could not read file: %w", err)
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("file is larger than %d MB", maxFileBytes>>20)
	}
	return data, nil
}

// parseList validates a list file. It returns nil and a reason if the file is
// unusable. A file with some bad entries is kept, minus those entries.
func parseList(name, source string, data []byte) (*listFile, string) {
	kind := sonarr
	if strings.HasPrefix(strings.ToLower(name), "radarr") {
		kind = radarr
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, describeJSONError(data, err)
	}
	f := &listFile{
		Name: name, Kind: kind, Source: source, Group: groupFile, Files: 1,
		Optional: strings.Contains(strings.ToLower(name), optionalToken),
	}
	var firstBad string
	bad := 0
	for i, r := range raw {
		id, problem := validateEntry(kind, r)
		if problem != "" {
			bad++
			if firstBad == "" {
				firstBad = fmt.Sprintf("entry #%d %s", i+1, problem)
			}
			continue
		}
		f.Entries = append(f.Entries, r)
		f.IDs = append(f.IDs, id)
	}
	if len(raw) > 0 && len(f.Entries) == 0 {
		want := `{"title": "...", "tvdbId": 12345}`
		if kind == radarr {
			want = `{"title": "...", "imdb_id": "tt1234567"}`
		}
		return nil, fmt.Sprintf("no valid %s entries (%s). Expected items like %s", kind, firstBad, want)
	}
	if f.Entries == nil {
		f.Entries = []json.RawMessage{}
	}
	if bad == 0 {
		f.Body = data
	} else {
		f.Body, _ = json.Marshal(f.Entries)
		f.Warning = fmt.Sprintf("%d bad %s left out (first: %s)", bad, plural(bad, "entry", "entries"), firstBad)
	}
	return f, ""
}

func validateEntry(kind listKind, r json.RawMessage) (id, problem string) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(r, &obj); err != nil || obj == nil {
		return "", "is not a {...} object"
	}
	var title string
	if t, ok := obj["title"]; !ok || json.Unmarshal(t, &title) != nil {
		return "", `has no "title" text`
	}
	if kind == sonarr {
		v, ok := obj["tvdbId"]
		if !ok {
			return "", `has no "tvdbId"`
		}
		var n json.Number
		if json.Unmarshal(v, &n) != nil {
			return "", fmt.Sprintf(`has a "tvdbId" that is not a number (%s)`, v)
		}
		i, err := n.Int64()
		if err != nil || i <= 0 {
			return "", fmt.Sprintf(`has a "tvdbId" that is not a whole positive number (%s)`, n)
		}
		return n.String(), ""
	}
	v, ok := obj["imdb_id"]
	if !ok {
		return "", `has no "imdb_id"`
	}
	var imdb string
	if json.Unmarshal(v, &imdb) != nil || !imdbRe.MatchString(imdb) {
		return "", fmt.Sprintf(`has an "imdb_id" that doesn't look like "tt1234567" (%s)`, v)
	}
	return imdb, ""
}

func describeJSONError(data []byte, err error) string {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case len(bytes.TrimSpace(data)) == 0:
		return "the file is empty"
	case errors.As(err, &syn):
		line := 1 + bytes.Count(data[:min(int(syn.Offset), len(data))], []byte("\n"))
		return fmt.Sprintf("broken JSON near line %d: %v", line, syn)
	case errors.As(err, &typ):
		return fmt.Sprintf("must be a JSON array [ ... ] but the file contains a JSON %s", typ.Value)
	default:
		return "broken JSON: " + err.Error()
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// merge combines files into one list, removing duplicate IDs (first one wins).
func merge(name string, kind listKind, group string, files []*listFile) *listFile {
	c := &listFile{Name: name, Kind: kind, Source: "combined", Group: group, Files: len(files), Entries: []json.RawMessage{}}
	seen := map[string]bool{}
	for _, f := range files {
		for i, e := range f.Entries {
			if seen[f.IDs[i]] {
				continue
			}
			seen[f.IDs[i]] = true
			c.Entries = append(c.Entries, e)
			c.IDs = append(c.IDs, f.IDs[i])
		}
	}
	c.Body, _ = json.Marshal(c.Entries)
	return c
}

// ---------------------------------------------------------------- network

// listen opens the first free port. If a port is taken by this same program
// serving this same folder, it returns that instance's control panel URL.
func listen(dir string) (net.Listener, int, string, error) {
	var lastErr error
	for p := firstPort; p < firstPort+portAttempts; p++ {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err == nil {
			return ln, p, "", nil
		}
		lastErr = err
		if isOurs(p, dir) {
			return nil, 0, fmt.Sprintf("http://localhost:%d/", p), nil
		}
	}
	return nil, 0, "", fmt.Errorf("Could not open any network port between %d and %d.\n%v", firstPort, firstPort+portAttempts-1, lastErr)
}

func isOurs(port int, dir string) bool {
	c := http.Client{Timeout: 700 * time.Millisecond}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var p struct{ App, Dir string }
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&p) != nil {
		return false
	}
	return p.App == appName && strings.EqualFold(filepath.Clean(p.Dir), filepath.Clean(dir))
}

// detectLANIPs returns this computer's main LAN IPv4 address plus any others.
func detectLANIPs() (string, []string) {
	primary := ""
	// "Connecting" a UDP socket sends nothing; it just asks the OS which local
	// address it would use to reach the internet, i.e. the real LAN address.
	if c, err := net.Dial("udp4", "8.8.8.8:80"); err == nil {
		if a, ok := c.LocalAddr().(*net.UDPAddr); ok && usableIP(a.IP) {
			primary = a.IP.String()
		}
		c.Close()
	}
	var others []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, ad := range addrs {
			ipn, ok := ad.(*net.IPNet)
			if !ok || !usableIP(ipn.IP) {
				continue
			}
			s := ipn.IP.String()
			if s == primary {
				continue
			}
			if primary == "" && ipn.IP.IsPrivate() {
				primary = s
				continue
			}
			others = append(others, s)
		}
	}
	if primary == "" && len(others) > 0 {
		primary, others = others[0], others[1:]
	}
	return primary, others
}

func usableIP(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() && !ip4.IsUnspecified()
}

// ---------------------------------------------------------------- http

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/" || p == "/favicon.ico" || strings.HasPrefix(p, "/api/") {
		a.serveUI(w, r)
		return
	}

	name := strings.TrimPrefix(p, "/")
	a.mu.Lock()
	f, ok := a.served[name]
	a.mu.Unlock()

	status := http.StatusOK
	switch {
	case !ok:
		status = http.StatusNotFound
		http.Error(w, "Not found. Only the Sonarr/Radarr list files are served here.", status)
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		status = http.StatusMethodNotAllowed
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", status)
	default:
		h := w.Header()
		h.Set("Content-Type", "application/json; charset=utf-8")
		h.Set("Content-Length", fmt.Sprint(len(f.Body)))
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			w.Write(f.Body)
		}
	}
	a.record(r, name, status)
}

func (a *app) record(r *http.Request, name string, status int) {
	client, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		client = r.RemoteAddr
	}
	agent := friendlyAgent(r.UserAgent())
	now := time.Now()
	if name == "" {
		name = "/"
	}

	a.mu.Lock()
	a.log = append(a.log, logEntry{now, client, r.Method, name, status, agent})
	if len(a.log) > maxLog {
		a.log = a.log[len(a.log)-maxLog:]
	}
	if status == http.StatusOK && r.Method == http.MethodGet {
		a.lastFetch[name] = fetchInfo{now, client, agent}
	}
	a.mu.Unlock()
	fmt.Printf("%s  %-15s  %s %s  %d  [%s]\n", now.Format("2006-01-02 15:04:05"), client, r.Method, name, status, agent)
}

func friendlyAgent(ua string) string {
	l := strings.ToLower(ua)
	switch {
	case strings.Contains(l, "sonarr"):
		return "Sonarr"
	case strings.Contains(l, "radarr"):
		return "Radarr"
	case ua == "":
		return "unknown"
	case len(ua) > 40:
		return ua[:40] + "..."
	}
	return ua
}

// serveUI serves the control panel and its API, to this computer only.
func (a *app) serveUI(w http.ResponseWriter, r *http.Request) {
	if !isLoopback(r.RemoteAddr) || !isLocalHost(r.Host) {
		http.Error(w, "Not found. Only the Sonarr/Radarr list files are served here.", http.StatusNotFound)
		a.record(r, strings.TrimPrefix(r.URL.Path, "/"), http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")

	switch r.URL.Path {
	case "/":
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data:")
		io.WriteString(w, strings.Replace(uiHTML, "{{TOKEN}}", a.token, 1))
	case "/favicon.ico":
		h.Set("Content-Type", "image/svg+xml")
		io.WriteString(w, faviconSVG)
	case "/api/ping":
		writeJSON(w, map[string]string{"app": appName, "version": appVersion, "dir": a.dir})
	case "/api/state":
		writeJSON(w, a.state())
	case "/api/rescan", "/api/stop":
		if r.Method != http.MethodPost || r.Header.Get("X-Token") != a.token {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/api/rescan" {
			a.rescan()
			writeJSON(w, a.state())
			return
		}
		writeJSON(w, map[string]bool{"stopped": true})
		a.stopOnce.Do(func() {
			go func() { time.Sleep(300 * time.Millisecond); close(a.stop) }()
		})
	default:
		http.NotFound(w, r)
	}
}

func isLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isLocalHost guards the panel against DNS-rebinding tricks.
func isLocalHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

type listView struct {
	Name      string     `json:"name"`
	Path      string     `json:"path"`
	Kind      listKind   `json:"kind"`
	Group     string     `json:"group"`
	Source    string     `json:"source"`
	Count     int        `json:"count"`
	Files     int        `json:"files"`
	Warning   string     `json:"warning,omitempty"`
	Optional  bool       `json:"optional"`
	LastFetch *fetchInfo `json:"lastFetch"`
}

func (a *app) state() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	view := func(fs []*listFile) []listView {
		out := []listView{}
		for _, f := range fs {
			v := listView{f.Name, url.PathEscape(f.Name), f.Kind, f.Group, f.Source, len(f.Entries), f.Files, f.Warning, f.Optional, nil}
			if lf, ok := a.lastFetch[f.Name]; ok {
				v.LastFetch = &lf
			}
			out = append(out, v)
		}
		return out
	}
	logCopy := append([]logEntry{}, a.log...)
	skips := append([]skipped{}, a.skips...)
	return map[string]any{
		"app": appName, "version": appVersion, "dir": a.dir, "port": a.port,
		"lanIP": a.lanIP, "otherIPs": a.otherIPs, "scannedAt": a.scannedAt, "now": time.Now(),
		"combined": view(a.combined), "files": view(a.files), "skipped": skips, "log": logCopy,
	}
}

// summaryLocked is the text saved to list_urls.txt. Caller holds a.mu.
func (a *app) summaryLocked() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	lan := a.lanIP
	if lan == "" {
		lan = "YOUR-PC-IP"
	}
	urls := func(f *listFile) {
		p := url.PathEscape(f.Name)
		w("  [This PC]  http://localhost:%d/%s", a.port, p)
		w("  [Network]  http://%s:%d/%s", lan, a.port, p)
		w("  [Docker]   http://host.docker.internal:%d/%s", a.port, p)
	}
	label := map[string]string{groupMain: "main list", groupOptional: "optional list", groupBoth: "main + optional in one list"}
	w("Sonarr / Radarr list URLs (ArrListServer, port %d)", a.port)
	w("These only work while ArrListServer is running.")
	w("  [This PC] = Sonarr/Radarr installed normally on this computer")
	w("  [Network] = Sonarr/Radarr on another device or a NAS")
	w("  [Docker]  = Sonarr/Radarr in Docker on this computer")
	w("")
	w("==== COMBINED LISTS ====")
	for _, c := range a.combined {
		w("")
		w("%s %s: %s (%d %s, duplicates removed)", strings.ToUpper(string(c.Kind)), label[c.Group], c.Name, len(c.Entries), unit(c.Kind, len(c.Entries)))
		urls(c)
	}
	w("")
	w("==== INDIVIDUAL FILES ====")
	for _, f := range a.files {
		w("")
		w("%s %s (%d %s)", strings.ToUpper(string(f.Kind)), f.Name, len(f.Entries), unit(f.Kind, len(f.Entries)))
		urls(f)
	}
	w("")
	w("Sonarr: Settings > Import Lists > + > Custom List > List URL (set Monitor to None first).")
	w("Radarr: Settings > Lists > + > StevenLu Custom > URL.")
	w("Then in each: System > Tasks > Import List Sync.")
	return b.String()
}

func unit(k listKind, n int) string {
	if k == sonarr {
		return plural(n, "show", "shows")
	}
	return plural(n, "movie", "movies")
}

const faviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="7" fill="#2563eb"/><path d="M8 11h16M8 16h16M8 21h10" stroke="#fff" stroke-width="2.6" stroke-linecap="round"/></svg>`

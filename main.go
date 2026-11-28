// ArrListServer: shares the sonarr_*.json / radarr_*.json list files that sit
// next to this program (loose or inside .zip files) over HTTP, so Sonarr's
// "Custom List" and Radarr's "StevenLu Custom" import lists can read them.
//
// Standard library only. Build for Windows with:
//
//	GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o ArrListServer.exe
package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	firstPort     = 8787
	portAttempts  = 100
	maxFileBytes  = 200 << 20 // refuse absurdly large entries
	summaryName   = "list_urls.txt"
	optionalToken = "series_level_optional"
)

type listKind string

const (
	sonarr listKind = "sonarr"
	radarr listKind = "radarr"
)

type listFile struct {
	Name     string            // served name, e.g. sonarr_kstw_2006_2007.json
	Kind     listKind          // sonarr or radarr
	Source   string            // where it came from, for messages
	Body     []byte            // what gets served
	Entries  []json.RawMessage // the valid entries
	IDs      []string          // tvdbId / imdb_id per entry (same order)
	Optional bool              // name contains series_level_optional
}

var (
	listNameRe = regexp.MustCompile(`(?i)^(sonarr|radarr)_.+\.json$`)
	imdbRe     = regexp.MustCompile(`^tt\d+$`)
	stdin      = bufio.NewReader(os.Stdin)
	nl         = "\n"
)

func main() {
	if runtime.GOOS == "windows" {
		nl = "\r\n"
	}
	if err := run(); err != nil {
		fmt.Println()
		fmt.Println("ERROR:", err)
		pause()
		os.Exit(1)
	}
}

func run() error {
	dir, err := programDir()
	if err != nil {
		return fmt.Errorf("could not work out which folder this program is in: %w", err)
	}

	fmt.Println("Sonarr / Radarr list server")
	fmt.Println("Looking for sonarr_*.json and radarr_*.json in:")
	fmt.Println("  " + dir)
	fmt.Println()

	files := scanFolder(dir)
	if len(files) == 0 {
		return errors.New("no usable sonarr_*.json or radarr_*.json files were found in this folder (or in .zip files in it).\n" +
			"Put this program in the same folder as your list files and run it again")
	}

	includeOptional := false
	if hasOptional(files) {
		fmt.Println()
		includeOptional = askYesNo("Include the \"series_level_optional\" files in the combined all_sonarr.json? [y/N]: ")
	}

	served := map[string]*listFile{} // URL path (without leading /) -> file
	var combined []*listFile
	for _, k := range []listKind{sonarr, radarr} {
		if c := buildCombined(k, files, includeOptional); c != nil {
			combined = append(combined, c)
			served[c.Name] = c
		}
	}
	for _, f := range files {
		served[f.Name] = f
	}

	ln, port, err := listen()
	if err != nil {
		return err
	}

	lanIP, otherIPs := detectLANIPs()
	summary := buildSummary(port, lanIP, otherIPs, combined, files, includeOptional)

	fmt.Println()
	fmt.Print(summary)
	summaryPath := filepath.Join(dir, summaryName)
	if err := os.WriteFile(summaryPath, []byte(strings.ReplaceAll(summary, "\n", nl)), 0o644); err != nil {
		fmt.Printf("(Could not save %s: %v)\n", summaryPath, err)
	} else {
		fmt.Printf("These URLs were also saved to: %s\n", summaryPath)
	}
	fmt.Println()
	fmt.Println("Request log (each time Sonarr/Radarr fetches a list it shows up here):")

	logs := startLogger()
	srv := &http.Server{
		Handler:           handler(served, logs),
		ReadHeaderTimeout: 15 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	sig := make(chan os.Signal, 1)
	// Ctrl+C arrives as os.Interrupt. Closing the console window on Windows
	// (and closing Terminal on Mac) arrives as SIGTERM / SIGHUP.
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)

	select {
	case err := <-serveErr:
		return fmt.Errorf("the web server stopped unexpectedly: %w", err)
	case s := <-sig:
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
		time.Sleep(50 * time.Millisecond) // let the last log lines print
		fmt.Println()
		fmt.Println("Stopped. Sonarr/Radarr can no longer reach the lists.")
		if s == os.Interrupt {
			pause()
		}
	}
	return nil
}

// programDir is the folder containing the executable (not the working dir).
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

// ---------------------------------------------------------------- scanning

func scanFolder(dir string) []*listFile {
	entries, err := os.ReadDir(dir)
	if err != nil {
		fmt.Println("  Could not read the folder:", err)
		return nil
	}

	var loose, zips []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case listNameRe.MatchString(name):
			loose = append(loose, name)
		case strings.EqualFold(filepath.Ext(name), ".zip"):
			zips = append(zips, name)
		}
	}
	sort.Strings(loose)
	sort.Strings(zips)

	var files []*listFile
	seen := map[string]string{} // lower-case name -> source
	add := func(name, source string, data []byte) {
		key := strings.ToLower(name)
		if prev, ok := seen[key]; ok {
			fmt.Printf("  SKIPPED  %-52s duplicate name, already loaded from %s\n", name+" ("+source+")", prev)
			return
		}
		f, msg := parseList(name, source, data)
		if f == nil {
			fmt.Printf("  SKIPPED  %-52s %s\n", displayName(name, source), msg)
			return
		}
		seen[key] = source
		files = append(files, f)
		line := fmt.Sprintf("  OK       %-52s %d %s", displayName(name, source), len(f.Entries), unit(f.Kind, len(f.Entries)))
		if msg != "" {
			line += "  (" + msg + ")"
		}
		fmt.Println(line)
	}

	for _, name := range loose {
		data, err := readLimited(filepath.Join(dir, name))
		if err != nil {
			fmt.Printf("  SKIPPED  %-52s could not read file: %v\n", name, err)
			continue
		}
		add(name, "folder", data)
	}

	for _, zname := range zips {
		zr, err := zip.OpenReader(filepath.Join(dir, zname))
		if err != nil {
			fmt.Printf("  SKIPPED  %-52s not a readable zip file: %v\n", zname, err)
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
			if err != nil {
				fmt.Printf("  SKIPPED  %-52s could not read from zip: %v\n", displayName(base, zname), err)
				continue
			}
			add(base, zname, data)
		}
		zr.Close()
	}

	sort.SliceStable(files, func(i, j int) bool {
		if files[i].Kind != files[j].Kind {
			return files[i].Kind == sonarr
		}
		return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
	})
	return files
}

func displayName(name, source string) string {
	if source == "folder" {
		return name
	}
	return name + " (in " + source + ")"
}

func unit(k listKind, n int) string {
	if k == sonarr {
		if n == 1 {
			return "show"
		}
		return "shows"
	}
	if n == 1 {
		return "movie"
	}
	return "movies"
}

func readLimited(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readCapped(f)
}

func readZipEntry(zf *zip.File) ([]byte, error) {
	if zf.Flags&0x1 != 0 {
		return nil, errors.New("file is password-protected")
	}
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return readCapped(rc)
}

func readCapped(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("file is larger than %d MB", maxFileBytes>>20)
	}
	return data, nil
}

// parseList validates a list file. It returns nil and a reason if the file is
// unusable. A file with some bad entries is kept, minus those entries, and the
// returned message says how many were dropped.
func parseList(name, source string, data []byte) (*listFile, string) {
	kind := sonarr
	if strings.HasPrefix(strings.ToLower(name), "radarr") {
		kind = radarr
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // UTF-8 BOM

	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, describeJSONError(data, err)
	}

	f := &listFile{
		Name:     name,
		Kind:     kind,
		Source:   source,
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

	msg := ""
	if bad == 0 {
		f.Body = data
	} else {
		f.Body, _ = json.Marshal(f.Entries)
		msg = fmt.Sprintf("WARNING: %d bad %s left out, first: %s", bad, plural(bad, "entry", "entries"), firstBad)
	}
	if len(raw) == 0 {
		msg = "empty list"
	}
	return f, msg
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
		var n json.Number
		v, ok := obj["tvdbId"]
		if !ok {
			return "", `has no "tvdbId"`
		}
		if json.Unmarshal(v, &n) != nil {
			return "", fmt.Sprintf(`has a "tvdbId" that is not a number (%s)`, v)
		}
		i, err := n.Int64()
		if err != nil || i <= 0 {
			return "", fmt.Sprintf(`has a "tvdbId" that is not a whole positive number (%s)`, n)
		}
		return n.String(), ""
	}
	var imdb string
	v, ok := obj["imdb_id"]
	if !ok {
		return "", `has no "imdb_id"`
	}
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
		return "file is empty"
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

func hasOptional(files []*listFile) bool {
	for _, f := range files {
		if f.Optional {
			return true
		}
	}
	return false
}

func askYesNo(prompt string) bool {
	fmt.Print(prompt)
	line, _ := stdin.ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	yes := ans == "y" || ans == "yes"
	if yes {
		fmt.Println("  -> Yes, optional files will be included.")
	} else {
		fmt.Println("  -> No, optional files are left out of the combined list (still available on their own).")
	}
	return yes
}

// buildCombined merges every file of one kind, removing duplicate IDs.
func buildCombined(kind listKind, files []*listFile, includeOptional bool) *listFile {
	c := &listFile{Name: "all_" + string(kind) + ".json", Kind: kind, Source: "combined"}
	seen := map[string]bool{}
	used := 0
	for _, f := range files {
		if f.Kind != kind || (f.Optional && !includeOptional) {
			continue
		}
		used++
		for i, e := range f.Entries {
			if seen[f.IDs[i]] {
				continue
			}
			seen[f.IDs[i]] = true
			c.Entries = append(c.Entries, e)
			c.IDs = append(c.IDs, f.IDs[i])
		}
	}
	if used == 0 {
		return nil
	}
	if c.Entries == nil {
		c.Entries = []json.RawMessage{}
	}
	c.Body, _ = json.Marshal(c.Entries)
	c.Source = fmt.Sprintf("%d files", used)
	return c
}

// ---------------------------------------------------------------- network

func listen() (net.Listener, int, error) {
	var lastErr error
	for p := firstPort; p < firstPort+portAttempts; p++ {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err == nil {
			if p != firstPort {
				fmt.Printf("\nPort %d is already in use, using port %d instead.\n", firstPort, p)
			}
			return ln, p, nil
		}
		lastErr = err
	}
	return nil, 0, fmt.Errorf("could not open any port between %d and %d: %v", firstPort, firstPort+portAttempts-1, lastErr)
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
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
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

// ---------------------------------------------------------------- summary

func buildSummary(port int, lanIP string, otherIPs []string, combined, files []*listFile, includeOptional bool) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	lanHost := lanIP
	if lanHost == "" {
		lanHost = "YOUR-PC-IP"
	}
	urls := func(f *listFile) {
		p := url.PathEscape(f.Name)
		w("  [This PC]  http://localhost:%d/%s", port, p)
		w("  [Network]  http://%s:%d/%s", lanHost, port, p)
		w("  [Docker]   http://host.docker.internal:%d/%s", port, p)
	}
	bar := strings.Repeat("=", 74)

	w(bar)
	w(" SONARR / RADARR LIST SERVER is running on port %d", port)
	w(bar)
	w("")
	w("Each URL comes in three versions. Use the one that matches where")
	w("Sonarr/Radarr runs:")
	w("  [This PC]  Sonarr/Radarr installed normally on this same computer")
	w("  [Network]  Sonarr/Radarr on another device or a NAS")
	w("  [Docker]   Sonarr/Radarr in Docker on this computer")
	if lanIP == "" {
		w("")
		w("  NOTE: could not detect this computer's network IP. Replace YOUR-PC-IP")
		w("  with it (Windows: run 'ipconfig', look for IPv4 Address).")
	}
	w("")
	w("---- COMBINED LISTS (most people only need these two) " + strings.Repeat("-", 20))
	for _, c := range combined {
		w("")
		title := "SONARR"
		if c.Kind == radarr {
			title = "RADARR"
		}
		extra := ""
		if c.Kind == sonarr && hasOptional(files) {
			if includeOptional {
				extra = ", optional files included"
			} else {
				extra = ", optional files left out"
			}
		}
		w("%s  %s  (%d %s, duplicates removed, from %s%s)", title, c.Name, len(c.Entries), unit(c.Kind, len(c.Entries)), c.Source, extra)
		urls(c)
	}
	w("")
	w("---- INDIVIDUAL FILES " + strings.Repeat("-", 52))
	for _, f := range files {
		w("")
		w("%s  %s  (%d %s)", strings.ToUpper(string(f.Kind)), displayName(f.Name, f.Source), len(f.Entries), unit(f.Kind, len(f.Entries)))
		urls(f)
	}
	if len(otherIPs) > 0 {
		w("")
		w("If the [Network] address doesn't work from your other device, this")
		w("computer also has: %s (swap it in for %s)", strings.Join(otherIPs, ", "), lanHost)
	}
	w("")
	w("---- WHERE TO PASTE " + strings.Repeat("-", 54))
	w("")
	w("SONARR: Settings > Import Lists > + > Custom List (under Advanced List)")
	w("        > paste into \"List URL\".")
	w("        Set \"Monitor\" to \"None\" FIRST, so it doesn't start searching for")
	w("        thousands of episodes. Pick a Root Folder + Quality Profile, Save.")
	w("RADARR: Settings > Lists > + > StevenLu Custom > paste into \"URL\", Save.")
	w("")
	w("THEN, in each app: System > Tasks > Import List Sync > click run (the")
	w("circular arrows). Watch the request log in this window to see the fetch.")
	w("")
	w(bar)
	w(" Leave this window open until Sonarr/Radarr have finished syncing,")
	w(" then close it.")
	w(bar)
	return b.String()
}

// ---------------------------------------------------------------- http

// startLogger prints log lines from a background goroutine, so a paused
// console (e.g. text selected in a Windows console) never stalls a request.
func startLogger() chan<- string {
	ch := make(chan string, 1000)
	go func() {
		for line := range ch {
			fmt.Println(line)
		}
	}()
	return ch
}

func handler(served map[string]*listFile, logs chan<- string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		f, ok := served[name]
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

		client, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			client = r.RemoteAddr
		}
		ua := r.UserAgent()
		if len(ua) > 40 {
			ua = ua[:40] + "..."
		}
		what := name
		if what == "" {
			what = "/"
		}
		result := "sent"
		if status != http.StatusOK {
			result = fmt.Sprintf("REFUSED (%d)", status)
		}
		line := fmt.Sprintf("  %s  %-15s  %s %s  %s  [%s]", time.Now().Format("2006-01-02 15:04:05"), client, r.Method, what, result, ua)
		select {
		case logs <- line:
		default: // console is stuck; drop the line rather than block
		}
	})
}

func pause() {
	fmt.Println()
	fmt.Print("Press Enter to close...")
	stdin.ReadString('\n')
}

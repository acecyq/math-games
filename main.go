// Nekoda Forge Space serves the tuition centre's canvas math games
// behind a shared forge code.
//
//	CGO_ENABLED=0 go run .
//
// CGO_ENABLED=0 keeps the build on Go's own linker. This Mac's dyld
// rejects the cgo-linked binary from Go 1.21.
//
// Set NEKODA_ACCESS_CODE to choose the code. If it is unset, the code is
// read from .nekoda-access in the game folder, or created there on first
// launch. A separate trial code lives in NEKODA_TRIAL_CODE or .nekoda-trial
// and can be shared with visiting students. PORT defaults to 8080.
// NEKODA_ROOT overrides the folder that contains primary/ and secondary/.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"html"
	"html/template"
	"image"
	"image/color"
	"image/png"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	cookieName    = "nekoda_forge"
	logoName      = "nekoda forge space logo.png"
	accessName    = ".nekoda-access"
	trialName     = ".nekoda-trial"
	sessionLife   = 14 * 24 * time.Hour
	portalCSP     = "default-src 'self'; img-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	siteCSP       = "default-src 'self'; img-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com; script-src 'self' 'unsafe-inline'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	marketingHost = "sequoialabseducation.com"
)

//go:embed portal.html
var portalFS embed.FS

//go:embed templates/*.html
var siteFS embed.FS

var pageTmpl = template.Must(template.ParseFS(portalFS, "portal.html"))
var homeTmpl = template.Must(template.ParseFS(siteFS, "templates/layout.html", "templates/home.html"))
var loginTmpl = template.Must(template.ParseFS(siteFS, "templates/layout.html", "templates/login.html"))
var progressTmpl = template.Must(template.ParseFS(siteFS, "templates/layout.html", "templates/progress.html"))

var titlePattern = regexp.MustCompile(`(?is)<title[^>]*>\s*(.*?)\s*</title>`)
var gradeMetaPattern = regexp.MustCompile(`(?i)<meta\b[^>]*\bname\s*=\s*["']grade["'][^>]*>`)
var metaContentPattern = regexp.MustCompile(`(?i)\bcontent\s*=\s*["']([^"']*)["']`)

var errNotGame = errors.New("not a game file")

var pairLabels = map[string]string{
	"area-perimeter":  "Area & Perimeter",
	"angles-polygons": "Angles & Polygons",
	"add-minus":       "Add & Minus",
	"multiply-divide": "Multiply & Divide",
	"of-a-quantity":   "Of a Quantity",
	"four-operations": "Four Operations",
}

type forge struct {
	root      string
	code      string
	trial     string
	hasLogo   bool
	logoPNG   []byte
	failDelay time.Duration
	sessions  sync.Map
	attempts  attemptGate
}

type session struct {
	expires time.Time
	csrf    string
}

type attemptGate struct {
	mu sync.Mutex
	by map[string]*attempt
}

type attempt struct {
	fails int
	until time.Time
}

type pageData struct {
	Authed  bool
	HasLogo bool
	Error   string
	Next    string
	CSRF    string
	Levels  []levelView
	Years   []yearView
	Total   int
}

type siteData struct {
	Title  string
	Page   string
	Authed bool
	Error  string
	Next   string
	CSRF   string
	Levels []levelView
	Years  []yearView
	Total  int
}

type levelView struct {
	ID     string
	Name   string
	Index  string
	Count  int
	Topics []topicView
}

type topicView struct {
	Name   string
	Groups []groupView
	Count  int
}

type groupView struct {
	Name  string
	Games []gameView
}

type gameView struct {
	Title  string
	Detail string
	Href   string
	Level  string
	Grades string
	Band   string
	Search string
	Kicker string
}

type yearView struct {
	ID    string
	Name  string
	Stage string
	Count int
}

func main() {
	root, err := findRoot()
	if err != nil {
		log.Fatal(err)
	}
	norm, display, source, err := loadAccess(root)
	if err != nil {
		log.Fatal(err)
	}
	trialNorm, trialDisplay, trialSource, err := loadTrial(root, norm)
	if err != nil {
		log.Fatal(err)
	}
	logoPNG, logoErr := prepareLogo(filepath.Join(root, logoName))
	if logoErr != nil && !os.IsNotExist(logoErr) {
		log.Printf("logo: %v", logoErr)
	}
	f := &forge{
		root:      root,
		code:      norm,
		trial:     trialNorm,
		hasLogo:   logoErr == nil,
		logoPNG:   logoPNG,
		failDelay: 300 * time.Millisecond,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", f.home)
	mux.HandleFunc("/login", f.login)
	mux.HandleFunc("/logout", f.logout)
	mux.HandleFunc("/progress", f.progress)
	mux.Handle("/static/", http.StripPrefix("/static/", staticFiles(filepath.Join(root, "static"))))
	mux.HandleFunc("/brand/logo.png", f.logo)
	mux.HandleFunc("/favicon.ico", f.logo)
	mux.HandleFunc("/primary/", f.games)
	mux.HandleFunc("/secondary/", f.games)

	addr := listenAddr()
	_, _, total, err := buildCatalog(root)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Nekoda Forge Space is open\n  %s\n  %d games\n  marketing homepage: %s\n", listenURL(addr), total, marketingHost)
	switch source {
	case "env":
		fmt.Println("  forge code: (from NEKODA_ACCESS_CODE)")
	case "new":
		fmt.Printf("  forge code: %s\n  saved to %s — share it with students\n", display, filepath.Join(root, accessName))
	default:
		fmt.Printf("  forge code: %s\n", display)
	}
	switch trialSource {
	case "env":
		fmt.Println("  trial code: (from NEKODA_TRIAL_CODE)")
	case "new":
		fmt.Printf("  trial code: %s\n  saved to %s — share it with trial students\n", trialDisplay, filepath.Join(root, trialName))
	default:
		fmt.Printf("  trial code: %s\n", trialDisplay)
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           withHeaders(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Fatal(srv.ListenAndServe())
}

func listenAddr() string {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		return ":8080"
	}
	if strings.Contains(port, ":") {
		return port
	}
	return ":" + port
}

func listenURL(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "http://127.0.0.1" + addr
	}
	return "http://" + addr
}

func findRoot() (string, error) {
	if env := strings.TrimSpace(os.Getenv("NEKODA_ROOT")); env != "" {
		if dirHasGames(env) {
			return filepath.Abs(env)
		}
		return "", fmt.Errorf("NEKODA_ROOT %s does not contain primary/ or secondary/", env)
	}
	var candidates []string
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, cwd)
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Dir(exe))
	}
	for _, c := range candidates {
		if dirHasGames(c) {
			return filepath.Abs(c)
		}
	}
	return "", errors.New("could not find primary/ and secondary/ — run from the math-games folder or set NEKODA_ROOT")
}

func dirHasGames(dir string) bool {
	for _, name := range []string{"primary", "secondary"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func loadAccess(root string) (norm, display, source string, err error) {
	if env := strings.TrimSpace(os.Getenv("NEKODA_ACCESS_CODE")); env != "" {
		n := normCode(env)
		if n == "" {
			return "", "", "", errors.New("NEKODA_ACCESS_CODE has no letters or digits")
		}
		return n, env, "env", nil
	}
	path := filepath.Join(root, accessName)
	if b, readErr := os.ReadFile(path); readErr == nil {
		display = strings.TrimSpace(string(b))
		n := normCode(display)
		if n != "" {
			return n, display, "file", nil
		}
	}
	display, norm, err = newCode()
	if err != nil {
		return "", "", "", err
	}
	if writeErr := os.WriteFile(path, []byte(display+"\n"), 0o600); writeErr != nil {
		log.Printf("could not save forge code to %s: %v", path, writeErr)
	}
	return norm, display, "new", nil
}

func loadTrial(root, mainNorm string) (norm, display, source string, err error) {
	if env := strings.TrimSpace(os.Getenv("NEKODA_TRIAL_CODE")); env != "" {
		n := normCode(env)
		if n == "" {
			return "", "", "", errors.New("NEKODA_TRIAL_CODE has no letters or digits")
		}
		if n == mainNorm {
			return "", "", "", errors.New("NEKODA_TRIAL_CODE must differ from the forge code")
		}
		return n, env, "env", nil
	}
	path := filepath.Join(root, trialName)
	if b, readErr := os.ReadFile(path); readErr == nil {
		display = strings.TrimSpace(string(b))
		n := normCode(display)
		if n != "" && n != mainNorm {
			return n, display, "file", nil
		}
	}
	for i := 0; i < 8; i++ {
		display, norm, err = newCode()
		if err != nil {
			return "", "", "", err
		}
		if norm != mainNorm {
			break
		}
		if i == 7 {
			return "", "", "", errors.New("could not make a trial code that differs from the forge code")
		}
	}
	if writeErr := os.WriteFile(path, []byte(display+"\n"), 0o600); writeErr != nil {
		log.Printf("could not save trial code to %s: %v", path, writeErr)
	}
	return norm, display, "new", nil
}

func (f *forge) codeOK(got string) bool {
	gotBytes := []byte(got)
	ok := subtle.ConstantTimeCompare(gotBytes, []byte(f.code))
	if f.trial != "" {
		ok |= subtle.ConstantTimeCompare(gotBytes, []byte(f.trial))
	}
	return ok == 1
}

func newCode() (display, norm string, err error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, 8)
	var scratch [1]byte
	for i := 0; i < len(out); {
		if _, err = rand.Read(scratch[:]); err != nil {
			return "", "", err
		}
		if int(scratch[0]) >= 256-(256%len(alphabet)) {
			continue
		}
		out[i] = alphabet[int(scratch[0])%len(alphabet)]
		i++
	}
	return string(out[:4]) + "-" + string(out[4:]), string(out), nil
}

func normCode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (g *attemptGate) allow(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	a := g.by[ip]
	if a == nil {
		return true
	}
	if !a.until.IsZero() && time.Now().Before(a.until) {
		return false
	}
	if !a.until.IsZero() {
		a.fails = 0
		a.until = time.Time{}
	}
	return true
}

func (g *attemptGate) fail(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.by == nil {
		g.by = map[string]*attempt{}
	}
	a := g.by[ip]
	if a == nil {
		a = &attempt{}
		g.by[ip] = a
	}
	a.fails++
	if a.fails >= 8 {
		a.until = time.Now().Add(time.Minute)
		a.fails = 0
	}
}

func (g *attemptGate) reset(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.by, ip)
}

func staticFiles(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

func requestHost(r *http.Request) string {
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	} else if i := strings.IndexByte(host, ','); i >= 0 {
		host = strings.TrimSpace(host[:i])
	}
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(host, ".")
}

func marketingSite(r *http.Request) bool {
	host := requestHost(r)
	return host == marketingHost || host == "www."+marketingHost
}

func portalHome(r *http.Request) string {
	if marketingSite(r) {
		return "/progress"
	}
	return "/"
}

func (f *forge) home(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if marketingSite(r) {
		_, authed := f.current(r)
		f.renderSite(w, homeTmpl, http.StatusOK, siteData{
			Title:  "Sequoia Labs Education · Math Made Interactive",
			Page:   "home",
			Authed: authed,
		})
		return
	}
	nextParam := r.URL.Query().Get("next")
	next := safeNext(nextParam, "/")
	if sess, ok := f.current(r); ok {
		if nextParam != "" && next != "/" {
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		levels, years, total, err := buildCatalog(f.root)
		if err != nil {
			log.Printf("catalog: %v", err)
			http.Error(w, "could not read the game library", http.StatusInternalServerError)
			return
		}
		f.render(w, http.StatusOK, pageData{
			Authed: true,
			CSRF:   sess.csrf,
			Levels: levels,
			Years:  years,
			Total:  total,
		})
		return
	}
	formNext := ""
	if next != "/" {
		formNext = next
	}
	f.render(w, http.StatusOK, pageData{Next: formNext, Error: loginError(r.URL.Query().Get("e"))})
}

func (f *forge) progress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !marketingSite(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	sess, ok := f.current(r)
	if !ok {
		http.Redirect(w, r, "/login?next="+url.QueryEscape("/progress"), http.StatusSeeOther)
		return
	}
	levels, years, total, err := buildCatalog(f.root)
	if err != nil {
		log.Printf("catalog: %v", err)
		http.Error(w, "could not read the game library", http.StatusInternalServerError)
		return
	}
	f.renderSite(w, progressTmpl, http.StatusOK, siteData{
		Title:  "Progress · Sequoia Labs Education",
		Page:   "progress",
		Authed: true,
		CSRF:   sess.csrf,
		Levels: levels,
		Years:  years,
		Total:  total,
	})
}

func loginError(code string) string {
	switch code {
	case "code":
		return "That forge code is not recognised."
	case "locked":
		return "Too many tries. Wait a minute, then enter the forge code again."
	default:
		return ""
	}
}

func (f *forge) redirectLoginError(w http.ResponseWriter, r *http.Request, kind, next string) {
	q := url.Values{}
	q.Set("e", kind)
	home := portalHome(r)
	if next != "" && next != "/" && next != home {
		q.Set("next", next)
	}
	loginPath := "/"
	if marketingSite(r) {
		loginPath = "/login"
	}
	http.Redirect(w, r, loginPath+"?"+q.Encode(), http.StatusSeeOther)
}

func (f *forge) login(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if !marketingSite(r) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if _, ok := f.current(r); ok {
			http.Redirect(w, r, "/progress", http.StatusSeeOther)
			return
		}
		next := safeNext(r.URL.Query().Get("next"), "/progress")
		formNext := "/progress"
		if next != "/" && next != "/progress" {
			formNext = next
		}
		f.renderSite(w, loginTmpl, http.StatusOK, siteData{
			Title: "Student Login · Sequoia Labs Education",
			Page:  "login",
			Next:  formNext,
			Error: loginError(r.URL.Query().Get("e")),
		})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	next := safeNext(r.FormValue("next"), portalHome(r))
	ip := clientIP(r)
	if !f.attempts.allow(ip) {
		f.redirectLoginError(w, r, "locked", next)
		return
	}
	got := normCode(r.FormValue("code"))
	if !f.codeOK(got) {
		if f.failDelay > 0 {
			time.Sleep(f.failDelay)
		}
		f.attempts.fail(ip)
		f.redirectLoginError(w, r, "code", next)
		return
	}
	f.attempts.reset(ip)
	token, err := randomToken(32)
	if err != nil {
		http.Error(w, "could not start a session", http.StatusInternalServerError)
		return
	}
	csrf, err := randomToken(16)
	if err != nil {
		http.Error(w, "could not start a session", http.StatusInternalServerError)
		return
	}
	exp := time.Now().Add(sessionLife)
	f.sessions.Store(token, session{expires: exp, csrf: csrf})
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
		Expires:  exp,
		MaxAge:   int(sessionLife.Seconds()),
	})
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (f *forge) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if sess, ok := f.current(r); ok {
		given := r.FormValue("csrf")
		if subtle.ConstantTimeCompare([]byte(given), []byte(sess.csrf)) != 1 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if c, err := r.Cookie(cookieName); err == nil {
			f.sessions.Delete(c.Value)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (f *forge) games(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := f.current(r); !ok {
		if wantsPage(r) {
			loginPath := "/"
			if marketingSite(r) {
				loginPath = "/login"
			}
			http.Redirect(w, r, loginPath+"?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		http.Error(w, "forge code required", http.StatusUnauthorized)
		return
	}
	full, err := gameFile(f.root, r.URL.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if !strings.EqualFold(filepath.Ext(full), ".html") {
		http.ServeFile(w, r, full)
		return
	}
	raw, err := os.ReadFile(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	page := injectPortalHome(raw, portalHome(r))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(page)))
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(page); err != nil {
		log.Printf("game write: %v", err)
	}
}

const portalHomeID = "nekoda-portal-home"

var portalHomeSnippet = []byte(`<a id="nekoda-portal-home" href="/" aria-label="Back to portal. Drag to move." draggable="false" style="position:fixed;left:max(10px,env(safe-area-inset-left));top:max(10px,env(safe-area-inset-top));z-index:2147483646;display:inline-flex;align-items:center;justify-content:center;min-width:44px;min-height:44px;padding:8px 12px;border-radius:999px;background:rgba(15,23,42,.92);color:#f8fafc;border:1px solid rgba(252,211,77,.75);font:700 13px/1 'Avenir Next','Segoe UI',sans-serif;text-decoration:none;box-shadow:0 8px 20px rgba(0,0,0,.35);touch-action:none;-webkit-tap-highlight-color:transparent;cursor:grab;user-select:none;-webkit-user-select:none">Portal</a><script>(function(){var el=document.getElementById("nekoda-portal-home");if(!el||el.getAttribute("data-ready"))return;el.setAttribute("data-ready","1");var key="nekodaPortalPos",drag=false,moved=false,placed=false,held=false,sx=0,sy=0,ol=0,ot=0;function clamp(v,a,b){return Math.max(a,Math.min(b,v));}function place(l,t){var maxL=Math.max(8,innerWidth-el.offsetWidth-8),maxT=Math.max(8,innerHeight-el.offsetHeight-8);el.style.left=clamp(l,8,maxL)+"px";el.style.top=clamp(t,8,maxT)+"px";el.style.right="auto";el.style.bottom="auto";}function hitsControl(){var p=el.getBoundingClientRect(),nodes=document.querySelectorAll("button,a,input,select,textarea,[role=button]");for(var i=0;i<nodes.length;i++){var n=nodes[i];if(n===el)continue;var r=n.getBoundingClientRect(),s=getComputedStyle(n);if(r.width<1||r.height<1||s.display==="none"||s.visibility==="hidden"||Number(s.opacity)===0)continue;if(!(r.right<p.left||r.left>p.right||r.bottom<p.top||r.top>p.bottom))return true;}return false;}function autoPlace(){if(placed)return;var spots=[[10,10],[10,58],[innerWidth-el.offsetWidth-10,10],[innerWidth-el.offsetWidth-10,58],[10,innerHeight-el.offsetHeight-10],[innerWidth-el.offsetWidth-10,innerHeight-el.offsetHeight-10],[innerWidth-el.offsetWidth-10,Math.round(innerHeight/2-el.offsetHeight/2)],[10,Math.round(innerHeight/2-el.offsetHeight/2)]];for(var i=0;i<spots.length;i++){place(spots[i][0],spots[i][1]);if(!hitsControl()){placed=true;return;}}place(10,10);placed=true;}try{var saved=JSON.parse(sessionStorage.getItem(key)||"null");if(saved&&typeof saved.l==="number"&&typeof saved.t==="number"){place(saved.l,saved.t);placed=true;held=true;}}catch(e){}if(!placed){autoPlace();setTimeout(function(){if(held)return;placed=false;autoPlace();},400);}el.addEventListener("pointerdown",function(e){if(e.button&&e.button!==0)return;drag=true;moved=false;sx=e.clientX;sy=e.clientY;var r=el.getBoundingClientRect();ol=r.left;ot=r.top;try{el.setPointerCapture(e.pointerId);}catch(err){}});el.addEventListener("pointermove",function(e){if(!drag)return;var dx=e.clientX-sx,dy=e.clientY-sy;if(!moved&&dx*dx+dy*dy<64)return;moved=true;placed=true;held=true;e.preventDefault();place(ol+dx,ot+dy);});function endDrag(){if(!drag)return;drag=false;if(!moved)return;var r=el.getBoundingClientRect();try{sessionStorage.setItem(key,JSON.stringify({l:r.left,t:r.top}));}catch(e){}}el.addEventListener("pointerup",endDrag);el.addEventListener("pointercancel",endDrag);el.addEventListener("click",function(e){if(!moved)return;e.preventDefault();e.stopPropagation();moved=false;});addEventListener("resize",function(){var r=el.getBoundingClientRect();place(r.left,r.top);});})();</script>`)

func injectPortalHome(page []byte, href string) []byte {
	if bytes.Contains(page, []byte(portalHomeID)) {
		return page
	}
	snippet := portalHomeSnippet
	if href != "" && href != "/" {
		snippet = bytes.Replace(portalHomeSnippet, []byte(`href="/"`), []byte(`href="`+href+`"`), 1)
	}
	idx := bytes.LastIndex(bytes.ToLower(page), []byte("</body>"))
	if idx < 0 {
		out := make([]byte, 0, len(page)+len(snippet))
		return append(append(out, page...), snippet...)
	}
	out := make([]byte, 0, len(page)+len(snippet))
	out = append(out, page[:idx]...)
	out = append(out, snippet...)
	out = append(out, page[idx:]...)
	return out
}

func (f *forge) logo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(f.logoPNG) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, r, "logo.png", time.Time{}, bytes.NewReader(f.logoPNG))
}

// prepareLogo knocks the flat navy backdrop out of the supplied mark so it
// sits on the workshop background instead of a square tile.
func prepareLogo(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return nil, err
	}
	bounds := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := src.At(x, y).RGBA()
			rr, gg, bb, aa := int(r>>8), int(g>>8), int(b>>8), int(a>>8)
			alpha := int(knockoutAlpha(rr, gg, bb)) * aa / 255
			dst.SetNRGBA(x-bounds.Min.X, y-bounds.Min.Y, color.NRGBA{
				R: uint8(rr), G: uint8(gg), B: uint8(bb), A: uint8(alpha),
			})
		}
	}
	trimmed := trimTransparent(dst, 12)
	var buf bytes.Buffer
	if err := png.Encode(&buf, trimmed); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func trimTransparent(src *image.NRGBA, pad int) *image.NRGBA {
	b := src.Bounds()
	minX, minY := b.Max.X, b.Max.Y
	maxX, maxY := b.Min.X, b.Min.Y
	found := false
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if src.NRGBAAt(x, y).A > 16 {
				found = true
				if x < minX {
					minX = x
				}
				if y < minY {
					minY = y
				}
				if x > maxX {
					maxX = x
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if !found {
		return src
	}
	minX = max(b.Min.X, minX-pad)
	minY = max(b.Min.Y, minY-pad)
	maxX = min(b.Max.X-1, maxX+pad)
	maxY = min(b.Max.Y-1, maxY+pad)
	out := image.NewNRGBA(image.Rect(0, 0, maxX-minX+1, maxY-minY+1))
	for y := minY; y <= maxY; y++ {
		for x := minX; x <= maxX; x++ {
			out.SetNRGBA(x-minX, y-minY, src.NRGBAAt(x, y))
		}
	}
	return out
}

func knockoutAlpha(rr, gg, bb int) uint8 {
	dr, dg, db := rr-8, gg-1, bb-0x23
	dist2 := dr*dr + dg*dg + db*db
	const inner = 22 * 22
	const outer = 46 * 46
	if dist2 <= inner {
		return 0
	}
	if dist2 >= outer {
		return 255
	}
	return uint8((dist2 - inner) * 255 / (outer - inner))
}

func (f *forge) render(w http.ResponseWriter, status int, data pageData) {
	data.HasLogo = f.hasLogo
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", portalCSP)
	w.WriteHeader(status)
	if err := pageTmpl.Execute(w, data); err != nil {
		log.Printf("render: %v", err)
	}
}

func (f *forge) renderSite(w http.ResponseWriter, tmpl *template.Template, status int, data siteData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", siteCSP)
	w.WriteHeader(status)
	if err := tmpl.ExecuteTemplate(w, "layout", data); err != nil {
		log.Printf("render site: %v", err)
	}
}

func (f *forge) current(r *http.Request) (session, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return session{}, false
	}
	v, ok := f.sessions.Load(c.Value)
	if !ok {
		return session{}, false
	}
	sess := v.(session)
	if time.Now().After(sess.expires) {
		f.sessions.Delete(c.Value)
		return session{}, false
	}
	return sess, true
}

func withHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Robots-Tag", "noindex")
		next.ServeHTTP(w, r)
	})
}

func wantsPage(r *http.Request) bool {
	if strings.HasSuffix(strings.ToLower(r.URL.Path), ".html") {
		return true
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func safeNext(raw, fallback string) string {
	if fallback == "" {
		fallback = "/"
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if strings.HasPrefix(raw, "//") || strings.Contains(raw, "\\") || strings.ContainsAny(raw, "\r\n") {
		return fallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil {
		return fallback
	}
	p := path.Clean(u.Path)
	if p != "/" && p != "/progress" && !strings.HasPrefix(p, "/primary/") && !strings.HasPrefix(p, "/secondary/") {
		return fallback
	}
	out := p
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

func gameFile(root, urlPath string) (string, error) {
	if strings.Contains(urlPath, "\\") || strings.ContainsRune(urlPath, 0) {
		return "", errNotGame
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(urlPath, "/"))
	if !strings.HasPrefix(cleaned, "/primary/") && !strings.HasPrefix(cleaned, "/secondary/") {
		return "", errNotGame
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if strings.HasPrefix(seg, ".") {
			return "", errNotGame
		}
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}
	full := filepath.Join(absRoot, filepath.FromSlash(strings.TrimPrefix(cleaned, "/")))
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if !within(absRoot, absFull) {
		return "", errNotGame
	}
	info, err := os.Stat(absFull)
	if err != nil || info.IsDir() {
		return "", errNotGame
	}
	if resolved, err := filepath.EvalSymlinks(absFull); err == nil && !within(absRoot, resolved) {
		return "", errNotGame
	}
	return absFull, nil
}

func within(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	top := rel
	if i := strings.IndexRune(rel, os.PathSeparator); i >= 0 {
		top = rel[:i]
	}
	return top == "primary" || top == "secondary"
}

func buildCatalog(root string) ([]levelView, []yearView, int, error) {
	type key struct {
		level string
		topic string
		sub   string
	}
	buckets := map[key][]gameView{}
	var all []gameView
	total := 0
	for _, level := range []string{"primary", "secondary"} {
		dir := filepath.Join(root, level)
		err := filepath.WalkDir(dir, func(filePath string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) && filePath == dir {
					return nil
				}
				return walkErr
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") {
				if d.IsDir() && filePath != dir {
					return filepath.SkipDir
				}
				if !d.IsDir() {
					return nil
				}
			}
			if d.IsDir() || !strings.EqualFold(filepath.Ext(name), ".html") {
				return nil
			}
			rel, err := filepath.Rel(root, filePath)
			if err != nil {
				return err
			}
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) < 3 {
				return nil
			}
			topic := parts[1]
			sub := ""
			if len(parts) > 4 {
				sub = pathLabel(parts[2 : len(parts)-2])
			}
			rawTitle := readTitle(filePath)
			if rawTitle == "" {
				rawTitle = topicLabel(strings.TrimSuffix(name, filepath.Ext(name)))
			}
			title, detail := splitTitle(rawTitle)
			href := (&url.URL{Path: "/" + filepath.ToSlash(rel)}).String()
			kicker := topicLabel(topic)
			if sub != "" {
				kicker += " · " + sub
			}
			base := strings.TrimSuffix(name, filepath.Ext(name))
			grades, band, words := gradesFor(filePath, level)
			search := strings.ToLower(strings.Join([]string{title, detail, kicker, base, band, grades, words}, " "))
			game := gameView{
				Title:  title,
				Detail: detail,
				Href:   href,
				Level:  level,
				Grades: grades,
				Band:   band,
				Search: search,
				Kicker: kicker,
			}
			all = append(all, game)
			total++
			for _, place := range catalogLevels(level, grades) {
				listed := game
				listed.Level = place
				if split := gradesForLevel(grades, place); split != "" {
					listed.Grades = split
				}
				k := key{level: place, topic: topic, sub: sub}
				buckets[k] = append(buckets[k], listed)
			}
			return nil
		})
		if err != nil {
			return nil, nil, 0, err
		}
	}

	var levels []levelView
	index := 0
	for _, id := range []string{"primary", "secondary"} {
		byTopic := map[string]map[string][]gameView{}
		var topicOrder []string
		count := 0
		for k, games := range buckets {
			if k.level != id {
				continue
			}
			if _, ok := byTopic[k.topic]; !ok {
				byTopic[k.topic] = map[string][]gameView{}
				topicOrder = append(topicOrder, k.topic)
			}
			sorted := append([]gameView(nil), games...)
			slices.SortFunc(sorted, func(a, b gameView) int {
				return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
			})
			byTopic[k.topic][k.sub] = sorted
			count += len(games)
		}
		if count == 0 {
			continue
		}
		slices.SortFunc(topicOrder, func(a, b string) int {
			return strings.Compare(topicLabel(a), topicLabel(b))
		})
		topics := make([]topicView, 0, len(topicOrder))
		for _, topic := range topicOrder {
			subs := byTopic[topic]
			names := make([]string, 0, len(subs))
			for name := range subs {
				names = append(names, name)
			}
			slices.SortFunc(names, func(a, b string) int {
				if a == b {
					return 0
				}
				if a == "" {
					return -1
				}
				if b == "" {
					return 1
				}
				return strings.Compare(a, b)
			})
			groups := make([]groupView, 0, len(names))
			tcount := 0
			for _, name := range names {
				groups = append(groups, groupView{Name: name, Games: subs[name]})
				tcount += len(subs[name])
			}
			topics = append(topics, topicView{Name: topicLabel(topic), Groups: groups, Count: tcount})
		}
		index++
		levels = append(levels, levelView{
			ID:     id,
			Name:   topicLabel(id),
			Index:  fmt.Sprintf("%02d", index),
			Count:  count,
			Topics: topics,
		})
	}
	return levels, yearCatalog(all), total, nil
}

// gradesFor reads <meta name="grade" content="P2">, content="P3-P5",
// or a cross-stage range such as content="P4-S2".
// A single year stays available through the end of that stage: P2 means
// P2–P6, and S2 means S2–S4. A written range stays closed.
func gradesFor(filePath, stage string) (grades, band, words string) {
	raw := readGrade(filePath)
	if raw == "" {
		return "", "", ""
	}
	grades, band, words, err := expandGrade(raw, stage)
	if err != nil {
		log.Printf("grade: %s: %v", filePath, err)
		return "", "", ""
	}
	return grades, band, words
}

func expandGrade(raw, stage string) (grades, band, words string, err error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.ReplaceAll(cleaned, "–", "-")
	cleaned = strings.ReplaceAll(cleaned, "—", "-")
	cleaned = strings.ReplaceAll(cleaned, " ", "")
	cleaned = strings.ToUpper(cleaned)
	parts := strings.Split(cleaned, "-")
	if cleaned == "" || (len(parts) != 1 && len(parts) != 2) {
		return "", "", "", fmt.Errorf("unreadable grade %q", raw)
	}
	startPrefix, startYear, err := parseYearToken(parts[0])
	if err != nil {
		return "", "", "", err
	}
	if err := validSchoolYear(startPrefix, startYear); err != nil {
		return "", "", "", fmt.Errorf("grade %q is outside school years", raw)
	}
	start := yearIndex(startPrefix, startYear)
	end := start
	if len(parts) == 1 {
		if startPrefix == "P" {
			end = yearIndex("P", 6)
		} else {
			end = yearIndex("S", 4)
		}
	} else {
		endPrefix, endYear, endErr := parseYearToken(parts[1])
		if endErr != nil {
			return "", "", "", endErr
		}
		if err := validSchoolYear(endPrefix, endYear); err != nil {
			return "", "", "", fmt.Errorf("grade %q is outside school years", raw)
		}
		end = yearIndex(endPrefix, endYear)
	}
	if start > end {
		return "", "", "", fmt.Errorf("grade %q is a reversed range", raw)
	}
	ids := make([]string, 0, end-start+1)
	names := make([]string, 0, end-start+1)
	hasPrimary, hasSecondary := false, false
	for year := start; year <= end; year++ {
		prefix, n, word := yearParts(year)
		if prefix == "P" {
			hasPrimary = true
		} else {
			hasSecondary = true
		}
		ids = append(ids, strings.ToLower(fmt.Sprintf("%s%d", prefix, n)))
		names = append(names, fmt.Sprintf("%s %d", word, n))
	}
	if (stage == "primary" && !hasPrimary) || (stage == "secondary" && !hasSecondary) {
		return "", "", "", fmt.Errorf("grade %q does not match %s", raw, stage)
	}
	if start == end {
		band = yearLabel(start)
	} else {
		band = yearLabel(start) + "–" + yearLabel(end)
	}
	return strings.Join(ids, " "), band, strings.Join(names, " "), nil
}

func parseYearToken(token string) (string, int, error) {
	if len(token) != 2 || (token[0] != 'P' && token[0] != 'S') || token[1] < '1' || token[1] > '6' {
		return "", 0, fmt.Errorf("unreadable grade %q", token)
	}
	return token[:1], int(token[1] - '0'), nil
}

func validSchoolYear(prefix string, year int) error {
	if prefix == "P" && year >= 1 && year <= 6 {
		return nil
	}
	if prefix == "S" && year >= 1 && year <= 4 {
		return nil
	}
	return fmt.Errorf("unreadable grade %q%d", prefix, year)
}

func yearIndex(prefix string, year int) int {
	if prefix == "S" {
		return 6 + year
	}
	return year
}

func yearParts(index int) (prefix string, year int, word string) {
	if index <= 6 {
		return "P", index, "primary"
	}
	return "S", index - 6, "secondary"
}

func yearLabel(index int) string {
	prefix, year, _ := yearParts(index)
	return fmt.Sprintf("%s%d", prefix, year)
}

func catalogLevels(folder, grades string) []string {
	hasPrimary, hasSecondary := false, false
	for _, id := range strings.Fields(grades) {
		if strings.HasPrefix(id, "p") {
			hasPrimary = true
		}
		if strings.HasPrefix(id, "s") {
			hasSecondary = true
		}
	}
	levels := make([]string, 0, 2)
	if hasPrimary {
		levels = append(levels, "primary")
	}
	if hasSecondary {
		levels = append(levels, "secondary")
	}
	if len(levels) == 0 {
		return []string{folder}
	}
	return levels
}

func gradesForLevel(grades, level string) string {
	prefix := "p"
	if level == "secondary" {
		prefix = "s"
	}
	ids := make([]string, 0, 6)
	for _, id := range strings.Fields(grades) {
		if strings.HasPrefix(id, prefix) {
			ids = append(ids, id)
		}
	}
	return strings.Join(ids, " ")
}

func yearCatalog(games []gameView) []yearView {
	counts := map[string]int{}
	for _, game := range games {
		for _, id := range strings.Fields(game.Grades) {
			counts[id]++
		}
	}
	years := make([]yearView, 0, 10)
	for _, id := range []string{"p1", "p2", "p3", "p4", "p5", "p6", "s1", "s2", "s3", "s4"} {
		stage := "primary"
		if strings.HasPrefix(id, "s") {
			stage = "secondary"
		}
		years = append(years, yearView{
			ID:    id,
			Name:  strings.ToUpper(id),
			Stage: stage,
			Count: counts[id],
		})
	}
	return years
}

func topicLabel(slug string) string {
	if label, ok := pairLabels[slug]; ok {
		return label
	}
	slug = strings.ReplaceAll(slug, "_", " ")
	slug = strings.ReplaceAll(slug, "-", " ")
	parts := strings.Fields(slug)
	for i, part := range parts {
		lower := strings.ToLower(part)
		if lower == "and" {
			parts[i] = "&"
			continue
		}
		if lower == "" {
			continue
		}
		parts[i] = strings.ToUpper(lower[:1]) + lower[1:]
	}
	return strings.Join(parts, " ")
}

func pathLabel(segments []string) string {
	labels := make([]string, 0, len(segments))
	for _, seg := range segments {
		labels = append(labels, topicLabel(seg))
	}
	return strings.Join(labels, " · ")
}

func splitTitle(raw string) (string, string) {
	raw = strings.Join(strings.Fields(raw), " ")
	for _, sep := range []string{" — ", " – ", ": "} {
		if i := strings.Index(raw, sep); i >= 3 {
			return raw[:i], strings.TrimSpace(raw[i+len(sep):])
		}
	}
	return raw, ""
}

func readTitle(filePath string) string {
	m := titlePattern.FindStringSubmatch(readHead(filePath))
	if m == nil {
		return ""
	}
	return html.UnescapeString(strings.TrimSpace(m[1]))
}

func readGrade(filePath string) string {
	tag := gradeMetaPattern.FindString(readHead(filePath))
	if tag == "" {
		return ""
	}
	m := metaContentPattern.FindStringSubmatch(tag)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func readHead(filePath string) string {
	f, err := os.Open(filePath)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 12000)
	n, _ := f.Read(buf)
	return string(buf[:n])
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	const hexDigits = "0123456789abcdef"
	out := make([]byte, n*2)
	for i, c := range b {
		out[i*2] = hexDigits[c>>4]
		out[i*2+1] = hexDigits[c&0x0f]
	}
	return string(out), nil
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

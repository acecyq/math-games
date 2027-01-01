package main

import (
	"bytes"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormCodeIgnoresCaseAndSeparators(t *testing.T) {
	if normCode("k7np-4qhm") != normCode("K7NP 4QHM") {
		t.Fatal("codes should match after normalising")
	}
	if normCode("---") != "" {
		t.Fatal("expected empty code")
	}
}

func TestSafeNextStaysInsideTheWorkshop(t *testing.T) {
	ok := "/primary/algebra/demo/demo.html"
	if got := safeNext(ok, "/"); got != ok {
		t.Fatalf("safe path: got %q", got)
	}
	for _, bad := range []string{
		"https://evil.example/primary/x.html",
		"//evil.example",
		`/\evil.example`,
		"/logout",
		"/login",
		"primary/algebra/demo.html",
	} {
		if got := safeNext(bad, "/"); got != "/" {
			t.Fatalf("safeNext(%q) = %q, want /", bad, got)
		}
	}
	withQuery := "/secondary/linear-graphs/slope-striker/slope-striker.html?x=1"
	if got := safeNext(withQuery, "/"); got != withQuery {
		t.Fatalf("query: got %q", got)
	}
}

func TestGameFileRejectsEscape(t *testing.T) {
	root := t.TempDir()
	game := filepath.Join(root, "primary", "algebra", "demo", "demo.html")
	if err := os.MkdirAll(filepath.Dir(game), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(game, []byte("<title>Demo</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := gameFile(root, "/primary/algebra/demo/demo.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got, "demo.html") {
		t.Fatalf("got %s", got)
	}
	for _, p := range []string{
		"/primary/../../secret.txt",
		"/primary/algebra/demo/../../../../secret.txt",
		"/primary/.hidden/demo.html",
		"/secret.txt",
		"/main.go",
	} {
		if _, err := gameFile(root, p); err == nil {
			t.Fatalf("allowed %s", p)
		}
	}
}

func TestCatalogReadsRealLibrary(t *testing.T) {
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	levels, years, total, err := buildCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(years) != 10 {
		t.Fatalf("years: %d", len(years))
	}
	htmlCount := 0
	for _, level := range []string{"primary", "secondary"} {
		_ = filepath.WalkDir(filepath.Join(root, level), func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.EqualFold(filepath.Ext(path), ".html") && !strings.HasPrefix(d.Name(), ".") {
				htmlCount++
			}
			return nil
		})
	}
	if total != htmlCount {
		t.Fatalf("catalog has %d games, found %d html files", total, htmlCount)
	}
	if len(levels) != 2 {
		t.Fatalf("levels: %+v", levels)
	}
	var sawAlchemy, sawSub, sawTrain, sawSlashPrimary, sawSlashSecondary bool
	for _, level := range levels {
		for _, topic := range level.Topics {
			if topic.Name == "Area & Perimeter" || topic.Name == "Factors & Multiples" || topic.Name == "Angles & Polygons" {
				sawSub = true
			}
			for _, group := range topic.Groups {
				for _, game := range group.Games {
					if game.Title == "Alchemy Balance" && game.Detail == "Potion Symbol Foundry" {
						sawAlchemy = true
					}
					if strings.Contains(game.Href, "train-coupler") {
						sawTrain = true
						if game.Band != "P2–P6" || game.Grades != "p2 p3 p4 p5 p6" {
							t.Fatalf("train coupler band %q grades %q", game.Band, game.Grades)
						}
					}
					if strings.Contains(game.Href, "fraction-slash") {
						if game.Band != "P4–S2" {
							t.Fatalf("fraction slash band %q", game.Band)
						}
						if level.ID == "primary" {
							sawSlashPrimary = true
							if game.Grades != "p4 p5 p6" {
								t.Fatalf("fraction slash primary grades %q", game.Grades)
							}
						}
						if level.ID == "secondary" {
							sawSlashSecondary = true
							if game.Grades != "s1 s2" {
								t.Fatalf("fraction slash secondary grades %q", game.Grades)
							}
						}
					}
					if game.Grades == "" || game.Band == "" {
						t.Fatalf("missing grade for %s", game.Href)
					}
					if strings.Contains(game.Href, "..") || !(strings.HasPrefix(game.Href, "/primary/") || strings.HasPrefix(game.Href, "/secondary/")) {
						t.Fatalf("bad href %s", game.Href)
					}
				}
			}
		}
	}
	if !sawAlchemy || !sawSub || !sawTrain {
		t.Fatal("expected titled games, joined topic names, and the train coupler band")
	}
	if !sawSlashPrimary || !sawSlashSecondary {
		t.Fatal("expected fraction slash in both primary and secondary")
	}
}

func TestExpandGrade(t *testing.T) {
	grades, band, _, err := expandGrade("P2", "primary")
	if err != nil || grades != "p2 p3 p4 p5 p6" || band != "P2–P6" {
		t.Fatalf("open primary: %q %q %v", grades, band, err)
	}
	grades, band, _, err = expandGrade("P3-P5", "primary")
	if err != nil || grades != "p3 p4 p5" || band != "P3–P5" {
		t.Fatalf("closed primary: %q %q %v", grades, band, err)
	}
	grades, band, _, err = expandGrade("S2", "secondary")
	if err != nil || grades != "s2 s3 s4" || band != "S2–S4" {
		t.Fatalf("open secondary: %q %q %v", grades, band, err)
	}
	grades, band, _, err = expandGrade("P4-S2", "secondary")
	if err != nil || grades != "p4 p5 p6 s1 s2" || band != "P4–S2" {
		t.Fatalf("cross stage on secondary: %q %q %v", grades, band, err)
	}
	grades, band, _, err = expandGrade("P4-S3", "primary")
	if err != nil || grades != "p4 p5 p6 s1 s2 s3" || band != "P4–S3" {
		t.Fatalf("cross stage on primary: %q %q %v", grades, band, err)
	}
	if _, _, _, err = expandGrade("P2", "secondary"); err == nil {
		t.Fatal("primary tag accepted on a secondary game")
	}
	if _, _, _, err = expandGrade("P5-P3", "primary"); err == nil {
		t.Fatal("reversed range accepted")
	}
	if _, _, _, err = expandGrade("S2-P4", "secondary"); err == nil {
		t.Fatal("reversed cross-stage range accepted")
	}
}

func TestCatalogReadsGradeBand(t *testing.T) {
	root := t.TempDir()
	writeGame(t, root, "primary/algebra/demo/demo.html", "P2", "Demo")
	writeGame(t, root, "secondary/linear-equations/demo/demo.html", "S1-S2", "Line Demo")
	_, years, total, err := buildCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("total %d", total)
	}
	counts := map[string]int{}
	for _, year := range years {
		counts[year.ID] = year.Count
	}
	if counts["p1"] != 0 || counts["p2"] != 1 || counts["p6"] != 1 || counts["s1"] != 1 || counts["s2"] != 1 || counts["s3"] != 0 {
		t.Fatalf("counts %+v", counts)
	}
}

func TestCatalogListsCrossStageGames(t *testing.T) {
	root := t.TempDir()
	writeGame(t, root, "secondary/algebraic-fractions/slash/slash.html", "P4-S2", "Slash")
	writeGame(t, root, "primary/decimals/demo/demo.html", "P4-S3", "Decimals")
	levels, years, total, err := buildCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("total %d", total)
	}
	if len(levels) != 2 {
		t.Fatalf("levels: %+v", levels)
	}
	found := map[string]map[string]string{}
	for _, level := range levels {
		found[level.ID] = map[string]string{}
		for _, topic := range level.Topics {
			for _, group := range topic.Groups {
				for _, game := range group.Games {
					found[level.ID][game.Title] = game.Grades
				}
			}
		}
	}
	if found["primary"]["Slash"] != "p4 p5 p6" || found["secondary"]["Slash"] != "s1 s2" {
		t.Fatalf("slash listing %+v", found)
	}
	if found["primary"]["Decimals"] != "p4 p5 p6" || found["secondary"]["Decimals"] != "s1 s2 s3" {
		t.Fatalf("decimals listing %+v", found)
	}
	counts := map[string]int{}
	for _, year := range years {
		counts[year.ID] = year.Count
	}
	if counts["p4"] != 2 || counts["p6"] != 2 || counts["s1"] != 2 || counts["s2"] != 2 || counts["s3"] != 1 || counts["s4"] != 0 {
		t.Fatalf("counts %+v", counts)
	}
}

func writeGame(t *testing.T, root, rel, grade, title string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "<meta charset=\"UTF-8\">\n<meta name=\"grade\" content=\"" + grade + "\">\n<title>" + title + "</title>"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadTrialCreatesAndKeepsSeparateCode(t *testing.T) {
	t.Setenv("NEKODA_ACCESS_CODE", "")
	t.Setenv("NEKODA_TRIAL_CODE", "")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, accessName), []byte("MAIN-CODE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mainNorm, _, source, err := loadAccess(root)
	if err != nil || source != "file" {
		t.Fatalf("main code: %q %v", source, err)
	}
	trialNorm, trialDisplay, trialSource, err := loadTrial(root, mainNorm)
	if err != nil {
		t.Fatal(err)
	}
	if trialSource != "new" || trialNorm == "" || trialNorm == mainNorm {
		t.Fatalf("new trial: %q %q %q", trialSource, trialNorm, trialDisplay)
	}
	saved, err := os.ReadFile(filepath.Join(root, trialName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(saved)) != trialDisplay {
		t.Fatalf("saved trial %q", saved)
	}
	again, display2, source2, err := loadTrial(root, mainNorm)
	if err != nil || source2 != "file" || again != trialNorm || display2 != trialDisplay {
		t.Fatalf("reload trial: %q %q %q %v", source2, again, display2, err)
	}

	t.Setenv("NEKODA_TRIAL_CODE", "visit-pass")
	envNorm, envDisplay, envSource, err := loadTrial(root, mainNorm)
	if err != nil || envSource != "env" || envNorm != "VISITPASS" || envDisplay != "visit-pass" {
		t.Fatalf("env trial: %q %q %q %v", envSource, envNorm, envDisplay, err)
	}

	t.Setenv("NEKODA_TRIAL_CODE", "MAIN-CODE")
	if _, _, _, err := loadTrial(root, mainNorm); err == nil {
		t.Fatal("trial code matching the forge code should be rejected")
	}
}

func TestWorkshopRequiresForgeCode(t *testing.T) {
	root := t.TempDir()
	gameDir := filepath.Join(root, "primary", "algebra", "demo")
	if err := os.MkdirAll(gameDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "<title>Demo Game: Test Lab</title>"
	if err := os.WriteFile(filepath.Join(gameDir, "demo.html"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &forge{root: root, code: normCode("test-code")}
	mux := http.NewServeMux()
	mux.HandleFunc("/", f.home)
	mux.HandleFunc("/login", f.login)
	mux.HandleFunc("/logout", f.logout)
	mux.HandleFunc("/progress", f.progress)
	mux.HandleFunc("/primary/", f.games)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login page status %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "Demo Game") {
		t.Fatal("login page listed a game")
	}
	if !strings.Contains(rec.Body.String(), "Forge code") {
		t.Fatal("login page missing the code field")
	}
	if strings.Contains(rec.Body.String(), "Math Made Interactive") {
		t.Fatal("portal host showed the marketing homepage")
	}

	req = httptest.NewRequest(http.MethodGet, "/primary/algebra/demo/demo.html", nil)
	req.Header.Set("Accept", "text/html")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("game redirect status %d", rec.Code)
	}
	if !strings.HasPrefix(rec.Header().Get("Location"), "/?") && rec.Header().Get("Location") != "/" {
		t.Fatalf("game redirect location %s", rec.Header().Get("Location"))
	}

	form := url.Values{"code": {"nope"}, "next": {"https://evil.example"}}
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "192.0.2.8:1234"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "e=code") || strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("bad code redirect %d %s", rec.Code, rec.Header().Get("Location"))
	}
	req = httptest.NewRequest(http.MethodGet, rec.Header().Get("Location"), nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "not recognised") || strings.Contains(rec.Body.String(), "Demo Game") {
		t.Fatal("error page should explain the code without listing games")
	}

	form.Set("code", "TEST code")
	form.Set("next", "https://evil.example/phish")
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "192.0.2.8:1234"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("open redirect: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	var session *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			session = c
		}
	}
	if session == nil || !session.HttpOnly {
		t.Fatal("missing http-only session cookie")
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(session)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	page := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(page, "Demo Game") || !strings.Contains(page, "Test Lab") {
		t.Fatalf("portal missing game: %d %s", rec.Code, page)
	}
	csrf := csrfValue(t, page)

	req = httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader("csrf=nope"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(session)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad csrf status %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/primary/algebra/demo/demo.html", nil)
	req.AddCookie(session)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("game status %d", rec.Code)
	}
	got, _ := io.ReadAll(rec.Result().Body)
	if !strings.Contains(string(got), "Demo Game") {
		t.Fatalf("game body %s", got)
	}
	if !strings.Contains(string(got), `id="nekoda-portal-home"`) || !strings.Contains(string(got), `href="/"`) {
		t.Fatalf("game missing portal button: %s", got)
	}

	req = httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader("csrf="+url.QueryEscape(csrf)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(session)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("logout status %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/primary/algebra/demo/demo.html", nil)
	req.Header.Set("Accept", "text/html")
	req.AddCookie(session)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("session still valid after logout: %d", rec.Code)
	}
}

func TestTrialCodeOpensWorkshop(t *testing.T) {
	root := t.TempDir()
	writeGame(t, root, "primary/algebra/demo/demo.html", "P2", "Demo Game")
	f := &forge{root: root, code: normCode("main-code"), trial: normCode("trial-code")}
	mux := http.NewServeMux()
	mux.HandleFunc("/", f.home)
	mux.HandleFunc("/login", f.login)
	mux.HandleFunc("/progress", f.progress)
	mux.HandleFunc("/primary/", f.games)

	form := url.Values{"code": {"TRIAL code"}, "next": {"/"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "192.0.2.9:1234"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("trial login: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	var session *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			session = c
		}
	}
	if session == nil {
		t.Fatal("trial login missing session cookie")
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(session)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Demo Game") {
		t.Fatalf("trial session portal: %d %s", rec.Code, rec.Body.String())
	}

	form.Set("code", "MAIN code")
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "192.0.2.10:1234"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("main login still works: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	form.Set("code", "other-code")
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "192.0.2.11:1234"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "e=code") {
		t.Fatalf("unknown code: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

func TestLogoBackdropIsRemoved(t *testing.T) {
	pngBytes, err := prepareLogo("nekoda forge space logo.png")
	if err != nil {
		t.Fatal(err)
	}
	im, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatal(err)
	}
	bounds := im.Bounds()
	if bounds.Dx() >= 500 || bounds.Dy() >= 500 {
		t.Fatalf("logo was not trimmed: %dx%d", bounds.Dx(), bounds.Dy())
	}
	opaque := 0
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			_, _, _, a := im.At(x, y).RGBA()
			if a>>8 > 200 {
				opaque++
			}
		}
	}
	if opaque < 1000 {
		t.Fatalf("opaque pixels %d", opaque)
	}
}

func TestInjectPortalHome(t *testing.T) {
	withBody := []byte("<html><body><canvas></canvas></BODY></html>")
	got := string(injectPortalHome(withBody, "/"))
	if !strings.Contains(got, `id="nekoda-portal-home"`) {
		t.Fatalf("missing portal button: %s", got)
	}
	if !strings.Contains(got, `href="/"`) {
		t.Fatalf("portal button should return home: %s", got)
	}
	if !strings.Contains(got, "</BODY>") || strings.Index(got, `id="nekoda-portal-home"`) > strings.Index(got, "</BODY>") {
		t.Fatalf("button should be inserted before </body>: %s", got)
	}
	again := injectPortalHome([]byte(got), "/")
	if strings.Count(string(again), `id="nekoda-portal-home"`) != 1 {
		t.Fatal("portal button should not be injected twice")
	}
	noBody := string(injectPortalHome([]byte("<title>Demo</title>"), "/"))
	if !strings.HasSuffix(noBody, string(portalHomeSnippet)) {
		t.Fatalf("snippet should append when body is missing: %s", noBody)
	}
}

func TestMarketingHomepageOnlyOnSequoiaHost(t *testing.T) {
	f := &forge{root: t.TempDir(), code: normCode("test-code")}
	mux := http.NewServeMux()
	mux.HandleFunc("/", f.home)
	mux.HandleFunc("/login", f.login)
	mux.HandleFunc("/progress", f.progress)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "game.nekodaforgespace.com"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Forge code") || strings.Contains(rec.Body.String(), "Math Made Interactive") {
		t.Fatalf("games host should keep the portal: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "sequoialabseducation.com"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Math Made Interactive") || strings.Contains(rec.Body.String(), "Forge code") {
		t.Fatalf("marketing host missing homepage: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "www.sequoialabseducation.com"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Math Made Interactive") {
		t.Fatal("www marketing host should show the homepage")
	}

	req = httptest.NewRequest(http.MethodGet, "/login", nil)
	req.Host = "game.nekodaforgespace.com"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("portal login GET: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	req = httptest.NewRequest(http.MethodGet, "/login", nil)
	req.Host = "sequoialabseducation.com"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Student Login") {
		t.Fatalf("marketing login GET: %d", rec.Code)
	}
}

func csrfValue(t *testing.T, page string) string {
	t.Helper()
	const needle = `name="csrf" value="`
	i := strings.Index(page, needle)
	if i < 0 {
		t.Fatal("csrf field missing")
	}
	rest := page[i+len(needle):]
	j := strings.Index(rest, `"`)
	if j <= 0 {
		t.Fatal("csrf value missing")
	}
	return rest[:j]
}

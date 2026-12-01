package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/database"
)

const (
	pomDatePath = "/org/grails/grails-core/6.0.0/grails-core-6.0.0.pom"
	pomDate     = "Tue, 05 Mar 2024 10:11:12 GMT"
	pomPath7    = "/org/grails/grails-core/7.0.0/grails-core-7.0.0.pom"
)

// pomDateUpstream serves a .pom with the Last-Modified in *date, none
// when it is empty, and counts its requests.
func pomDateUpstream(t *testing.T, date *atomic.Value) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if d, _ := date.Load().(string); d != "" {
			w.Header().Set("Last-Modified", d)
		}
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func pomRequest(h http.Handler, method string) *httptest.ResponseRecorder {
	return pomAt(h, method, pomDatePath)
}

func pomAt(h http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

// pomHandlers returns a function building a handler, with nothing tried
// yet, that serves up as the default repository and at /repo/ as "repo".
func pomHandlers(t *testing.T, up *httptest.Server) (*database.DB, func() http.Handler) {
	t.Helper()
	proxy, db, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	return db, func() http.Handler {
		return NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).
			WithRepositories(map[string]string{"repo": up.URL + "/repo"}).Routes()
	}
}

// forgetTimes drops stored publish times, as a proxy that didn't keep them
// with cooldown off left them.
func forgetTimes(t *testing.T, db *database.DB) {
	t.Helper()
	if _, err := db.Exec("UPDATE versions SET published_at = NULL"); err != nil {
		t.Fatal(err)
	}
}

// With cooldown off, a .pom carries the version's publish time, on the
// miss and on hits.
func TestMavenPomCarriesPublishTime(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, requests := pomDateUpstream(t, &date)
	proxy, _, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	h := NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).Routes()

	for _, step := range []struct{ name, method string }{
		{"cold HEAD", http.MethodHead},
		{"cached GET", http.MethodGet},
		{"cached HEAD", http.MethodHead},
	} {
		w := pomRequest(h, step.method)
		if w.Code != http.StatusOK || w.Header().Get("Last-Modified") != pomDate {
			t.Errorf("%s: status %d, Last-Modified %q; want 200, %q", step.name, w.Code, w.Header().Get("Last-Modified"), pomDate)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("upstream requests = %d, want 1", n)
	}
}

// A .pom whose upstream sends no Last-Modified gets none, not the fetch
// time, while one that sends it gets it.
func TestMavenPomNoInventedDate(t *testing.T) {
	var date atomic.Value
	date.Store("")
	up, _ := pomDateUpstream(t, &date)
	db, handler := pomHandlers(t, up)
	h := handler()

	for _, method := range []string{http.MethodGet, http.MethodGet, http.MethodHead} {
		if w := pomRequest(h, method); w.Code != http.StatusOK || w.Header().Get("Last-Modified") != "" {
			t.Errorf("%s: status %d, Last-Modified %q; want 200 and none", method, w.Code, w.Header().Get("Last-Modified"))
		}
	}
	forgetTimes(t, db)
	if w := pomRequest(handler(), http.MethodHead); w.Header().Get("Last-Modified") != "" {
		t.Errorf("pre-upgrade HEAD: Last-Modified %q, want none", w.Header().Get("Last-Modified"))
	}
	date.Store(pomDate)
	if lm := pomAt(h, http.MethodGet, pomPath7).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf("dated .pom: Last-Modified %q, want %q", lm, pomDate)
	}
}

// Upstream is asked for a missing time once: the fetch, then one lookup
// by each handler, not one on every HEAD.
func TestMavenPomNoDateAskedOnce(t *testing.T) {
	var date atomic.Value
	date.Store("")
	up, requests := pomDateUpstream(t, &date)
	db, handler := pomHandlers(t, up)

	h := handler()
	for range 5 {
		pomRequest(h, http.MethodHead)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("fetched .pom: upstream requests = %d, want 2", n)
	}
	forgetTimes(t, db)
	h = handler()
	for range 5 {
		pomRequest(h, http.MethodHead)
	}
	if n := requests.Load(); n != 3 {
		t.Errorf("pre-upgrade .pom: upstream requests = %d, want 3", n)
	}
}

// A .pom cached without its time, as before the upgrade, gets it on its
// first GET and on its first HEAD, and so does the next version's.
func TestMavenPomTimeBackfilled(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, requests := pomDateUpstream(t, &date)
	db, handler := pomHandlers(t, up)
	pomRequest(handler(), http.MethodGet)
	pomAt(handler(), http.MethodGet, pomPath7)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		forgetTimes(t, db)
		before := requests.Load()
		h := handler()
		for i, p := range []string{pomDatePath, pomDatePath, pomPath7} {
			if lm := pomAt(h, method, p).Header().Get("Last-Modified"); lm != pomDate {
				t.Errorf("%s %d: Last-Modified %q, want %q", method, i+1, lm, pomDate)
			}
		}
		if n := requests.Load() - before; n != 2 {
			t.Errorf("%s: upstream requests = %d, want 2", method, n)
		}
	}
}

// With upstream hanging, the first request on a pre-upgrade .pom waits
// pomTimeWait for its time and the next does not wait.
func TestMavenPomTimeHungUpstream(t *testing.T) {
	var hang atomic.Bool
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() && r.Method == http.MethodHead {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Last-Modified", pomDate)
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	db, handler := pomHandlers(t, srv)
	pomRequest(handler(), http.MethodGet)
	forgetTimes(t, db)
	hang.Store(true)

	for _, method := range []string{http.MethodHead, http.MethodGet} {
		h := handler()
		for i, want := range []time.Duration{time.Second, 0} {
			start := time.Now()
			w := pomRequest(h, method)
			took := time.Since(start)
			if took < want-100*time.Millisecond || took > want+300*time.Millisecond {
				t.Errorf("%s %d took %v, want about %v", method, i+1, took, want)
			}
			if w.Code != http.StatusOK || w.Header().Get("Last-Modified") != "" {
				t.Errorf("%s %d: status %d, Last-Modified %q; want 200 and none", method, i+1, w.Code, w.Header().Get("Last-Modified"))
			}
		}
	}
}

// A jar and a SNAPSHOT .pom get no date, nor does a .pom dated in the
// future.
func TestMavenPomDateScope(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, _ := pomDateUpstream(t, &date)
	_, handler := pomHandlers(t, up)
	h := handler()
	head := func(path string) string { return pomAt(h, http.MethodHead, path).Header().Get("Last-Modified") }

	pomRequest(h, http.MethodGet)
	if lm := head("/org/grails/grails-core/6.0.0/grails-core-6.0.0.jar"); lm != "" {
		t.Errorf("jar: Last-Modified %q, want none", lm)
	}
	if lm := head("/org/grails/grails-core/6.1.0-SNAPSHOT/grails-core-6.1.0-SNAPSHOT.pom"); lm != "" {
		t.Errorf("SNAPSHOT pom: Last-Modified %q, want none", lm)
	}
	date.Store("Fri, 01 Jan 2100 00:00:00 GMT")
	if lm := head(pomPath7); lm != "" {
		t.Errorf("future date: Last-Modified %q, want none", lm)
	}
}

// A named repository's pre-upgrade .pom gets the time from its own
// upstream, stored under its own key.
func TestMavenPomTimeRepository(t *testing.T) {
	const repoDate = "Wed, 06 Mar 2024 10:11:12 GMT"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", pomDate)
		if strings.HasPrefix(r.URL.Path, "/repo/") {
			w.Header().Set("Last-Modified", repoDate)
		}
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	db, handler := pomHandlers(t, srv)
	pomAt(handler(), http.MethodGet, "/repo"+pomDatePath)
	forgetTimes(t, db)

	h := handler()
	if lm := pomAt(h, http.MethodGet, "/repo"+pomDatePath).Header().Get("Last-Modified"); lm != repoDate {
		t.Errorf("repository GET: Last-Modified %q, want %q", lm, repoDate)
	}
	key := canonicalVersionPURL("maven", "org.grails:grails-core", "6.0.0") + "?repository_url=" + url.QueryEscape(srv.URL+"/repo")
	if ver, err := db.GetVersionByPURL(key); err != nil || ver == nil || !ver.PublishedAt.Valid {
		t.Fatalf("stored time under %s: %v, %v", key, ver, err)
	}
	if lm := pomRequest(h, http.MethodHead).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf("default HEAD: Last-Modified %q, want %q", lm, pomDate)
	}
}

// A pre-upgrade Gradle .module gets the version's time from its .pom.
func TestMavenModuleTime(t *testing.T) {
	const modulePath = "/org/grails/grails-core/6.0.0/grails-core-6.0.0.module"
	var date atomic.Value
	date.Store(pomDate)
	up, _ := pomDateUpstream(t, &date)
	db, handler := pomHandlers(t, up)
	pomAt(handler(), http.MethodGet, modulePath)
	forgetTimes(t, db)

	if lm := pomAt(handler(), http.MethodGet, modulePath).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf(".module GET: Last-Modified %q, want %q", lm, pomDate)
	}
}

// Once a wait for upstream times out, requests for other versions don't
// wait.
func TestMavenPomTimeBreaker(t *testing.T) {
	var hang atomic.Bool
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() && r.Method == http.MethodHead {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Last-Modified", pomDate)
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	db, handler := pomHandlers(t, srv)
	poms := []string{pomDatePath, pomPath7, "/org/grails/grails-core/8.0.0/grails-core-8.0.0.pom"}
	for _, p := range poms {
		pomAt(handler(), http.MethodGet, p)
	}
	forgetTimes(t, db)
	hang.Store(true)

	h := handler()
	for i, p := range poms {
		start := time.Now()
		pomAt(h, http.MethodGet, p)
		if slow := time.Since(start) > 500*time.Millisecond; slow != (i == 0) {
			t.Errorf("GET %s: slow %v, want %v", p, slow, i == 0)
		}
	}
}

// A repository that sends no Last-Modified does not stop lookups in
// another.
func TestMavenPomTimePausePerRepo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/repo/") {
			w.Header().Set("Last-Modified", pomDate)
		}
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	db, handler := pomHandlers(t, srv)
	h := handler()
	pomRequest(h, http.MethodGet)
	forgetTimes(t, db)

	pomAt(h, http.MethodGet, "/repo"+pomDatePath)
	pomAt(h, http.MethodHead, "/repo"+pomDatePath)
	if lm := pomRequest(h, http.MethodHead).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf("default HEAD: Last-Modified %q, want %q", lm, pomDate)
	}
}

// With cooldown on, the cooldown check's lookup is the only one.
func TestMavenPomCooldownAsksOnce(t *testing.T) {
	var date atomic.Value
	date.Store("")
	up, requests := pomDateUpstream(t, &date)
	proxy, _, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	handler := func() http.Handler { return NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).Routes() }
	pomRequest(handler(), http.MethodGet)

	before := requests.Load()
	pomRequest(handler(), http.MethodHead)
	if n := requests.Load() - before; n != 1 {
		t.Errorf("upstream requests = %d, want 1", n)
	}
}

// A package exempt from cooldown gets its pre-upgrade .pom's time too.
func TestMavenPomTimeCooldownExempt(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, _ := pomDateUpstream(t, &date)
	proxy, db, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	proxy.Cooldown = &cooldown.Config{Default: "3d", Packages: map[string]string{mavenPackagePURL("org.grails", "grails-core"): "0"}}
	handler := func() http.Handler { return NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).Routes() }
	pomRequest(handler(), http.MethodGet)
	forgetTimes(t, db)

	if lm := pomRequest(handler(), http.MethodHead).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf("Last-Modified %q, want %q", lm, pomDate)
	}
}

// With direct_serve, a HEAD on a .pom, marked as the server marks every
// HEAD, is still answered with the version's publish time.
func TestMavenPomDateDirectServe(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, _ := pomDateUpstream(t, &date)
	proxy, _, store, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	proxy.DirectServe = true
	store.signedURL = "https://bucket.example/signed"
	h := NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).Routes()
	head := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodHead, pomDatePath, nil)
		h.ServeHTTP(w, r.WithContext(ServingHead(r.Context())))
		return w
	}

	for _, name := range []string{"cold HEAD", "cached HEAD"} {
		if w := head(); w.Code != http.StatusOK || w.Header().Get("Last-Modified") != pomDate {
			t.Errorf("%s: status %d, Last-Modified %q; want 200, %q", name, w.Code, w.Header().Get("Last-Modified"), pomDate)
		}
	}
}

// A client that hangs up during a lookup does not pause its repository.
func TestMavenPomTimeClientGone(t *testing.T) {
	var hang atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && hang.Load() {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Last-Modified", pomDate)
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	db, handler := pomHandlers(t, srv)
	h := handler()
	pomAt(h, http.MethodGet, pomDatePath)
	pomAt(h, http.MethodGet, pomPath7)
	forgetTimes(t, db)

	hang.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodHead, pomDatePath, nil).WithContext(ctx))
	hang.Store(false)

	if lm := pomAt(h, http.MethodHead, pomPath7).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf("Last-Modified %q, want %q", lm, pomDate)
	}
}

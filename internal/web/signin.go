package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	cookieName = "dits_session"
	cookieAge  = 90 * 24 * time.Hour
)

// SetToken makes browsers sign in with a server's access token. Call it before
// serving.
func (p *Pages) SetToken(token string) { p.token = token }

// session is what the cookie of a signed-in browser holds. It is made from the
// token but does not give it away, and a new token ends all sessions. It lets a
// browser read, never write: see Allowed.
func session(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("dits browser session"))
	return hex.EncodeToString(mac.Sum(nil))
}

func (p *Pages) signedIn(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	return p.token != "" && err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(session(p.token))) == 1
}

// Allowed reports whether a browser has signed in and only wants to read.
func (p *Pages) Allowed(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && p.signedIn(r)
}

// Open reports whether a path can be used without signing in.
func Open(path string) bool {
	return path == "/signin" || path == "/signout" || strings.HasPrefix(path, "/static/")
}

// SendToSignIn answers a request for a page by somebody not signed in.
func SendToSignIn(w http.ResponseWriter, r *http.Request) {
	to := "/signin"
	if r.Method == http.MethodGet && r.URL.Path != "/" {
		to += "?next=" + url.QueryEscape(r.URL.RequestURI())
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// here returns a path on this server to go on to. An address elsewhere, which a
// link to the sign-in page could carry, gives the overview.
func here(next string) string {
	u, err := url.Parse(next)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n\t") {
		return "/"
	}
	return next
}

func (p *Pages) signIn(w http.ResponseWriter, r *http.Request) {
	next := here(r.FormValue("next"))
	if p.token == "" || p.signedIn(r) {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	wrong := false
	if r.Method == http.MethodPost {
		given, want := sha256.Sum256([]byte(strings.TrimSpace(r.PostFormValue("token")))), sha256.Sum256([]byte(p.token))
		if subtle.ConstantTimeCompare(given[:], want[:]) == 1 {
			http.SetCookie(w, p.cookie(r, session(p.token), int(cookieAge.Seconds())))
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		wrong = true
		p.logger.WarnContext(r.Context(), "browser gave a wrong access token", "from", r.RemoteAddr)
	}
	// The project's name is not for those outside.
	status := http.StatusOK
	if wrong {
		status = http.StatusUnauthorized
	}
	p.renderStatus(w, r, status, "signin", &project{now: time.Now()}, "Sign in", map[string]any{"Next": next, "Wrong": wrong})
}

func (p *Pages) signOut(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, p.cookie(r, "", -1))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (p *Pages) cookie(r *http.Request, value string, age int) *http.Cookie {
	return &http.Cookie{
		Name: cookieName, Value: value, Path: "/", MaxAge: age, HttpOnly: true,
		// Lax, so that a link to an item in a chat works. All that it opens is read-only.
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	}
}

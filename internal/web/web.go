// Package web shows people what is going on in a project: what needs them, who
// is working on what, what is next, and what was done. It only shows. Changes
// are signed with the key of whoever makes them, and a browser has none.
package web

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store"
)

//go:embed templates static
var files embed.FS

// Pages serves the pages for people.
type Pages struct {
	db     store.DB
	blobs  blob.Store
	logger *slog.Logger
	token  string // to sign in with; empty: anyone may read
}

func New(db store.DB, blobs blob.Store, logger *slog.Logger) *Pages {
	return &Pages{db: db, blobs: blobs, logger: logger}
}

// Routes adds the pages to a router.
func (p *Pages) Routes(r chi.Router) {
	static, err := fs.Sub(files, "static")
	if err != nil {
		panic(err) // the files are part of the program
	}
	r.Group(func(r chi.Router) {
		r.Use(safeHeaders)
		r.Get("/", p.overview)
		r.Get("/signin", p.signIn)
		r.Post("/signin", p.signIn)
		r.Post("/signout", p.signOut)
		r.Get("/items", p.items)
		r.Get("/work/{id}", p.item)
		r.Get("/work/{id}/files/{file}", p.file)
		r.Handle("/static/*", http.StripPrefix("/static/", http.FileServerFS(static)))
	})
}

// safeHeaders keeps what agents wrote from doing anything in a browser but be
// read, should it ever get past the templates' escaping.
func safeHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "private, no-cache")
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		next.ServeHTTP(w, r)
	})
}

var templates = func() map[string]*template.Template {
	out := map[string]*template.Template{}
	for _, name := range []string{"overview", "items", "item", "missing", "signin"} {
		out[name] = template.Must(template.New("layout.html").Funcs(template.FuncMap{
			"when": func(t time.Time) template.HTML { return "" }, // replaced for each page
			"left": func(t time.Time) string { return "" },
			"lead": lead, "words": strings.Fields,
		}).ParseFS(files, "templates/layout.html", "templates/parts.html", "templates/"+name+".html"))
	}
	return out
}()

// project is what every page is made from.
type project struct {
	meta *domain.MetaConfig
	q    *domain.Queue
	who  *domain.People
	now  time.Time
}

func (p *Pages) load(ctx context.Context) (*project, error) {
	meta, err := p.db.GetCurrentMeta(ctx)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, fmt.Errorf("this server has no project settings")
	}
	items, err := p.db.ListWorkItems(ctx, store.WorkItemFilter{})
	if err != nil {
		return nil, err
	}
	names, err := p.db.GetActorNames(ctx)
	if err != nil {
		return nil, err
	}
	return &project{meta, domain.NewQueue(items, meta), domain.NewPeople("", names), time.Now()}, nil
}

// name says who an actor is.
func (pr *project) name(id domain.ActorID) string {
	if id == "" {
		return "someone"
	}
	return pr.who.Show(id)
}

// render sends a page. It is made first, so that a failure gives an error and
// not half a page.
func (p *Pages) render(w http.ResponseWriter, r *http.Request, name string, pr *project, title string, data any) {
	p.renderStatus(w, r, http.StatusOK, name, pr, title, data)
}

func (p *Pages) renderStatus(w http.ResponseWriter, r *http.Request, status int, name string, pr *project, title string, data any) {
	key := "DITS"
	if pr.meta != nil {
		key = pr.meta.ProjectKey
	}
	t, err := templates[name].Clone()
	if err == nil {
		var b bytes.Buffer
		err = t.Funcs(template.FuncMap{
			"when": func(at time.Time) template.HTML { return when(at, pr.now) },
			"left": func(until time.Time) string { return span(until.Sub(pr.now)) },
		}).Execute(&b, map[string]any{"Project": key, "SignedIn": p.signedIn(r), "Title": title, "Page": name, "Data": data})
		if err == nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
			w.Write(b.Bytes())
			return
		}
	}
	p.fail(w, r, err)
}

func (p *Pages) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == nil { // otherwise the reader has left
		p.logger.ErrorContext(r.Context(), "page failed", slog.String("path", r.URL.Path), slog.Any("err", err))
	}
	http.Error(w, "This page could not be made. The server's log says why.", http.StatusInternalServerError)
}

// when is a time as people say it, with the exact one to point at.
func when(at, now time.Time) template.HTML {
	if at.IsZero() {
		return ""
	}
	text := "just now"
	if d := now.Sub(at); d >= time.Minute {
		text = span(d) + " ago"
	}
	return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s">%s</time>`,
		at.UTC().Format(time.RFC3339), at.UTC().Format("2006-01-02 15:04:05 UTC"), text))
}

// span is a length of time, no more exact than one needs.
func span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than 1 min"
	case d < 2*time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

func itoa(n int) string { return strconv.Itoa(n) }

func size(bytes int64) string {
	switch {
	case bytes < 1000:
		return fmt.Sprintf("%d bytes", bytes)
	case bytes < 1000*1000:
		return fmt.Sprintf("%.0f kB", float64(bytes)/1000)
	}
	return fmt.Sprintf("%.1f MB", float64(bytes)/1e6)
}

// words turns a name such as depends_on into words.
func words(name string) string { return strings.ReplaceAll(name, "_", " ") }

// lead is the start of a text, for lists.
func lead(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > 280 {
		text = strings.TrimSpace(string(r[:280])) + " …"
	}
	return text
}

// ref names an item and links to it.
type ref struct {
	ID, URL, Title string
}

func refTo(wi *domain.WorkItem) ref {
	id := string(wi.SharedID)
	if id == "" {
		id = string(wi.ID)
	}
	return ref{id, "/work/" + url.PathEscape(id), wi.Title}
}

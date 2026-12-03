package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	webthings "github.com/donseba/go-webthings"
	"github.com/donseba/go-webthings/auth"
	"github.com/donseba/go-webthings/frontend"
)

// The public demo, as at demo.gowebthings.com, runs with WEBTHINGS_DEMO=true.
// Visitors look around the admin with an account of their own that may read
// every section but change nothing: "Try the admin" on the website makes
// one, signs them in and opens the admin. Such guest accounts are removed
// after guestLifetime. The demo is reset by starting it on an empty state
// folder, every night.
const (
	// demoKey is the key of the demo module, and of its visitor actions at
	// /_/demo/.
	demoKey = "demo"

	// demoGroup is the name of the group whose rights guests get: read in
	// every section.
	demoGroup = "Demo visitors (read only)"

	// guestDomain ends the address of every guest account. .invalid never
	// receives mail, and the suffix tells guests from other accounts.
	guestDomain = "@guest.demo.invalid"

	// guestLifetime is how long a guest account lasts.
	guestLifetime = 3 * time.Hour

	// maxGuests is the most guest accounts at once; beyond it the demo asks
	// visitors to come back later.
	maxGuests = 300
)

// coreSections are the admin sections of core with rights of their own,
// next to one per module instance.
var coreSections = []string{"pages", "media", "site"}

// demo is the demo mode of the site.
type demo struct {
	// enabled turns the demo on; off, the module adds nothing and the
	// template function demo returns "".
	enabled bool
	// secure marks the session cookie Secure, as the admin does unless
	// Config.Insecure.
	secure bool
	// sections are the admin sections guests may read.
	sections []string
	// app is the site, set once it is made.
	app *webthings.App

	mu sync.Mutex
	// tryPath is the address of "Try the admin", set by the module's setup.
	tryPath string
	// group is the ID of demoGroup, set by prepare.
	group string
}

// newDemo returns the demo mode for a site with modules.
func newDemo(enabled, secure bool, modules []webthings.Module) *demo {
	sections := append([]string(nil), coreSections...)

	for _, module := range modules {
		sections = append(sections, module.Key)
	}

	return &demo{enabled: enabled, secure: secure, sections: sections}
}

// module is the demo's module: the visitor actions at /_/demo/ and the
// template function demo, the address of "Try the admin" while the demo is
// on and "" otherwise, for a bar on every page.
func (d *demo) module() webthings.Module {
	return webthings.Module{
		Type:  "demo",
		Key:   demoKey,
		Title: "Demo",
		Setup: d.setup,
		Funcs: d.funcs(),
	}
}

// funcs are the template functions the demo offers to every template.
//
// go-clue:funcmap
func (d *demo) funcs() template.FuncMap {
	return template.FuncMap{
		//go-clue:sig func() string
		"demo": d.try,
	}
}

func (d *demo) setup(env webthings.Env) (webthings.Parts, error) {
	if !d.enabled {
		return webthings.Parts{}, nil
	}

	actions := env.Actions()
	actions.Use(frontend.Limits(env.Key, frontend.ActionLimits{Posts: 5, Window: time.Hour}))
	actions.Get("/admin", d.page).As("admin")
	actions.Post("/admin", d.signIn)

	d.mu.Lock()
	d.tryPath = actions.RoutePath("admin")
	d.mu.Unlock()

	return webthings.Parts{}, nil
}

// try returns the address of "Try the admin", or "" while the demo is off.
func (d *demo) try() string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.tryPath
}

// prepare gives the read-only group the sections of the site, creating it
// on a new site. It runs after Start, before the site serves.
func (d *demo) prepare(ctx context.Context) error {
	if !d.enabled {
		return nil
	}

	groups, err := d.app.Auth.Groups(ctx)
	if err != nil {
		return err
	}

	group := auth.Group{Name: demoGroup}

	for _, existing := range groups {
		if existing.Name == demoGroup {
			group.ID = existing.ID
		}
	}

	group.Permissions = auth.Permissions{}
	for _, section := range d.sections {
		group.Permissions[section] = []string{auth.Read}
	}

	saved, err := d.app.Auth.SaveGroup(ctx, group)
	if err != nil {
		return err
	}

	d.mu.Lock()
	d.group = saved.ID
	d.mu.Unlock()

	return nil
}

// page explains the demo's admin and offers the button that opens it.
func (d *demo) page(w http.ResponseWriter, _ *http.Request) {
	writeDemoPage(w, http.StatusOK, demoPage{
		Title:  "Look around the admin",
		Action: d.try(),
		Text: []string{
			"This is the demo of go-webthings: the website of a made-up ceramics studio, Atelier Noord.",
			"You get an account of your own. It may open every part of the admin, but change nothing, and it is removed after three hours.",
			"Everything is reset every night. Until then, what visitors fill in on the website, such as comments and sign-ups, is visible to everyone in the admin, so do not enter anything real.",
		},
	})
}

// signIn makes a guest account, signs the visitor in with it and opens the
// admin.
func (d *demo) signIn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	guests, err := d.guests(ctx)
	if err != nil {
		d.fail(w, err)

		return
	}

	if len(guests) >= maxGuests {
		writeDemoPage(w, http.StatusServiceUnavailable, demoPage{
			Title: "The demo is busy",
			Text:  []string{"Many visitors are looking around right now. Please try again in an hour."},
		})

		return
	}

	token, err := d.guest(ctx, auth.Token(r))
	if err != nil {
		d.fail(w, err)

		return
	}

	auth.SetCookie(w, token, d.secure)
	http.Redirect(w, r, d.app.AdminPath()+"/", http.StatusSeeOther)
}

// guest creates a guest account in the read-only group and returns a
// session for it; previous is the browser's session, which it ends.
func (d *demo) guest(ctx context.Context, previous string) (string, error) {
	d.mu.Lock()
	group := d.group
	d.mu.Unlock()

	if group == "" {
		return "", errors.New("demo: the read-only group is not prepared")
	}

	id := randomHex(4)
	email := "guest-" + id + guestDomain
	password := base64.RawURLEncoding.EncodeToString(randomBytes(24))

	user, err := d.app.Auth.CreateUser(ctx, email, "Guest "+id[:4], password, auth.Editor)
	if err != nil {
		return "", err
	}

	if err := d.app.Auth.SetUserGroups(ctx, user.ID, []string{group}); err != nil {
		return "", err
	}

	return d.app.Auth.Login(ctx, email, password, previous)
}

// guests returns the guest accounts.
func (d *demo) guests(ctx context.Context) ([]auth.User, error) {
	users, err := d.app.Auth.Users(ctx)
	if err != nil {
		return nil, err
	}

	var guests []auth.User

	for _, user := range users {
		if strings.HasSuffix(user.Email, guestDomain) {
			guests = append(guests, user)
		}
	}

	return guests, nil
}

// removeGuests deletes the guest accounts older than guestLifetime at now,
// with their sessions, and returns how many it deleted.
func (d *demo) removeGuests(ctx context.Context, now time.Time) (int, error) {
	guests, err := d.guests(ctx)
	if err != nil {
		return 0, err
	}

	removed := 0

	for _, guest := range guests {
		if now.Sub(guest.CreatedAt) < guestLifetime {
			continue
		}

		if err := d.app.Auth.DeleteUser(ctx, guest.ID); err != nil {
			return removed, err
		}

		removed++
	}

	return removed, nil
}

// cleanup removes old guest accounts every ten minutes until ctx ends.
func (d *demo) cleanup(ctx context.Context) {
	if !d.enabled {
		return
	}

	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if _, err := d.removeGuests(ctx, now); err != nil {
				log.Printf("demo: removing guests: %v", err)
			}
		}
	}
}

func (d *demo) fail(w http.ResponseWriter, err error) {
	log.Printf("demo: %v", err)
	writeDemoPage(w, http.StatusInternalServerError, demoPage{
		Title: "Something went wrong",
		Text:  []string{"The admin could not be opened. Please try again later."},
	})
}

// demoPage is a page of the demo's own, outside the theme.
type demoPage struct {
	Title string
	Text  []string
	// Action is the address the button posts to; without one the page has
	// no button.
	Action string
}

var demoTemplate = template.Must(template.New("demo").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{.Title}} · Atelier Noord demo</title>
<style>
body { margin: 0; font: 1.0625rem/1.6 system-ui, sans-serif; color: #2b2622; background: #f6f1ea; }
main { max-width: 34rem; margin: 12vh auto; padding: 0 1.25rem; }
h1 { font-weight: 500; font-size: 1.75rem; margin: 0 0 1rem; }
button { font: inherit; padding: 0.7rem 1.4rem; border: 0; border-radius: 0.4rem; background: #2b2622; color: #f6f1ea; cursor: pointer; }
a { color: inherit; }
</style>
</head>
<body>
<main>
<h1>{{.Title}}</h1>
{{range .Text}}<p>{{.}}</p>
{{end}}{{with .Action}}<form method="post" action="{{.}}"><button type="submit">Open the admin</button></form>
{{end}}<p><a href="/">Back to the website</a></p>
</main>
</body>
</html>
`))

func writeDemoPage(w http.ResponseWriter, status int, page demoPage) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)

	if err := demoTemplate.Execute(w, page); err != nil {
		log.Printf("demo: %v", err)
	}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return b
}

func randomHex(n int) string {
	return hex.EncodeToString(randomBytes(n))
}

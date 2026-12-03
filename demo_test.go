package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	webthings "github.com/donseba/go-webthings"
	"github.com/donseba/go-webthings/auth"
	"github.com/donseba/go-webthings/frontend"
	"github.com/donseba/go-webthings/locales"
	"github.com/donseba/go-webthings/modules/lists"
	"github.com/donseba/go-webthings/sitetest"
)

var registerFormThemeOnce = sync.OnceValue(registerFormTheme)

// startDemo starts the demo as run does, signed in as administrator, with
// its sample content and, when enabled, demo mode.
func startDemo(t *testing.T, enabled bool) (*sitetest.Site, *demo) {
	t.Helper()

	translations, err := frontend.Translations("translations")
	if err != nil {
		t.Fatal(err)
	}

	imports, err := importMap()
	if err != nil {
		t.Fatal(err)
	}

	if err := registerFormThemeOnce(); err != nil {
		t.Fatal(err)
	}

	modules := siteModules()
	mode := newDemo(enabled, false, modules)

	s := sitetest.StartWith(t, sitetest.Options{
		Files: os.DirFS("templates"),
		Configure: func(config *webthings.Config) {
			config.Name = "Atelier Noord"
			config.Locales = locales.Config{Default: "nl", Enabled: []string{"nl", "en"}}
			config.AdminLanguage = "en"
			config.ImportMap = imports
			config.FormTheme = formTheme
			config.Translations = translations
		},
		Prepare: func(app *webthings.App) error {
			mode.app = app

			return nil
		},
	}, append(modules, mode.module())...)

	ctx := context.Background()

	if err := seed(ctx, s.App); err != nil {
		t.Fatal(err)
	}

	if err := mode.prepare(ctx); err != nil {
		t.Fatal(err)
	}

	return s, mode
}

func TestDemoOff(t *testing.T) {
	s, _ := startDemo(t, false)
	visitor := s.Visitor()

	visitor.Expect("/_/demo/admin", http.StatusNotFound)
	visitor.ExpectMissing("/nl/", `class="demo-bar"`)
}

func TestDemoGuest(t *testing.T) {
	s, mode := startDemo(t, true)
	visitor := s.Visitor()

	visitor.Expect("/nl/", http.StatusOK, `class="demo-bar"`, `href="/_/demo/admin"`)
	visitor.Expect("/_/demo/admin", http.StatusOK, `<form method="post" action="/_/demo/admin">`, "change nothing")

	status, body := visitor.PostStatus("/_/demo/admin", "/_/demo/admin", url.Values{})
	if status != http.StatusOK || !strings.Contains(body, "Guest ") {
		t.Fatalf("the guest did not land in the admin: %d\n%.400s", status, body)
	}

	guests, err := mode.guests(context.Background())
	if err != nil || len(guests) != 1 {
		t.Fatalf("guests %v, %v", guests, err)
	}

	guest := guests[0]
	if guest.Role != auth.Editor {
		t.Fatalf("a guest is %s", guest.Role)
	}

	groups, err := s.App.Auth.UserGroups(context.Background(), guest.ID)
	if err != nil || !slices.Equal(groups, []string{mode.group}) {
		t.Fatalf("a guest is in %v, %v", groups, err)
	}

	// Administrators only: a guest is refused.
	for _, path := range []string{"/admin/accounts", "/admin/groups"} {
		if status, _ := visitor.Get(path); status != http.StatusForbidden {
			t.Errorf("GET %s as a guest: %d, want 403", path, status)
		}
	}
}

func TestRemoveGuests(t *testing.T) {
	s, mode := startDemo(t, true)
	ctx := context.Background()

	old, err := mode.guest(ctx, "")
	if err != nil || old == "" {
		t.Fatalf("guest: %q, %v", old, err)
	}

	guests, err := mode.guests(ctx)
	if err != nil || len(guests) != 1 {
		t.Fatalf("guests %v, %v", guests, err)
	}

	// Not yet: the account is new.
	if removed, err := mode.removeGuests(ctx, time.Now()); err != nil || removed != 0 {
		t.Fatalf("removed %d, %v; want none", removed, err)
	}

	removed, err := mode.removeGuests(ctx, time.Now().Add(guestLifetime+time.Minute))
	if err != nil || removed != 1 {
		t.Fatalf("removed %d, %v; want the guest", removed, err)
	}

	// The administrator stays.
	users, err := s.App.Auth.Users(ctx)
	if err != nil || len(users) != 1 || users[0].Email != "admin@example.test" {
		t.Fatalf("left %v, %v", users, err)
	}
}

var (
	adminLink  = regexp.MustCompile(`href="(/admin[^"#]*)"`)
	postForm   = regexp.MustCompile(`(?is)<form\b([^>]*\bmethod="post"[^>]*)>(.*?)</form>`)
	attribute  = regexp.MustCompile(`(?is)\b([a-z-]+)="([^"]*)"`)
	formInput  = regexp.MustCompile(`(?is)<(input|textarea|select|button)\b([^>]*)>`)
	htmxAction = regexp.MustCompile(`\b(?:hx-post|hx-put|hx-patch|hx-delete)="(/admin[^"]*)"`)
)

// post is a write the admin offers: a form or an htmx request, from a page.
type post struct {
	page   string
	action string
	values url.Values
}

func (p post) String() string {
	return p.action + " (from " + p.page + ")"
}

// TestGuestChangesNothing is the proof that guests only read. As
// administrator it opens every page of the admin it can reach and collects
// every form and htmx request it offers, with the values the form holds. A
// guest then opens the same pages and sends every one of those writes. The
// database must be the same afterwards, apart from what reading itself
// records, such as the session's last use.
func TestGuestChangesNothing(t *testing.T) {
	s, mode := startDemo(t, true)

	// Items in the trash, so its forms can restore and delete them.
	for _, key := range []string{"faq", "services"} {
		store := lists.Of(s.App, key).Store()

		items, err := store.List(context.Background())
		if err != nil || len(items) == 0 {
			t.Fatalf("%s: %d items, %v", key, len(items), err)
		}

		if err := store.Delete(context.Background(), items[0].ID); err != nil {
			t.Fatal(err)
		}
	}

	pages, posts := crawlAdmin(t, s)
	if len(pages) < 50 || len(posts) < 50 {
		t.Fatalf("the crawl found %d pages and %d writes; too few to prove anything", len(pages), len(posts))
	}

	guest := s.Visitor()
	if status, _ := guest.PostStatus("/_/demo/admin", "/_/demo/admin", url.Values{}); status != http.StatusOK {
		t.Fatalf("no guest session: %d", status)
	}

	// What a guest's reading records is no change.
	before := snapshot(t, s.App)

	var refused []string

	for _, page := range pages {
		status, _ := guest.Get(page)

		switch status {
		case http.StatusOK:
		case http.StatusForbidden:
			refused = append(refused, page)
		default:
			t.Errorf("GET %s as a guest: %d", page, status)
		}
	}

	read := snapshot(t, s.App)
	volatile := changed(before, read)

	// Every section's own page opens for a guest.
	for _, section := range mode.sections {
		path := "/admin/" + section
		if slices.Contains(pages, path) && slices.Contains(refused, path) {
			t.Errorf("a guest may not read %s", path)
		}
	}

	statuses := map[int]int{}

	for _, write := range posts {
		// Straight to the action: a guest may not open the pages of
		// administrators only, such as Backup, but could still post.
		status, _, _ := guest.Send(write.action, write.values)
		statuses[status]++

		if status != http.StatusForbidden {
			t.Logf("POST %s as a guest: %d", write, status)
		}
	}

	after := snapshot(t, s.App)

	for _, table := range changed(read, after) {
		if !slices.Contains(volatile, table) {
			t.Errorf("a guest's posts changed table %s", table)
		}
	}

	t.Logf("%d pages (%d refused to guests), %d writes, answers %v, tables that reading changes %v",
		len(pages), len(refused), len(posts), statuses, volatile)

	if statuses[http.StatusForbidden] < len(posts)/2 {
		t.Errorf("only %d of %d writes were refused with 403: %v", statuses[http.StatusForbidden], len(posts), statuses)
	}

	// The control: the same writes from the administrator do change the
	// site, so the guest's would have, had the admin let them through.
	for _, write := range posts {
		_, _, _ = s.Send(write.action, write.values)
	}

	written := changed(after, snapshot(t, s.App))
	t.Logf("the administrator's writes changed %d tables", len(written))

	if len(written) < 10 {
		t.Errorf("the administrator's writes changed only %v; the writes prove little", written)
	}
}

// crawlAdmin opens every admin page the administrator s reaches from the
// dashboard and returns the pages and the writes they offer.
func crawlAdmin(t *testing.T, s *sitetest.Site) ([]string, []post) {
	t.Helper()

	queue := []string{"/admin/"}
	seen := map[string]bool{"/admin/": true}
	writes := map[string]post{}

	var pages []string

	for len(queue) > 0 && len(pages) < 1000 {
		page := queue[0]
		queue = queue[1:]

		status, body := s.Get(page)
		if status != http.StatusOK || !strings.Contains(body, "<html") {
			continue
		}

		pages = append(pages, page)

		for _, match := range adminLink.FindAllStringSubmatch(body, -1) {
			link := html.UnescapeString(match[1])
			if !seen[link] && crawlable(link) {
				seen[link] = true
				queue = append(queue, link)
			}
		}

		for _, write := range offered(page, body) {
			if _, ok := writes[write.action+"|"+write.values.Encode()]; !ok && postable(write.action) {
				writes[write.action+"|"+write.values.Encode()] = write
			}
		}
	}

	keys := make([]string, 0, len(writes))
	for key := range writes {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	posts := make([]post, 0, len(keys))
	for _, key := range keys {
		posts = append(posts, writes[key])
	}

	return pages, posts
}

// crawlable leaves out the links that are no admin page: sign-out, files,
// downloads and images.
func crawlable(link string) bool {
	for _, skip := range []string{"/logout", "/download", ".csv", ".zip", "/qr", "/export", "/files/", "/assets/", "/packages/"} {
		if strings.Contains(link, skip) {
			return false
		}
	}

	return true
}

// postable keeps the writes of the admin. It leaves out the visitor forms
// of the website, which previews in the admin show and anyone may post, the
// writes a guest may do to their own account, and signing out, which would
// end the guest's session.
func postable(action string) bool {
	return strings.HasPrefix(action, "/admin/") &&
		!strings.Contains(action, "/logout") &&
		!strings.HasPrefix(action, "/admin/account")
}

// offered returns the writes of a page: each post form once per submit
// button, with the values its fields hold, and each htmx request.
func offered(page, body string) []post {
	var writes []post

	for _, form := range postForm.FindAllStringSubmatch(body, -1) {
		action := attributes(form[1])["action"]
		if action == "" {
			action = page
		}

		values := url.Values{}

		var buttons []url.Values

		for _, field := range formInput.FindAllStringSubmatch(form[2], -1) {
			attrs := attributes(field[2])
			name := attrs["name"]

			if name == "" {
				continue
			}

			switch strings.ToLower(field[1]) {
			case "button":
				buttons = append(buttons, url.Values{name: {attrs["value"]}})
			case "input":
				kind := attrs["type"]
				if kind == "submit" {
					buttons = append(buttons, url.Values{name: {attrs["value"]}})

					continue
				}

				// Every checkbox is ticked, so a form that acts on the
				// items a visitor selects, such as the trash, gets them all.
				if kind == "radio" && !hasAttribute(field[2], "checked") {
					continue
				}

				values.Add(name, attrs["value"])
			default:
				values.Add(name, "")
			}
		}

		if len(buttons) == 0 {
			buttons = []url.Values{{}}
		}

		for _, button := range buttons {
			all := url.Values{}

			for key, list := range values {
				all[key] = slices.Clone(list)
			}

			for key, list := range button {
				all[key] = list
			}

			writes = append(writes, post{page: page, action: html.UnescapeString(action), values: all})
		}
	}

	for _, match := range htmxAction.FindAllStringSubmatch(body, -1) {
		writes = append(writes, post{page: page, action: html.UnescapeString(match[1]), values: url.Values{}})
	}

	return writes
}

func attributes(tag string) map[string]string {
	attrs := map[string]string{}

	for _, match := range attribute.FindAllStringSubmatch(tag, -1) {
		attrs[strings.ToLower(match[1])] = html.UnescapeString(match[2])
	}

	return attrs
}

func hasAttribute(tag, name string) bool {
	return regexp.MustCompile(`(?i)\b` + name + `\b`).MatchString(tag)
}

// snapshot returns a digest of every table's rows.
func snapshot(t *testing.T, app *webthings.App) map[string]string {
	t.Helper()

	ctx := context.Background()

	var tables []string
	if err := app.DB.Select(ctx, &tables, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`); err != nil {
		t.Fatal(err)
	}

	digests := map[string]string{}

	for _, table := range tables {
		rows, err := app.DB.Query(ctx, `SELECT * FROM "`+table+`"`)
		if err != nil {
			t.Fatal(err)
		}

		var lines []string

		for rows.Next() {
			row, err := rows.SliceScan()
			if err != nil {
				t.Fatal(err)
			}

			lines = append(lines, fmt.Sprint(row))
		}

		_ = rows.Close()

		sort.Strings(lines)
		digests[table] = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(lines, "\n"))))
	}

	return digests
}

// changed returns the tables whose digest differs between a and b.
func changed(a, b map[string]string) []string {
	var tables []string

	for table, digest := range b {
		if a[table] != digest {
			tables = append(tables, table)
		}
	}

	for table := range a {
		if _, ok := b[table]; !ok {
			tables = append(tables, table)
		}
	}

	sort.Strings(tables)

	return tables
}

package server

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/loto/core"
)

// The HTML views for humans. The API in api.go and config.go serves the
// CLI and machines; this file and ui_locks.go / ui_config.go serve the
// browser, with the same permissions guarding the same actions. The two
// surfaces are one system: a grant that lets a machine lock something
// through the API lets a person lock it here, and neither can reach an
// action the other refuses.
//
// Templates live in p2/ and are mounted under the "loto" namespace, so a
// page is "@loto/dashboard.p2" and extends the theme's "@core/base.p2".
// The theme is Bulma; the markup below speaks Bulma's component
// vocabulary, not the framework default's.

//go:embed p2
var embeddedP2 embed.FS

// templateFS is the p2 directory with itself as the root, which is what
// mounting needs: "@loto/dashboard.p2" resolves to p2/dashboard.p2.
var templateFS = mustSub(embeddedP2, "p2")

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		// Unreachable: the embed directive above names the directory
		// literally, so a checkout without it does not build.
		panic("server: embedded template directory is missing: " + err.Error())
	}
	return sub
}

// registerUI mounts the human-facing surface: the sign-in flow, the
// navigation, and the pages. Sign-in and sign-out belong to the
// application rather than to any feature; they are about who you are,
// not about what you may do.
func registerUI(a *webapp.App, e *core.Engine) {
	svc := a.AuthService()

	// One Route("/") for the whole top level: chi refuses to mount the same
	// path twice, and the sign-in flow and the lock pages are one surface
	// anyway. The JSON API mounts /api/v1 beside it.
	a.Route("/", func(r webapp.Router) {
		r.Get("/", a.Public(home(a)))
		r.Get("/login", a.Public(loginPage(a)))
		r.Post("/login", a.Public(signIn(a, svc)))
		r.Post("/logout", r.RequireLogin(svc.LogoutHandler("/login")))

		registerLockRoutes(a, r, e)
		registerConfigRoutes(a, r)
	})

	registerNav(a)
}

// home sends a signed-in visitor to the lock board and everyone else to
// the sign-in page. The board's own guard answers whether the viewer may
// see it; a home page that decided the same question a second time is a
// second answer, and the two drift.
func home(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := auth.UserFrom(r); ok {
			a.SeeOther(w, r, "/locks")
			return
		}
		a.SeeOther(w, r, "/login")
	}
}

// loginPage renders the theme's sign-in form. The template belongs to the
// theme, which is why the name is namespace-qualified: an application may
// replace its own login design by mounting a file, and must not be able to
// replace the page the framework renders when the application is the thing
// that is broken.
func loginPage(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.View(w, r, "@core/login.p2", webapp.Context{
			"action": "/login",
			"next":   r.URL.Query().Get(auth.NextField),
		})
	}
}

// signIn is the service's login handler with the framework's failure page.
// The default failure response is a 401 with no body, which is correct for
// an API and useless to a person who mistyped a password: they need the
// field back. The message is one sentence for every reason the attempt
// failed, including "no such account", because the difference is what an
// enumeration attack reads.
func signIn(a *webapp.App, svc *auth.Service) http.HandlerFunc {
	return svc.LoginHandler(auth.LoginOptions{
		Fallback: "/locks",
		OnFailure: func(w http.ResponseWriter, r *http.Request, next string, err error) {
			a.View(w, r, "@core/login.p2", webapp.Context{
				"action":     "/login",
				"next":       next,
				"username":   r.FormValue(auth.UsernameField),
				"loginError": "That username and password did not match.",
			})
		},
	})
}

// registerNav places the application in the navigation. Each item names
// the same grant the route behind it is gated on, so a visible link and a
// refused destination cannot disagree. The lock board is the home page and
// carries no grant: lock visibility is operational awareness, and the
// board's route asks for an identity rather than a permission.
func registerNav(a *webapp.App) {
	a.Nav(
		webapp.NavItem{Weight: 80, Label: "Locks", Href: "/locks"},
		webapp.NavItem{Weight: 70, Label: "Events", Href: "/events", Perm: PermAudit},
		webapp.NavItem{
			Weight: 60, Label: "Configuration", Href: "/config/machines", Perm: PermConfig,
			Children: []webapp.NavItem{
				{Label: "Machines", Href: "/config/machines", Perm: PermConfig},
				{Label: "Scopes", Href: "/config/scopes", Perm: PermConfig},
				{Label: "Work classes", Href: "/config/classes", Perm: PermConfig},
			},
		},
	)
}

// uiTime formats an instant the way a lock board wants to read it. The
// zero time means "no expiry", which is a human lock living until
// released, and is rendered as a word rather than a date so the column
// never shows a year zero.
func uiTime(t time.Time) string {
	if t.IsZero() {
		return "until released"
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

// splitLines splits a textarea into trimmed, non-empty lines, which is how
// the multi-value form fields (machine names, labels, selectors) arrive.
func splitLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(strings.Trim(line, "\r"))
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

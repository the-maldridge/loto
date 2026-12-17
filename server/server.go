// Package server is loto's service surface: a webapp application
// with the lock engine mounted behind JSON endpoints, authentication
// installed after construction, and permissions that gate every route
// at registration rather than inside handlers.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/the-maldridge/authware/backend/apitoken"
	"github.com/the-maldridge/authware/backend/ldap"
	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/adminui"
	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/db"

	// The Bulma theme is imported for its registration only. Without this
	// line WithTheme("bulma") and LOTO_THEME=bulma are a startup error listing
	// the themes that do exist; the import is the whole of installing it.
	_ "github.com/the-maldridge/webapp-bulma"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
)

// The permission groups loto issues. They are named exactly as the
// groups are spelled, because a group called "lock-operator" that
// nobody can also write as LOTO:LOCK is a group that grants nothing.
//
// LOTO:ADMIN implies every other LOTO grant; LOTO:CONFIG exists as a
// separate grant so automation can be given configuration-only access
// without the ability to lock anything.
var (
	PermLock       = auth.P("LOTO", "LOCK")
	PermReleaseAny = auth.P("LOTO", "RELEASE-ANY")
	PermForce      = auth.P("LOTO", "FORCE")
	PermAdmin      = auth.P("LOTO", "ADMIN")
	PermConfig     = auth.P("LOTO", "CONFIG")
	PermAudit      = auth.P("LOTO", "AUDIT")
)

// permissionsInfo declares loto's grants to the framework, which is what
// makes the access control screen offer them.
var permissionsInfo = webapp.ModuleInfo{
	Name: "loto",
	Permissions: []auth.Perm{
		PermLock, PermReleaseAny, PermForce, PermAdmin, PermConfig, PermAudit,
	},
	Factory: func(*webapp.Scope) (any, error) { return struct{}{}, nil },
}

// EnvBootstrapIdentity and EnvBootstrapPassword name the account the
// first boot makes sure exists. Setting one without the other is
// reported at startup rather than producing an application with no
// way in.
const (
	EnvBootstrapIdentity = "LOTO_BOOTSTRAP_IDENTITY"
	EnvBootstrapPassword = "LOTO_BOOTSTRAP_PASSWORD"
)

// EnvLDAPURL, when set, adds an LDAP directory to the password
// backends, behind the local accounts. The backend reads it and its
// other AUTHWARE_LDAP_* settings itself.
const EnvLDAPURL = "AUTHWARE_LDAP_URL"

// New builds the application: the LOTO environment prefix, the loto
// schema migrated at construction, authentication installed, and the
// API registered. The engine runs over the application's own
// database handle; there is no second source of truth. It is returned
// so the caller can run the reaper; the API already has its own.
func New(opts ...webapp.Option) (*webapp.App, *core.Engine, error) {
	defaults := []webapp.Option{
		webapp.WithEnvPrefix("LOTO"),
		webapp.WithSiteTitle("loto"),
		webapp.WithTheme("bulma"),
		webapp.WithTemplates("loto", templateFS),
		webapp.WithDBOptions(db.WithAutoMigrate(loto.Models...)),
		webapp.WithModule(permissionsInfo, adminui.Info),
	}
	a, err := webapp.New(append(defaults, opts...)...)
	if err != nil {
		return nil, nil, err
	}

	if err := installAuth(a); err != nil {
		a.Close()
		return nil, nil, fmt.Errorf("authentication: %w", err)
	}
	if err := bootstrap(a); err != nil {
		a.Close()
		return nil, nil, err
	}

	e := core.New(a.DB.Raw())
	if err := e.NormalizeTimes(context.Background()); err != nil {
		a.Close()
		return nil, nil, fmt.Errorf("normalizing lock times: %w", err)
	}
	Register(a, e)
	registerUI(a, e)
	return a, e, nil
}

// installAuth installs authentication in the order the framework
// imposes: a service needs the database handle, which exists only
// after New returned, and the accounts table has to be part of the
// schema before the first request, which is what registering the
// service as a component does.
//
// A token mechanism is installed when a token file is configured, so
// automation can hold a bearer token and be a machine holder. Without
// one, bearer tokens are only those issued from the database.
func installAuth(a *webapp.App) error {
	opts, err := authOptions()
	if err != nil {
		return err
	}
	svc, err := auth.New(a.DB, opts...)
	if err != nil {
		return err
	}
	if err := a.RegisterComponent(svc); err != nil {
		return fmt.Errorf("authentication schema: %w", err)
	}
	return a.InstallAuth(svc)
}

// authOptions reads from the environment which ways in this server has.
func authOptions() ([]auth.Option, error) {
	opts := []auth.Option{
		auth.WithLogger(slog.Default()),
	}
	if path := strings.TrimSpace(os.Getenv("LOTO_APITOKEN_FILE")); path != "" {
		lookup, err := tokenFileLookup(path)
		if err != nil {
			return nil, fmt.Errorf("api token file %s: %w", path, err)
		}
		opts = append(opts, auth.WithTokenMechanism(apitoken.NewWithLookup(lookup)))
	}

	if os.Getenv(EnvLDAPURL) != "" {
		directory, err := ldap.New()
		if err != nil {
			return nil, fmt.Errorf("ldap: %w", err)
		}
		opts = append(opts, auth.WithMechanism(directory))
	}

	if domains := parseCertDomains(os.Getenv(EnvCertDomains)); len(domains) > 0 {
		suffix := strings.ToLower(strings.TrimSpace(os.Getenv(EnvCertHostSuffix)))
		opts = append(opts, auth.WithCertMechanism(hostCert{domains: domains, suffix: suffix}))
	}

	return opts, nil
}

// bootstrap makes sure the operator can get in. The bootstrap account
// receives LOTO:ADMIN, which implies every other LOTO grant, and
// CORE:ADMIN, which opens the access control screen.
func bootstrap(a *webapp.App) error {
	identity := strings.TrimSpace(os.Getenv(EnvBootstrapIdentity))
	password := os.Getenv(EnvBootstrapPassword)

	switch {
	case identity == "" && password == "":
		return nil
	case identity == "":
		return fmt.Errorf("%s is set without %s", EnvBootstrapPassword, EnvBootstrapIdentity)
	case password == "":
		return fmt.Errorf("%s is set without %s", EnvBootstrapIdentity, EnvBootstrapPassword)
	}

	svc := a.AuthService()
	if svc == nil {
		return errors.New("a bootstrap account needs authentication, which is not installed")
	}

	ctx := context.Background()
	if _, err := svc.Account(ctx, identity); err != nil {
		if _, err := svc.CreateAccount(ctx, identity, password); err != nil {
			return fmt.Errorf("bootstrap account %s: %w", identity, err)
		}
		slog.Info("bootstrap account created", "identity", identity)
	}
	for _, p := range []auth.Perm{PermAdmin, auth.CoreAdmin()} {
		if err := svc.Grant(ctx, identity, p.String()); err != nil {
			return fmt.Errorf("grant %s to %s: %w", p, identity, err)
		}
	}
	return nil
}

// Register mounts the API onto the application. Every route is guarded
// at registration: a handler that forgot to check is indistinguishable
// from one that never needed to.
func Register(a *webapp.App, e *core.Engine) {
	a.Route("/api/v1", func(r webapp.Router) {
		r.Post("/locks", r.Guard(PermLock, acquire(a, e)))
		r.Get("/locks", r.Guard(PermLock, listLocks(a, e)))
		r.Post("/locks/{id}/renew", r.Guard(PermLock, renew(a, e)))
		r.Delete("/locks/{id}", r.Guard(PermLock, release(a, e)))
		r.Get("/events", r.Guard(PermAudit, events(a, e)))

		r.Post("/machines", r.Guard(PermConfig, putMachine(a)))
		r.Delete("/machines/{name}", r.Guard(PermConfig, deleteMachine(a)))
		r.Post("/scopes", r.Guard(PermConfig, putScope(a)))
		r.Delete("/scopes/{name}", r.Guard(PermConfig, deleteScope(a)))
		r.Post("/classes", r.Guard(PermConfig, putClass(a)))
		r.Delete("/classes/{name}", r.Guard(PermConfig, deleteClass(a)))
		r.Post("/config/impact", r.Guard(PermConfig, impact(a)))
	})
}

// holderOf returns the request's identity and what kind of holder it
// is. A bearer token or a client certificate is what a program carries,
// so it makes a machine; a session or a password makes a human. The
// decision rests on how this request authenticated, never on the
// mechanism's name: the built-in database backend serves both passwords
// and tokens under one.
func holderOf(a *webapp.App, r *http.Request) (string, loto.HolderKind, error) {
	identity, err := auth.MustIdentity(r)
	if err != nil {
		return "", "", err
	}
	if svc := a.AuthService(); svc != nil {
		switch svc.Info(r).Via {
		case auth.ViaToken, auth.ViaCert:
			return identity, loto.HolderMachine, nil
		}
	}
	return identity, loto.HolderHuman, nil
}

// hasPerm applies the route guard's rule inside a handler: the groups
// the credential presents, the memberships the database records, and
// whatever either implies, whichever backend signed the caller in.
func hasPerm(a *webapp.App, r *http.Request, p auth.Perm) bool {
	svc := a.AuthService()
	return svc != nil && svc.PermitsRequest(r, p)
}

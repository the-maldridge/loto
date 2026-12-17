package server

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/loto"
)

// Signing in through the login form must make a human: the password
// backend and the token backend share a name, so the name cannot be
// what tells them apart. The test client's SignIn shortcut skips the
// form, so this goes the long way.
func TestUIPasswordLoginIsHuman(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", nil)

	a.Get("/login")
	a.PostFormValues("/login", url.Values{
		auth.UsernameField: {"op"}, auth.PasswordField: {uiTestPassword},
	})
	a.Get("/locks")
	resp := a.PostFormValues("/acquire", url.Values{
		"machines": {"pump-1"}, "mode": {"write"}, "reason": {"bearing swap"},
	})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/locks" {
		t.Fatalf("acquire: got %d to %q, want 303 to /locks", resp.StatusCode, resp.Header.Get("Location"))
	}
	var l loto.Lock
	if err := a.DB.Raw().First(&l).Error; err != nil {
		t.Fatal(err)
	}
	if l.HolderKind != loto.HolderHuman || l.ExpiresAt != nil {
		t.Errorf("got %s lock expiring %v, want a human lock that does not expire", l.HolderKind, l.ExpiresAt)
	}
}

// Credentials a program carries make a machine, whose locks expire.
func TestTokenHolderIsMachine(t *testing.T) {
	a := newUIApp(t)
	a.Account("bot", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", nil)
	token, err := a.AuthService().NewToken(t.Context(), "bot", "test", 0)
	if err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, "/api/v1/locks",
		strings.NewReader(`{"machines":["pump-1"],"mode":"write","reason":"x","ttl_seconds":60}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token.Token)
	assertHolderKind(t, a.Do(req), loto.HolderMachine)
}

// hostCert names the certificate's subject as the identity.
type hostCert struct{}

func (hostCert) Name() string { return "hostcert" }

func (hostCert) AuthCert(r *http.Request) (auth.User, error) {
	return auth.User{
		Identity: auth.VerifiedChains(r)[0][0].Subject.CommonName,
		Groups:   map[string]struct{}{"LOTO:LOCK": {}},
	}, nil
}

func TestCertHolderIsMachine(t *testing.T) {
	a := newUIApp(t, auth.WithCertMechanism(hostCert{}))
	seedUIMachine(t, a, "pump-1", nil)

	req, err := http.NewRequest(http.MethodPost, "/api/v1/locks",
		strings.NewReader(`{"machines":["pump-1"],"mode":"write","reason":"x","ttl_seconds":60}`))
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: "pump-1"}}
	req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}
	assertHolderKind(t, a.Do(req), loto.HolderMachine)
}

func assertHolderKind(t *testing.T, resp *http.Response, want loto.HolderKind) {
	t.Helper()
	var got struct {
		Locks []struct {
			HolderKind loto.HolderKind `json:"holder_kind"`
		} `json:"locks"`
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("acquire: got %d, want 201", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Locks) != 1 || got.Locks[0].HolderKind != want {
		t.Fatalf("got %+v, want one %s lock", got.Locks, want)
	}
}

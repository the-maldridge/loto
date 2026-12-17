package server

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/the-maldridge/authware/backend/apitoken"

	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/loto"
)

// The handlers' own permission checks must see what the route guards
// see: groups the credential presents, not only those the database
// records, and what either implies.
func TestHandlerPermsHonorCredentialGroups(t *testing.T) {
	line := func(token, identity, groups string) string {
		return fmt.Sprintf("%x %s %s\n", sha256.Sum256([]byte(token)), identity, groups)
	}
	path := filepath.Join(t.TempDir(), "tokens")
	file := line("holder-tok", "holder", "LOTO:LOCK") +
		line("direct-tok", "direct", "LOTO:LOCK,LOTO:RELEASE-ANY") +
		line("implied-tok", "implied", "LOTO:LOCK,BREAKERS")
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup, err := tokenFileLookup(path)
	if err != nil {
		t.Fatal(err)
	}
	mechanism := auth.WithTokenMechanism(apitoken.NewWithLookup(lookup))

	// lockedApp has one lock, held by someone other than the caller.
	lockedApp := func(t *testing.T) (*webapptest.App, string) {
		t.Helper()
		a := newUIApp(t, mechanism)
		if err := a.AuthService().GrantGroupPermission(t.Context(), "BREAKERS", PermReleaseAny.String()); err != nil {
			t.Fatal(err)
		}
		seedUIMachine(t, a, "pump-1", nil)
		resp := a.Do(bearer(t, http.MethodPost, "/api/v1/locks", "holder-tok",
			`{"machines":["pump-1"],"mode":"write","reason":"x","ttl_seconds":600}`))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("seeding lock: got %d", resp.StatusCode)
		}
		var l loto.Lock
		if err := a.DB.Raw().First(&l).Error; err != nil {
			t.Fatal(err)
		}
		return a, fmt.Sprint(l.ID)
	}

	for name, token := range map[string]string{
		"token file grant":         "direct-tok",
		"token file group implies": "implied-tok",
	} {
		t.Run(name, func(t *testing.T) {
			a, id := lockedApp(t)
			resp := a.Do(bearer(t, http.MethodDelete, "/api/v1/locks/"+id+"?any=true", token, ""))
			if resp.StatusCode != http.StatusNoContent {
				t.Errorf("got %d, want 204", resp.StatusCode)
			}
		})
	}

	// A session carrying groups the database has never heard of is
	// what a directory login produces.
	for name, groups := range map[string][]string{
		"directory grant":         {"LOTO:LOCK", "LOTO:RELEASE-ANY"},
		"directory group implies": {"LOTO:LOCK", "BREAKERS"},
		"directory admin":         {"LOTO:ADMIN"},
	} {
		t.Run(name, func(t *testing.T) {
			a, id := lockedApp(t)
			a.SignIn("dir-user", groups...)
			a.Get("/locks")
			resp := a.PostFormValues("/locks/"+id+"/release", url.Values{"any": {"true"}})
			if resp.StatusCode != http.StatusSeeOther {
				t.Fatalf("release: got %d, want 303", resp.StatusCode)
			}
			var n int64
			if err := a.DB.Raw().Model(&loto.Lock{}).Count(&n).Error; err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Error("the lock is still held")
			}
		})
	}

	t.Run("no grant", func(t *testing.T) {
		a, id := lockedApp(t)
		resp := a.Do(bearer(t, http.MethodDelete, "/api/v1/locks/"+id+"?any=true", "holder-tok", ""))
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("got %d, want 403", resp.StatusCode)
		}
	})
}

func bearer(t *testing.T, method, path, token, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

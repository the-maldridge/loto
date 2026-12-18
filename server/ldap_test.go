package server

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	ber "github.com/go-asn1-ber/asn1-ber"

	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/loto"
)

// fakeLDAP serves just enough of the protocol for the backend: simple
// binds, and the group search for one user. It returns its URL.
func fakeLDAP(t *testing.T, dn, password string, memberOf ...string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	// LDAP application tags and result codes (RFC 4511).
	const (
		bindRequest, bindResponse          = 0, 1
		searchRequest                      = 3
		searchEntry, searchDone            = 4, 5
		success, invalidCredentials uint64 = 0, 49
	)
	octets := func(p *ber.Packet, s string) {
		p.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, s, ""))
	}
	sequence := func() *ber.Packet {
		return ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
	}
	reply := func(c net.Conn, id any, op *ber.Packet) {
		msg := sequence()
		msg.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, ""))
		msg.AppendChild(op)
		c.Write(msg.Bytes())
	}
	result := func(tag ber.Tag, code uint64) *ber.Packet {
		p := ber.Encode(ber.ClassApplication, ber.TypeConstructed, tag, nil, "")
		p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, code, ""))
		octets(p, "")
		octets(p, "")
		return p
	}

	serve := func(c net.Conn) {
		defer c.Close()
		for {
			msg, err := ber.ReadPacket(c)
			if err != nil || len(msg.Children) < 2 {
				return
			}
			id, op := msg.Children[0].Value, msg.Children[1]
			switch op.Tag {
			case bindRequest:
				code := invalidCredentials
				if op.Children[1].Value == dn && op.Children[2].Data.String() == password {
					code = success
				}
				reply(c, id, result(bindResponse, code))
			case searchRequest:
				entry := ber.Encode(ber.ClassApplication, ber.TypeConstructed, searchEntry, nil, "")
				octets(entry, dn)
				attr := sequence()
				octets(attr, "memberOf")
				values := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "")
				for _, g := range memberOf {
					octets(values, g)
				}
				attr.AppendChild(values)
				attrs := sequence()
				attrs.AppendChild(attr)
				entry.AppendChild(attrs)
				reply(c, id, entry)
				reply(c, id, result(searchDone, success))
			default:
				return
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return "ldap://" + l.Addr().String()
}

// ldapApp is an application with the backends the server would have in
// this environment.
func ldapApp(t *testing.T) *webapptest.App {
	t.Helper()
	opts, err := authOptions()
	if err != nil {
		t.Fatal(err)
	}
	return newUIApp(t, opts...)
}

func login(a *webapptest.App, user, password string) *http.Response {
	a.Get("/login")
	return a.PostFormValues("/login", url.Values{
		auth.UsernameField: {user}, auth.PasswordField: {password},
	})
}

// A directory user signs in as a human, holding what their directory
// groups have been granted, and local accounts keep working.
func TestLDAPLogin(t *testing.T) {
	t.Setenv("AUTHWARE_LDAP_URL", fakeLDAP(t,
		"uid=alice,ou=people,dc=example,dc=com", "s3cret",
		"cn=operators,ou=groups,dc=example,dc=com"))
	t.Setenv("AUTHWARE_LDAP_BASEDN", "dc=example,dc=com")
	t.Setenv("AUTHWARE_LDAP_GROUPATTR", "memberOf")
	t.Setenv("AUTHWARE_LDAP_BIND_TEMPLATE", "uid=%s,ou=people,dc=example,dc=com")

	a := ldapApp(t)
	if err := a.AuthService().GrantGroupPermission(t.Context(), "operators", PermLock.String()); err != nil {
		t.Fatal(err)
	}
	a.Account("breakglass", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", nil)

	if resp := login(a, "alice", "wrong"); resp.StatusCode == http.StatusSeeOther {
		t.Fatal("a wrong directory password signed in")
	}
	if resp := login(a, "alice", "s3cret"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("directory login: got %d, want 303", resp.StatusCode)
	}
	a.Get("/locks")
	resp := a.PostFormValues("/acquire", url.Values{
		"machines": {"pump-1"}, "mode": {"write"}, "reason": {"bearing swap"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("acquire: got %d, want 303", resp.StatusCode)
	}
	var l loto.Lock
	if err := a.DB.Raw().First(&l).Error; err != nil {
		t.Fatal(err)
	}
	if l.Holder != "alice" || l.HolderKind != loto.HolderHuman {
		t.Errorf("got %s lock held by %q, want a human lock held by alice", l.HolderKind, l.Holder)
	}

	a.SignOut()
	if resp := login(a, "breakglass", uiTestPassword); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("local login beside the directory: got %d, want 303", resp.StatusCode)
	}
}

// Half a configuration is an error at startup, not a directory that
// silently never answers.
func TestLDAPIncompleteConfiguration(t *testing.T) {
	t.Setenv("AUTHWARE_LDAP_URL", "ldap://127.0.0.1:1")
	t.Setenv("AUTHWARE_LDAP_BASEDN", "")
	t.Setenv("AUTHWARE_LDAP_BIND_TEMPLATE", "")
	if _, err := authOptions(); err == nil {
		t.Fatal("accepted a URL with no base DN")
	}
}

// The CLI signs a person in with HTTP Basic on every request, so a
// directory password has to work there too, and make a human holder.
func TestLDAPBasicAPI(t *testing.T) {
	t.Setenv("AUTHWARE_LDAP_URL", fakeLDAP(t,
		"uid=alice,ou=people,dc=example,dc=com", "s3cret",
		"cn=operators,ou=groups,dc=example,dc=com"))
	t.Setenv("AUTHWARE_LDAP_BASEDN", "dc=example,dc=com")
	t.Setenv("AUTHWARE_LDAP_GROUPATTR", "memberOf")
	t.Setenv("AUTHWARE_LDAP_BIND_TEMPLATE", "uid=%s,ou=people,dc=example,dc=com")

	a := ldapApp(t)
	if err := a.AuthService().GrantGroupPermission(t.Context(), "operators", PermLock.String()); err != nil {
		t.Fatal(err)
	}
	seedUIMachine(t, a, "pump-1", nil)

	acquire := func(password string) int {
		req, err := http.NewRequest(http.MethodPost, "/api/v1/locks",
			strings.NewReader(`{"machines":["pump-1"],"mode":"write","reason":"bearing swap"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth("alice", password)
		return a.Do(req).StatusCode
	}
	if got := acquire("wrong"); got != http.StatusUnauthorized {
		t.Fatalf("wrong directory password: got %d, want 401", got)
	}
	if got := acquire("s3cret"); got != http.StatusOK && got != http.StatusCreated {
		t.Fatalf("directory password over Basic: got %d", got)
	}
	var l loto.Lock
	if err := a.DB.Raw().First(&l).Error; err != nil {
		t.Fatal(err)
	}
	if l.Holder != "alice" || l.HolderKind != loto.HolderHuman {
		t.Errorf("got %s lock held by %q, want a human lock held by alice", l.HolderKind, l.Holder)
	}
}

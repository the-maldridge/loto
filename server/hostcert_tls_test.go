package server_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/db"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
	"github.com/the-maldridge/loto/client"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/server"
)

// authority is a throwaway certificate authority writing into dir.
type authority struct {
	t    *testing.T
	dir  string
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	file string
	next int64
}

func newAuthority(t *testing.T) *authority {
	a := &authority{t: t, dir: t.TempDir(), next: 1}
	a.cert, a.key, a.file, _ = a.issue(&x509.Certificate{
		Subject: pkix.Name{CommonName: "test ca"}, IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true,
	})
	return a
}

func (a *authority) issue(tpl *x509.Certificate) (*x509.Certificate, *ecdsa.PrivateKey, string, string) {
	a.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	tpl.SerialNumber = big.NewInt(a.next)
	a.next++
	tpl.NotBefore, tpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	parent, signer := a.cert, a.key
	if parent == nil {
		parent, signer = tpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, parent, &key.PublicKey, signer)
	if err != nil {
		a.t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		a.t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		a.t.Fatal(err)
	}
	certFile := filepath.Join(a.dir, tpl.SerialNumber.String()+".crt")
	keyFile := filepath.Join(a.dir, tpl.SerialNumber.String()+".key")
	for file, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: der},
		keyFile:  {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			a.t.Fatal(err)
		}
	}
	return cert, key, certFile, keyFile
}

// client is what the CLI would use with a certificate for dnsName.
func (a *authority) client(base, serverCA, dnsName string) *client.Client {
	a.t.Helper()
	_, _, cert, key := a.issue(&x509.Certificate{
		DNSNames: []string{dnsName}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	h, err := client.TLSClient(cert, key, serverCA)
	if err != nil {
		a.t.Fatal(err)
	}
	return &client.Client{BaseURL: base, HTTP: h}
}

func TestHostCertificateLocksOnlyItself(t *testing.T) {
	ca := newAuthority(t)
	_, _, serverCert, serverKey := ca.issue(&x509.Certificate{
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	t.Setenv(server.EnvCertDomains, "example.com")
	t.Setenv(server.EnvCertHostSuffix, "-MGMT")
	app, engine, err := server.New(
		webapp.WithTLS(serverCert, serverKey),
		webapp.WithTLSClientCAs(ca.file),
		webapp.WithTLSClientAuth(webapp.TLSClientAuthVerifyIfGiven),
		webapp.WithDBOptions(db.WithPath(filepath.Join(t.TempDir(), "loto.db"))),
	)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- app.ServeListener(ln) }()
	t.Cleanup(func() {
		app.Shutdown(t.Context())
		app.Close()
		<-done
	})
	base := "https://" + ln.Addr().String()
	ctx := t.Context()

	for _, name := range []string{"web1", "web2"} {
		if err := app.DB.Raw().Create(&loto.Machine{Name: name, Labels: loto.Labels{}}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// A person who shares the host's short name holds a lock.
	person, err := engine.Acquire(ctx, core.AcquireRequest{
		Machines: []string{"web2"}, Mode: loto.ModeWrite, Reason: "x",
		Holder: "web1", HolderKind: loto.HolderHuman,
	})
	if err != nil {
		t.Fatal(err)
	}

	host := ca.client(base, ca.file, "web1-mgmt.example.com")
	params := func(machines ...string) api.AcquireParams {
		return api.AcquireParams{Machines: machines, Mode: loto.ModeRead, Reason: "reboot", TTLSeconds: 60}
	}

	for _, machines := range [][]string{{"web2"}, {"web1", "web2"}} {
		_, err := host.Acquire(ctx, params(machines...))
		var refused *client.Refusals
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), "may only lock itself") {
			t.Errorf("locking %v: got %v, want a self-only refusal", machines, err)
		}
	}

	got, err := host.Acquire(ctx, params("web1"))
	if err != nil {
		t.Fatal(err)
	}
	lock := got.Locks[0]
	if lock.Holder != "host:web1" || lock.HolderKind != loto.HolderMachine || lock.Machine != "web1" {
		t.Errorf("unexpected lock: %+v", lock)
	}
	if _, err := host.Renew(ctx, lock.ID, time.Minute); err != nil {
		t.Errorf("renewing its own lock: %v", err)
	}

	// Not the person's lock, not even when granted the break-glass
	// permission.
	if err := app.AuthService().Grant(ctx, "host:web1", server.PermReleaseAny.String()); err != nil {
		t.Fatal(err)
	}
	for _, any := range []bool{false, true} {
		if err := host.Release(ctx, person.Locks[0].ID, any); err == nil {
			t.Errorf("released another holder's lock with any=%v", any)
		}
	}
	if err := host.Release(ctx, lock.ID, false); err != nil {
		t.Errorf("releasing its own lock: %v", err)
	}

	// The browser's acquire form sends no TTL, so it takes no lock for
	// any machine holder; a host must not get one that way either.
	resp, err := host.HTTP.PostForm(base+"/acquire", url.Values{
		"machines": {"web2"}, "mode": {"read"}, "reason": {"x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	var locks int64
	app.DB.Raw().Model(&loto.Lock{}).Count(&locks)
	if locks != 1 {
		t.Errorf("%d locks remain, want only the person's", locks)
	}

	stranger := ca.client(base, ca.file, "web1-mgmt.other.org")
	if _, err := stranger.ListLocks(ctx, ""); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a certificate outside the domains: got %v, want 401", err)
	}
	forged := newAuthority(t).client(base, ca.file, "web1-mgmt.example.com")
	if _, err := forged.ListLocks(ctx, ""); err == nil {
		t.Error("a certificate from an unknown authority was accepted")
	}
}

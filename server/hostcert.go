package server

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
)

// EnvCertDomains lists, comma separated, the domains that host
// certificates are issued under. Unset, certificate authentication is
// off. The listener is configured separately, by the framework's
// LOTO_TLS_* variables.
const EnvCertDomains = "LOTO_CERT_DOMAINS"

// EnvCertHostSuffix is what a certificate's name carries between the
// host's short name and the domain, for sites that name a host's
// certificate something like <host>-mgmt. Unset, there is none.
const EnvCertHostSuffix = "LOTO_CERT_HOST_SUFFIX"

const (
	// hostCertName names the mechanism.
	hostCertName = "hostcert"
	// hostPrefix keeps a host's identity apart from a person's: grants
	// and lock ownership are keyed by identity alone, so a host named
	// like a user must not become that user.
	hostPrefix = "host:"
)

// hostCert authenticates a machine by its certificate, whose DNS name
// is <host><suffix>.<domain>. Short names are unique across the
// domains, so the host is known by <host> alone.
type hostCert struct {
	domains []string
	suffix  string // lower case; may be empty
}

// parseCertDomains reads the value of EnvCertDomains.
func parseCertDomains(s string) []string {
	var out []string
	for _, d := range strings.Split(s, ",") {
		if d = strings.ToLower(strings.Trim(strings.TrimSpace(d), ".")); d != "" {
			out = append(out, d)
		}
	}
	return out
}

func (h hostCert) Name() string { return hostCertName }

// AuthCert names the host a verified certificate belongs to and lets
// it take locks.
func (h hostCert) AuthCert(r *http.Request) (auth.User, error) {
	chains := auth.VerifiedChains(r)
	if len(chains) == 0 || len(chains[0]) == 0 {
		return auth.User{}, errors.New("no verified certificate")
	}
	host, err := h.host(chains[0][0].DNSNames)
	if err != nil {
		return auth.User{}, err
	}
	return auth.User{
		Identity: hostPrefix + host,
		Groups:   map[string]struct{}{PermLock.String(): {}},
	}, nil
}

// host reduces a certificate's DNS names to the one host they name.
// Names that do not fit the convention are ignored.
func (h hostCert) host(dnsNames []string) (string, error) {
	var hosts []string
	for _, name := range dnsNames {
		name = strings.ToLower(strings.TrimSuffix(name, "."))
		for _, domain := range h.domains {
			host, ok := strings.CutSuffix(name, h.suffix+"."+domain)
			if !ok || host == "" || strings.ContainsAny(host, ".*") {
				continue
			}
			if !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
		}
	}
	switch len(hosts) {
	case 1:
		return hosts[0], nil
	case 0:
		return "", fmt.Errorf("no DNS name in %q is <host>%s.<domain>", dnsNames, h.suffix)
	default:
		return "", fmt.Errorf("certificate names more than one host: %q", hosts)
	}
}

// certHost returns the machine a request's certificate names, and
// false when the request did not authenticate by certificate.
func certHost(a *webapp.App, r *http.Request) (string, bool) {
	svc := a.AuthService()
	if svc == nil {
		return "", false
	}
	info := svc.Info(r)
	if info.Via != auth.ViaCert {
		return "", false
	}
	return strings.TrimPrefix(info.User.Identity, hostPrefix), true
}

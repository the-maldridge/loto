package server

import "testing"

func TestHostFromDNSNames(t *testing.T) {
	domains := parseCertDomains(" Example.com, .dal.example.net. ,")
	h := hostCert{domains: domains, suffix: "-mgmt"}
	for _, tc := range []struct {
		names []string
		want  string // empty means refused
	}{
		{[]string{"web1-mgmt.example.com"}, "web1"},
		{[]string{"WEB1-mgmt.Example.COM."}, "web1"},
		{[]string{"web1-mgmt.dal.example.net"}, "web1"},
		{[]string{"db-mgmt-mgmt.example.com"}, "db-mgmt"},
		{[]string{"web1.example.com", "web1-mgmt.example.com"}, "web1"},
		{[]string{"web1-mgmt.example.com", "web1-mgmt.dal.example.net"}, "web1"},
		{[]string{"web1.example.com"}, ""},
		{[]string{"web1-mgmt.other.org"}, ""},
		{[]string{"web1-mgmt.evilexample.com"}, ""},
		{[]string{"web1-mgmt.example.com.other.org"}, ""},
		{[]string{"a.web1-mgmt.example.com"}, ""},
		{[]string{"*-mgmt.example.com"}, ""},
		{[]string{"-mgmt.example.com"}, ""},
		{[]string{"web1-mgmt.example.com", "web2-mgmt.example.com"}, ""},
		{nil, ""},
	} {
		got, err := h.host(tc.names)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("host(%q) = %q, %v; want %q", tc.names, got, err, tc.want)
		}
	}
}

// Without a suffix the certificate's first label is the host.
func TestHostFromDNSNamesWithoutSuffix(t *testing.T) {
	h := hostCert{domains: []string{"example.com"}}
	for name, want := range map[string]string{
		"web1.example.com":      "web1",
		"web1-mgmt.example.com": "web1-mgmt",
		"a.web1.example.com":    "",
		"example.com":           "",
	} {
		got, err := h.host([]string{name})
		if got != want || (err == nil) != (want != "") {
			t.Errorf("host(%q) = %q, %v; want %q", name, got, err, want)
		}
	}
}

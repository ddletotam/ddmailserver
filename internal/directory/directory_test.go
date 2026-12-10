package directory

import (
	"strings"
	"testing"
)

func TestGUIDRoundTrip(t *testing.T) {
	// objectGUID as AD stores it, and as AD tools show it.
	raw := []byte{0x41, 0x2a, 0x8f, 0xee, 0x51, 0xa0, 0x47, 0x4a, 0xb5, 0x61, 0x46, 0x9e, 0x41, 0x88, 0x13, 0x18}
	const shown = "ee8f2a41-a051-4a47-b561-469e41881318"
	if got := guidString(raw); got != shown {
		t.Fatalf("guidString = %s, want %s", got, shown)
	}
	back, err := guidBytes(shown)
	if err != nil || string(back) != string(raw) {
		t.Fatalf("guidBytes = %x %v, want %x", back, err, raw)
	}
	f, err := presets[KindAD].guidFilter(shown)
	if err != nil || f != `(objectGUID=\41\2a\8f\ee\51\a0\47\4a\b5\61\46\9e\41\88\13\18)` {
		t.Fatalf("guid filter = %s %v", f, err)
	}
	if guidString(raw[:15]) != "" {
		t.Error("short GUID accepted")
	}
	if _, err := guidBytes("not-a-guid"); err == nil {
		t.Error("bad GUID accepted")
	}
	// entryUUID cannot break out of the filter.
	if f, _ := presets[KindLDAP].guidFilter("x)(uid=*"); !strings.Contains(f, `\29\28`) {
		t.Errorf("entryUUID not escaped: %s", f)
	}
}

func TestValidate(t *testing.T) {
	ok := Config{Kind: KindAD, URLs: []string{"ldaps://dc1.example.com"}, BindDN: "CN=svc", BindPassword: "p",
		BaseDN: "DC=example,DC=com", UserFilter: DefaultFilter(KindAD)}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	cases := map[string]func(c *Config){
		"kind":            func(c *Config) { c.Kind = "nis" },
		"no urls":         func(c *Config) { c.URLs = nil },
		"plain ldap":      func(c *Config) { c.URLs = []string{"ldap://dc1.example.com"} },
		"scheme":          func(c *Config) { c.URLs = []string{"https://dc1.example.com"} },
		"no host":         func(c *Config) { c.URLs = []string{"ldaps://"} },
		"no bind dn":      func(c *Config) { c.BindDN = " " },
		"no password":     func(c *Config) { c.BindPassword = "" },
		"no base":         func(c *Config) { c.BaseDN = "" },
		"bare filter":     func(c *Config) { c.UserFilter = "mail=*" },
		"broken filter":   func(c *Config) { c.UserFilter = "(&(mail=*)" },
		"bad ca":          func(c *Config) { c.CAPEM = "not a pem" },
		"lockout too big": func(c *Config) { c.LockoutThreshold = 5000 },
	}
	for name, mutate := range cases {
		c := ok
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := ok
	c.URLs, c.StartTLS = []string{"ldap://dc1.example.com"}, true
	if err := c.Validate(); err != nil {
		t.Errorf("ldap:// with StartTLS: %v", err)
	}
}

func TestStrikeLimit(t *testing.T) {
	for threshold, want := range map[int]int{0: 0, 1: 1, 3: 1, 4: 2, 5: 3, 10: 8} {
		if got := strikeLimit(threshold); got != want {
			t.Errorf("strikeLimit(%d) = %d, want %d", threshold, got, want)
		}
	}
}

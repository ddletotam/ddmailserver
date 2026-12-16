// Package directory connects an organization to its Active Directory or
// another LDAP server (docs/corporate-plan.md, stages 1.2–1.4): staff sign in
// with the directory's password, and the staff list follows the directory.
package directory

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
)

// Kinds of directory: the attribute presets.
const (
	KindAD   = "ad"   // Active Directory, Samba AD
	KindLDAP = "ldap" // OpenLDAP, FreeIPA, 389 Directory Server
)

var (
	// ErrBadCredentials: wrong password, or the directory refuses the person
	// (not found, disabled). Callers report it as a wrong password.
	ErrBadCredentials = errors.New("directory: invalid credentials")
	// ErrUnavailable: no directory server answered, TLS failed, or the
	// service account was refused — the password was not checked.
	ErrUnavailable = errors.New("directory: unavailable")
)

// Config is an organization's directory connection.
type Config struct {
	OrgID        int64
	Kind         string
	URLs         []string
	StartTLS     bool   // ldap:// URLs only; ldaps:// is TLS from the start
	CAPEM        string // extra trusted roots; empty — the system's
	BindDN       string // the service account that reads the directory
	BindPassword string
	BaseDN       string
	UserFilter   string // who counts as staff, e.g. members of a group
	// LockoutThreshold is the directory's own lockout policy (AD: "account
	// lockout threshold"); this server stops trying a person's password
	// before reaching it. 0 — the directory does not lock accounts.
	LockoutThreshold int
	LockoutWindow    time.Duration
	SyncInterval     time.Duration
	Enabled          bool
}

// Validate checks a configuration before it is saved or used.
func (c *Config) Validate() error {
	if c.Kind != KindAD && c.Kind != KindLDAP {
		return fmt.Errorf("неизвестный тип каталога %q", c.Kind)
	}
	if len(c.URLs) == 0 {
		return errors.New("укажите адрес сервера каталога")
	}
	for _, raw := range c.URLs {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return fmt.Errorf("адрес %q: нужен вид ldaps://dc1.example.com", raw)
		}
		switch u.Scheme {
		case "ldaps":
		case "ldap":
			// Открытый LDAP без TLS не принимаем: по нему пошли бы пароли
			// сотрудников (docs/corporate-plan.md, 1.2).
			if !c.StartTLS {
				return fmt.Errorf("адрес %q без шифрования: используйте ldaps:// или включите StartTLS", raw)
			}
		default:
			return fmt.Errorf("адрес %q: схема должна быть ldaps:// или ldap://", raw)
		}
	}
	if c.CAPEM != "" {
		if !x509.NewCertPool().AppendCertsFromPEM([]byte(c.CAPEM)) {
			return errors.New("сертификат CA не читается: нужен PEM")
		}
	}
	if strings.TrimSpace(c.BindDN) == "" || c.BindPassword == "" {
		return errors.New("укажите служебную учётку и её пароль")
	}
	if strings.TrimSpace(c.BaseDN) == "" {
		return errors.New("укажите base DN")
	}
	if f := strings.TrimSpace(c.UserFilter); !strings.HasPrefix(f, "(") || !strings.HasSuffix(f, ")") {
		return errors.New("фильтр сотрудников должен быть в скобках, например (objectClass=user)")
	}
	if _, err := ldap.CompileFilter(c.UserFilter); err != nil {
		return fmt.Errorf("фильтр сотрудников: %v", err)
	}
	if c.LockoutThreshold < 0 || c.LockoutThreshold > 1000 {
		return errors.New("порог блокировки — от 0 до 1000")
	}
	return nil
}

// DefaultFilter is the starting staff filter of each kind: an example to
// edit, not a guess about the organization.
func DefaultFilter(kind string) string {
	if kind == KindAD {
		// Члены группы, включая вложенные (LDAP_MATCHING_RULE_IN_CHAIN).
		return "(&(objectCategory=person)(objectClass=user)(mail=*)(memberOf:1.2.840.113556.1.4.1941:=CN=Mail Users,CN=Users,DC=example,DC=com))"
	}
	return "(&(objectClass=inetOrgPerson)(mail=*))"
}

// Entry is one member of staff as the directory sees them.
type Entry struct {
	DN       string
	GUID     string // objectGUID (AD) / entryUUID — never changes
	Mail     string // lower case
	Login    string // userPrincipalName (AD), lower case; "" — none
	Name     string
	Disabled bool

	// The card (docs/corporate-plan.md, stage 2); filled by Search only.
	JobTitle   string
	Department string
	Phone      string
	Mobile     string
	ManagerDN  string
	Photo      []byte `json:"-"`
}

type preset struct {
	attrs []string
	// cardAttrs: only these personal data leave the directory, and only for
	// the staff list — signing in does not need them.
	cardAttrs  []string
	card       func(*ldap.Entry, *Entry)
	guid       func(*ldap.Entry) string
	guidFilter func(guid string) (string, error)
	login      func(*ldap.Entry) string
	disabled   func(*ldap.Entry) bool
}

var presets = map[string]preset{
	KindAD: {
		attrs:     []string{"objectGUID", "mail", "userPrincipalName", "displayName", "cn", "userAccountControl"},
		cardAttrs: []string{"title", "department", "telephoneNumber", "mobile", "manager", "thumbnailPhoto"},
		card: func(e *ldap.Entry, out *Entry) {
			out.Department = cardText(e.GetAttributeValue("department"))
			out.Photo = e.GetRawAttributeValue("thumbnailPhoto")
		},
		guid: func(e *ldap.Entry) string { return guidString(e.GetRawAttributeValue("objectGUID")) },
		guidFilter: func(guid string) (string, error) {
			raw, err := guidBytes(guid)
			if err != nil {
				return "", err
			}
			var b strings.Builder
			for _, c := range raw {
				fmt.Fprintf(&b, "\\%02x", c)
			}
			return "(objectGUID=" + b.String() + ")", nil
		},
		login: func(e *ldap.Entry) string { return e.GetAttributeValue("userPrincipalName") },
		disabled: func(e *ldap.Entry) bool {
			uac, err := strconv.ParseInt(e.GetAttributeValue("userAccountControl"), 10, 64)
			return err == nil && uac&0x2 != 0 // ACCOUNTDISABLE
		},
	},
	KindLDAP: {
		attrs:     []string{"entryUUID", "mail", "cn", "displayName", "nsAccountLock", "pwdAccountLockedTime"},
		cardAttrs: []string{"title", "ou", "departmentNumber", "telephoneNumber", "mobile", "manager", "jpegPhoto"},
		card: func(e *ldap.Entry, out *Entry) {
			if out.Department = cardText(e.GetAttributeValue("ou")); out.Department == "" {
				out.Department = cardText(e.GetAttributeValue("departmentNumber"))
			}
			out.Photo = e.GetRawAttributeValue("jpegPhoto")
		},
		guid: func(e *ldap.Entry) string { return strings.ToLower(e.GetAttributeValue("entryUUID")) },
		guidFilter: func(guid string) (string, error) {
			return "(entryUUID=" + ldap.EscapeFilter(guid) + ")", nil
		},
		login: func(*ldap.Entry) string { return "" },
		disabled: func(e *ldap.Entry) bool {
			return strings.EqualFold(e.GetAttributeValue("nsAccountLock"), "true") ||
				e.GetAttributeValue("pwdAccountLockedTime") != ""
		},
	},
}

func toEntry(p preset, e *ldap.Entry) Entry {
	name := e.GetAttributeValue("displayName")
	if name == "" {
		name = e.GetAttributeValue("cn")
	}
	return Entry{
		DN:       e.DN,
		GUID:     p.guid(e),
		Mail:     strings.ToLower(strings.TrimSpace(e.GetAttributeValue("mail"))),
		Login:    strings.ToLower(strings.TrimSpace(p.login(e))),
		Name:     cardText(name),
		Disabled: p.disabled(e),
	}
}

func toCardEntry(p preset, e *ldap.Entry) Entry {
	out := toEntry(p, e)
	out.JobTitle = cardText(e.GetAttributeValue("title"))
	out.Phone = cardText(e.GetAttributeValue("telephoneNumber"))
	out.Mobile = cardText(e.GetAttributeValue("mobile"))
	out.ManagerDN = e.GetAttributeValue("manager")
	p.card(e, &out)
	return out
}

// cardText makes a directory value one clean line of sane length.
func cardText(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if r := []rune(s); len(r) > 256 {
		s = string(r[:256])
	}
	return s
}

// normDN makes two spellings of one DN equal (case, spaces around commas).
func normDN(dn string) string {
	parsed, err := ldap.ParseDN(dn)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(dn))
	}
	return strings.ToLower(parsed.String())
}

// guidString renders AD's binary objectGUID the way AD tools show it
// (the first three groups are little-endian).
func guidString(b []byte) string {
	if len(b) != 16 {
		return ""
	}
	return fmt.Sprintf("%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%s",
		b[3], b[2], b[1], b[0], b[5], b[4], b[7], b[6], b[8], b[9], hex.EncodeToString(b[10:]))
}

func guidBytes(s string) ([]byte, error) {
	h, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(h) != 16 {
		return nil, fmt.Errorf("bad GUID %q", s)
	}
	return []byte{h[3], h[2], h[1], h[0], h[5], h[4], h[7], h[6], h[8], h[9],
		h[10], h[11], h[12], h[13], h[14], h[15]}, nil
}

const dialTimeout = 5 * time.Second

// dial connects to the first server that answers, over TLS, and binds the
// service account. Any failure is ErrUnavailable.
func dial(ctx context.Context, c *Config) (*ldap.Conn, error) {
	tlsConf := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM([]byte(c.CAPEM))
		tlsConf.RootCAs = pool
	}
	var errs []string
	for _, raw := range c.URLs {
		if ctx.Err() != nil {
			break
		}
		u, err := url.Parse(raw)
		if err != nil {
			errs = append(errs, raw+": "+err.Error())
			continue
		}
		conf := tlsConf.Clone()
		conf.ServerName = u.Hostname()
		conn, err := ldap.DialURL(raw,
			ldap.DialWithDialer(&net.Dialer{Timeout: dialTimeout}),
			ldap.DialWithTLSConfig(conf))
		if err != nil {
			errs = append(errs, raw+": "+err.Error())
			continue
		}
		conn.SetTimeout(10 * time.Second)
		if u.Scheme == "ldap" {
			if err := conn.StartTLS(conf); err != nil {
				conn.Close()
				errs = append(errs, raw+": StartTLS: "+err.Error())
				continue
			}
		}
		if err := conn.Bind(c.BindDN, c.BindPassword); err != nil {
			conn.Close()
			// The service account is refused on every server alike.
			return nil, fmt.Errorf("%w: служебная учётка не принята: %v", ErrUnavailable, err)
		}
		return conn, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrUnavailable, strings.Join(errs, "; "))
}

// Search returns everyone the staff filter selects.
func Search(ctx context.Context, c *Config) ([]Entry, error) {
	p, ok := presets[c.Kind]
	if !ok {
		return nil, fmt.Errorf("unknown directory kind %q", c.Kind)
	}
	conn, err := dial(ctx, c)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	req := ldap.NewSearchRequest(c.BaseDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false,
		c.UserFilter, append(append([]string(nil), p.attrs...), p.cardAttrs...), nil)
	// Photos come along: a small page keeps one answer within the timeout.
	res, err := conn.SearchWithPaging(req, 100)
	if err != nil {
		if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
			// OpenLDAP отвечает так и на отсутствующий base DN, и на нехватку
			// прав: каталог не показывает того, что читать нельзя.
			return nil, fmt.Errorf("%w: base DN %q не найден, или у служебной учётки нет прав его читать", ErrUnavailable, c.BaseDN)
		}
		return nil, fmt.Errorf("%w: поиск: %v", ErrUnavailable, err)
	}
	out := make([]Entry, 0, len(res.Entries))
	for _, e := range res.Entries {
		out = append(out, toCardEntry(p, e))
	}
	return out, nil
}

// Authenticate checks a person's password. The entry is found by GUID first
// (with the service account), so a moved entry, a disabled account or one
// that left the staff filter is refused without trying the password —
// such attempts would count against their directory account. Returns the
// entry as it is now.
func Authenticate(ctx context.Context, c *Config, guid, password string) (*Entry, error) {
	if password == "" {
		// An empty password is an anonymous bind in LDAP: it "succeeds".
		return nil, ErrBadCredentials
	}
	p, ok := presets[c.Kind]
	if !ok {
		return nil, fmt.Errorf("unknown directory kind %q", c.Kind)
	}
	gf, err := p.guidFilter(guid)
	if err != nil {
		return nil, ErrBadCredentials
	}
	conn, err := dial(ctx, c)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	filter := "(&" + gf + c.UserFilter + ")"
	res, err := conn.Search(ldap.NewSearchRequest(c.BaseDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 2, 0, false,
		filter, p.attrs, nil))
	if err != nil {
		return nil, fmt.Errorf("%w: поиск сотрудника: %v", ErrUnavailable, err)
	}
	if len(res.Entries) != 1 {
		return nil, ErrBadCredentials
	}
	entry := toEntry(p, res.Entries[0])
	if entry.Disabled {
		return &entry, ErrBadCredentials
	}
	if err := conn.Bind(entry.DN, password); err != nil {
		if ldap.IsErrorWithCode(err, ldap.LDAPResultInvalidCredentials) {
			return &entry, ErrBadCredentials
		}
		return nil, fmt.Errorf("%w: вход сотрудника: %v", ErrUnavailable, err)
	}
	return &entry, nil
}

// TestResult is what the "Проверить" button shows.
type TestResult struct {
	Found  int
	Sample []Entry // the first few, to check the mapping by eye
}

// Test connects, binds the service account and runs the staff search.
func Test(ctx context.Context, c *Config) (*TestResult, error) {
	entries, err := Search(ctx, c)
	if err != nil {
		return nil, err
	}
	r := &TestResult{Found: len(entries)}
	if len(entries) > 3 {
		entries = entries[:3]
	}
	r.Sample = entries
	return r, nil
}

// Package rblwatch checks the server's outgoing IPs against DNS blacklists
// (docs/lunlun-bot-plan.md, защита п. 9). The lists are asked at their own
// name servers: Spamhaus refuses queries coming through public resolvers
// (answering 127.255.255.254), and the server resolves through Yandex and
// Google DNS.
package rblwatch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// Lists are the blacklists that matter to big mail services.
func Lists() []string {
	return []string{"zen.spamhaus.org", "bl.spamcop.net", "b.barracudacentral.org", "psbl.surriel.com", "bl.mailspike.net"}
}

// ErrRefused: the list did not answer the query (blocked resolver, rate limit).
var ErrRefused = errors.New("blacklist refused the query")

// Check asks list about ip: listed, with the answer code (127.0.0.x).
func Check(ctx context.Context, ip, list string) (bool, string, error) {
	p := net.ParseIP(ip).To4()
	if p == nil {
		return false, "", fmt.Errorf("not an IPv4 address: %q", ip)
	}
	name := fmt.Sprintf("%d.%d.%d.%d.%s", p[3], p[2], p[1], p[0], list)
	r, err := authoritative(ctx, list)
	if err != nil {
		return false, "", err
	}
	addrs, err := r.LookupHost(ctx, name)
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	for _, a := range addrs {
		if strings.HasPrefix(a, "127.255.255.") {
			return false, a, ErrRefused
		}
	}
	for _, a := range addrs {
		if strings.HasPrefix(a, "127.") {
			return true, a, nil
		}
	}
	return false, "", nil
}

// authoritative is a resolver that asks a name server of zone (or of its
// nearest parent that has NS records) directly.
func authoritative(ctx context.Context, zone string) (*net.Resolver, error) {
	var hosts []*net.NS
	z := zone
	for strings.Count(z, ".") >= 1 {
		ns, err := net.DefaultResolver.LookupNS(ctx, z)
		if err == nil && len(ns) > 0 {
			hosts = ns
			break
		}
		_, z, _ = strings.Cut(z, ".")
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("no name servers for %s", zone)
	}
	server := strings.TrimSuffix(hosts[0].Host, ".")
	d := net.Dialer{Timeout: 5 * time.Second}
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, net.JoinHostPort(server, "53"))
	}}, nil
}

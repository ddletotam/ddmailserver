package worker

import (
	"net"
	"testing"
)

func TestListedOutboundIPIsNotUsed(t *testing.T) {
	ip := net.ParseIP("178.215.144.50")
	s := &Scheduler{}
	s.SetOutboundRoutes(map[string]OutboundRoute{OutboundList: {IP: ip, Helo: "out3.lunlun.email"}})
	if s.ipListed(ip) {
		t.Fatal("no watch configured: the route must be used")
	}
	s.SetBlacklistWatch([]string{"178.215.144.50"})
	if !s.ipListed(ip) {
		t.Fatal("used before the first blacklist check")
	}
	listed := map[string]bool{"178.215.144.50": true}
	s.listedIPs.Store(&listed)
	if !s.ipListed(ip) {
		t.Fatal("a listed IP used")
	}
	clean := map[string]bool{}
	s.listedIPs.Store(&clean)
	if got, helo := s.listRoute(1); got == nil || helo != "out3.lunlun.email" {
		t.Fatal("a clean IP not used")
	}
}

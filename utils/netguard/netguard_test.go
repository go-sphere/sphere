package netguard_test

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-sphere/sphere/utils/netguard"
)

func TestDenyPrivate(t *testing.T) {
	for _, tc := range []struct {
		address string
		denied  bool
	}{
		{"1.1.1.1:443", false},
		{"172.15.255.255:80", false},
		{"[2606:4700:4700::1111]:443", false},
		{"[::ffff:1.1.1.1]:443", false},
		{"[64:ff9b::1.1.1.1]:443", false}, // NAT64 to a public address

		{"127.0.0.1:80", true},
		{"127.8.8.8:80", true},
		{"[::1]:80", true},
		{"10.0.0.1:80", true},
		{"172.16.0.1:80", true},
		{"192.168.1.1:80", true},
		{"169.254.169.254:80", true}, // cloud metadata
		{"100.100.100.200:80", true}, // cloud metadata in the CGNAT range
		{"192.0.0.192:80", true},     // cloud metadata
		{"198.18.0.1:80", true},
		{"0.0.0.0:80", true},
		{"0.1.2.3:80", true},
		{"[::]:80", true},
		{"224.0.0.1:80", true},
		{"240.0.0.1:80", true},
		{"255.255.255.255:80", true},
		{"[fc00::1]:80", true},
		{"[fe80::1]:80", true},
		{"[fe80::1%en0]:80", true},
		{"[fec0::1%en0]:80", true},
		{"[ff02::1]:80", true},
		{"[::ffff:10.0.0.1]:80", true},
		{"[::ffff:127.0.0.1]:80", true},
		{"[::127.0.0.1]:80", true},
		{"[64:ff9b::10.0.0.1]:80", true},
		{"[64:ff9b::169.254.169.254]:80", true},
		{"[64:ff9b:1::1]:80", true},
		{"[2001:0:1::1]:80", true},
		{"[2002:7f00:1::1]:80", true},
	} {
		t.Run(tc.address, func(t *testing.T) {
			err := netguard.DenyPrivate("tcp", tc.address, nil)
			if got := errors.Is(err, netguard.ErrPrivateAddress); got != tc.denied || (err != nil) != tc.denied {
				t.Fatalf("err = %v, want denied = %v", err, tc.denied)
			}
		})
	}
}

func TestDenyPrivateRefusesNonIPAddresses(t *testing.T) {
	for _, address := range []string{"", "/run/app.sock", "example.com:80", "1.1.1.1"} {
		if err := netguard.DenyPrivate("tcp", address, nil); err == nil {
			t.Errorf("%q was allowed", address)
		}
	}
}

// Through a dialer the check applies to the resolved address, so a host name
// for an internal address is refused before the server sees a connection.
func TestDenyPrivateInHTTPClient(t *testing.T) {
	reached := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer srv.Close()

	client := &http.Client{Transport: &http.Transport{
		DialContext: (&net.Dialer{Control: netguard.DenyPrivate}).DialContext,
	}}
	resp, err := client.Get(strings.Replace(srv.URL, "127.0.0.1", "localhost", 1))
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, netguard.ErrPrivateAddress) || reached {
		t.Fatalf("err = %v, server reached = %v; want ErrPrivateAddress and no request", err, reached)
	}
}

package steps

import (
	"strings"
	"testing"
)

func TestNormalizeLocalCidr(t *testing.T) {
	cases := []struct {
		in      string
		cidr    string
		ip      string
		wantErr bool
	}{
		{"10.1.116.130", "10.1.116.130/24", "10.1.116.130", false},
		{"10.1.116.130/24", "10.1.116.130/24", "10.1.116.130", false},
		{"10.1.116.130/16", "10.1.116.130/16", "10.1.116.130", false},
		{"", "", "", false},
		{"10.1.116.0", "", "", true},      // адрес сети /24
		{"10.1.116.255", "", "", true},    // broadcast /24
		{"127.0.0.1", "", "", true},       // loopback
		{"10.1.116.130/33", "", "", true}, // плохой префикс
		{"10.1.116.130/24/1", "", "", true},
		{"not-an-ip", "", "", true},
	}
	for _, tc := range cases {
		cidr, ip, err := NormalizeLocalCidr(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeLocalCidr(%q): ожидали ошибку, получили %q / %q", tc.in, cidr, ip)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeLocalCidr(%q): %v", tc.in, err)
			continue
		}
		if cidr != tc.cidr || ip != tc.ip {
			t.Errorf("NormalizeLocalCidr(%q) = %q, %q; ждали %q, %q", tc.in, cidr, ip, tc.cidr, tc.ip)
		}
	}
}

func TestRenderLocalNetworkNetplan(t *testing.T) {
	s := RenderLocalNetworkNetplan("ens6", "10.1.116.130/24", localNetworkMarker)
	if !strings.Contains(s, localNetworkMarker) {
		t.Errorf("нет маркера:\n%s", s)
	}
	for _, want := range []string{
		"network:", "version: 2", "ethernets:", "ens6:", "- 10.1.116.130/24", "optional: true",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("нет %q в netplan:\n%s", want, s)
		}
	}
	if strings.Contains(s, "gateway") || strings.Contains(s, "nameservers") {
		t.Errorf("локальный netplan не должен задавать gateway/DNS:\n%s", s)
	}
}

func TestParseLocalNetplanFile(t *testing.T) {
	s := RenderLocalNetworkNetplan("ens6", "10.1.116.129/24", localNetworkMarker)
	iface, cidr := parseLocalNetplanFile(s)
	if iface != "ens6" || cidr != "10.1.116.129/24" {
		t.Errorf("parseLocalNetplanFile = %q, %q", iface, cidr)
	}
	if !isManagedLocalNetplan(s) {
		t.Error("свой файл должен определяться как управляемый")
	}
	if isManagedLocalNetplan("network:\n  version: 2\n") {
		t.Error("ручной файл не должен считаться управляемым")
	}
}

func TestValidateLocalNetworkConflicts(t *testing.T) {
	c := &Ctx{O: &Opts{
		NetworkPool:     "172.30.0.0/16",
		NetworkReserved: []string{"172.17.0.0/16"},
	}}
	if err := validateLocalNetworkConflicts(c, "10.1.116.130/24"); err != nil {
		t.Errorf("10.1.116.0/24 не должен конфликтовать: %v", err)
	}
	if err := validateLocalNetworkConflicts(c, "172.30.1.5/24"); err == nil {
		t.Error("ожидали конфликт с networkPool 172.30.0.0/16")
	}
	if err := validateLocalNetworkConflicts(c, "172.17.1.5/24"); err == nil {
		t.Error("ожидали конфликт с reserved 172.17.0.0/16")
	}
}

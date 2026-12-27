package steps

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRenderCoreConfig(t *testing.T) {
	// swarm (networkMode=""): сетевые поля не пишутся — обратная совместимость
	s := RenderCoreConfig("SECRET", "megapolos", "PASS123", "megapolos", false, true, "", "", 24,
		DefaultCatalogURL, "", "REG_PASS")
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("невалидный JSON: %v\n%s", err, s)
	}
	if m["secret"] != "SECRET" {
		t.Errorf("secret: %v", m["secret"])
	}
	if m["connectionString"] != "postgres://megapolos:PASS123@localhost:5432/megapolos" {
		t.Errorf("connectionString: %v", m["connectionString"])
	}
	if m["useInternalCertificates"] != true || m["debug"] != false || m["noRoot"] != true {
		t.Errorf("flags: %v", m)
	}
	if m["catalogUrl"] != DefaultCatalogURL {
		t.Errorf("catalogUrl: %v (ждали %s)", m["catalogUrl"], DefaultCatalogURL)
	}
	if m["registryPassword"] != "REG_PASS" {
		t.Errorf("registryPassword: %v", m["registryPassword"])
	}
	// пустой serviceKey не должен попадать в JSON (omitempty)
	if _, ok := m["catalogServiceKey"]; ok {
		t.Errorf("catalogServiceKey не должен писаться при пустом значении: %v", m["catalogServiceKey"])
	}
}

func TestRenderCoreConfig_Catalog(t *testing.T) {
	// явный адрес не подменяется дефолтом
	s := RenderCoreConfig("S", "u", "p", "d", false, false, "", "", 24,
		"http://localhost:5000", "svc-key", "REG_PASS")
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("невалидный JSON: %v\n%s", err, s)
	}
	if m["catalogUrl"] != "http://localhost:5000" {
		t.Errorf("catalogUrl: %v", m["catalogUrl"])
	}
	if m["catalogServiceKey"] != "svc-key" {
		t.Errorf("catalogServiceKey: %v", m["catalogServiceKey"])
	}

	// пустой адрес → дефолт (пустой catalogUrl ломает App Store)
	s = RenderCoreConfig("S", "u", "p", "d", false, false, "", "", 24, "  ", "", "REG_PASS")
	m = map[string]any{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("невалидный JSON: %v\n%s", err, s)
	}
	if m["catalogUrl"] != DefaultCatalogURL {
		t.Errorf("пустой адрес должен подменяться дефолтом, получили %v", m["catalogUrl"])
	}
}

func TestRenderGUIConfig(t *testing.T) {
	s := RenderGUIConfig("http://localhost:5100")
	var m map[string]string
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("невалидный JSON: %v", err)
	}
	if m["server"] != "http://localhost:5100" {
		t.Errorf("server: %v", m["server"])
	}
}

func TestRenderCoreUnit_Root(t *testing.T) {
	u := RenderCoreUnit("/opt/megapolos/megapolos-core")
	for _, want := range []string{"User=root", "Group=root", "WorkingDirectory=/opt/megapolos/megapolos-core", "ExecStart=/usr/bin/npm run prod"} {
		if !strings.Contains(u, want) {
			t.Errorf("в юните нет %q:\n%s", want, u)
		}
	}
	if strings.Contains(u, "User=megapolos") {
		t.Error("юнит не должен работать от megapolos (spawn uid:0 → EPERM)")
	}
	if strings.Contains(u, "Requires=postgresql.service") {
		t.Error("юнит не должен иметь Requires=postgresql.service (рестарт PG убивает core)")
	}
	for _, want := range []string{"After=network-online.target postgresql.service docker.service", "Wants=network-online.target postgresql.service"} {
		if !strings.Contains(u, want) {
			t.Errorf("в юните нет %q:\n%s", want, u)
		}
	}
}

func TestRenderCoreConfigFullFields(t *testing.T) {
	s := RenderCoreConfigFull(CoreConfig{
		Secret: "S", DBUser: "u", DBPass: "p", DBName: "d",
		NetworkMode: "native", NetworkPool: "10.99.0.0/16", NodeSubnetPrefix: 24,
		NetworkReserved: []string{"172.17.0.0/16", "172.18.0.0/16"},
		VPNPool:         "10.10.0.0/16", VPNSubnetPrefix: 32, VPNUseVti: true,
		LeaveSwarm: true, LeEmail: "a@b.c", LeStaging: true,
		AcmeWebroot: "/var/www/certbot", CADir: "/etc/megapolos/ca",
		NodeMetrics: NodeMetricsConfig{Enabled: true, IntervalMs: 30000, BatchSize: 3},
		CatalogURL:  "", RegistryPassword: "REG",
	})
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("невалидный JSON: %v\n%s", err, s)
	}
	checks := map[string]any{
		"registryContainer": "docker-registry",
		"vpnPool":           "10.10.0.0/16",
		"vpnSubnetPrefix":   float64(32),
		"vpnUseVti":         true,
		"leaveSwarm":        true,
		"leEmail":           "a@b.c",
		"leStaging":         true,
		"acmeWebroot":       "/var/www/certbot",
		"caDir":             "/etc/megapolos/ca",
	}
	for k, want := range checks {
		if m[k] != want {
			t.Errorf("%s = %v, ждали %v", k, m[k], want)
		}
	}
	if _, ok := m["networkReservedSubnets"]; !ok {
		t.Errorf("нет networkReservedSubnets: %v", m)
	}
	nm, _ := m["nodeMetrics"].(map[string]any)
	if nm["enabled"] != true || nm["intervalMs"] != float64(30000) || nm["batchSize"] != float64(3) {
		t.Errorf("nodeMetrics: %v", m["nodeMetrics"])
	}
}

func TestRenderNginxSite(t *testing.T) {
	// GUI static nginx слушает 8080: 80/443 в госте занимает nginx-контейнер ноды
	s := RenderNginxSite("/opt/megapolos/megapolos-gui/build")
	if !strings.Contains(s, "listen 8080 default_server;") || !strings.Contains(s, "root /opt/megapolos/megapolos-gui/build;") {
		t.Errorf("site:\n%s", s)
	}
}

func TestTokenRegex(t *testing.T) {
	log := "  { name: 'root',\n    token: 'eyJhbGciOiJIUzI1NiJ9.abc_def-123.xyz' }\n" +
		"  { name: 'user',\n    token: 'eyJ0ZWFtIjoiZjEyMyJ9.qwe.rty' }\n"
	m := tokenRe.FindAllStringSubmatch(log, -1)
	if len(m) != 2 {
		t.Fatalf("найдено %d токенов, ждали 2", len(m))
	}
	if m[1][1] != "eyJ0ZWFtIjoiZjEyMyJ9.qwe.rty" {
		t.Errorf("последний токен: %q", m[1][1])
	}
}

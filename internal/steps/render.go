package steps

import (
	"encoding/json"
	"fmt"
	"strings"
)

// DefaultCatalogURL — публичный каталог приложений Megapolos. Записывается в
// config/config.json ядра при установке; переопределяется --catalog-url.
const DefaultCatalogURL = "https://catalog.megapolos.net"

// CoreConfig — полный набор полей config/config.json ядра.
type CoreConfig struct {
	Secret               string
	DBUser, DBPass       string
	DBName               string
	Debug                bool
	InternalCertificates bool
	NetworkMode          string
	NetworkPool          string
	NodeSubnetPrefix     int
	NetworkSubnet        string
	NetworkReserved      []string
	VPNPool              string
	VPNSubnetPrefix      int
	VPNUseVti            bool
	LeaveSwarm           bool
	LeEmail              string
	LeStaging            bool
	AcmeWebroot          string
	CADir                string
	NodeMetrics          NodeMetricsConfig
	CatalogURL           string
	CatalogServiceKey    string
	RegistryHost         string
	RegistryUser         string
	RegistryPassword     string
	RegistryContainer    string
}

// NodeMetricsConfig — блок nodeMetrics в config.json.
type NodeMetricsConfig struct {
	Enabled    bool `json:"enabled"`
	IntervalMs int  `json:"intervalMs"`
	BatchSize  int  `json:"batchSize"`
}

// RenderCoreConfig — обратно совместимая обёртка над RenderCoreConfigFull.
func RenderCoreConfig(secret, dbUser, dbPass, dbName string, debug, internalCertificates bool, networkMode, networkPool string, nodeSubnetPrefix int, catalogURL, catalogServiceKey, registryPassword string) string {
	return RenderCoreConfigFull(CoreConfig{
		Secret: secret, DBUser: dbUser, DBPass: dbPass, DBName: dbName,
		Debug: debug, InternalCertificates: internalCertificates,
		NetworkMode: networkMode, NetworkPool: networkPool,
		NodeSubnetPrefix: nodeSubnetPrefix,
		CatalogURL:       catalogURL, CatalogServiceKey: catalogServiceKey,
		RegistryPassword: registryPassword,
		NodeMetrics:      NodeMetricsConfig{Enabled: true, IntervalMs: 60000, BatchSize: 5},
	})
}

// RenderCoreConfigFull — config/config.json ядра (строгий JSON, без комментариев).
//
// networkMode/networkPool/nodeSubnetPrefix пишутся только в native-режиме —
// чтобы без явного запроса не менять прежнее поведение ядра (swarm).
//
// catalogURL: пустая строка трактуется как DefaultCatalogURL — пустой адрес в
// конфиге ломает App Store ("catalogUrl is not configured"). catalogServiceKey
// нужен только для публикации манифестов (POST /apps/publish) и пишется лишь
// при непустом значении.
func RenderCoreConfigFull(in CoreConfig) string {
	if strings.TrimSpace(in.CatalogURL) == "" {
		in.CatalogURL = DefaultCatalogURL
	}
	if strings.TrimSpace(in.RegistryHost) == "" {
		in.RegistryHost = "localhost"
	}
	if strings.TrimSpace(in.RegistryUser) == "" {
		in.RegistryUser = "megapolos"
	}
	if strings.TrimSpace(in.RegistryContainer) == "" {
		in.RegistryContainer = "docker-registry"
	}
	if strings.TrimSpace(in.AcmeWebroot) == "" {
		in.AcmeWebroot = "/var/www/certbot"
	}
	if in.VPNSubnetPrefix <= 0 {
		in.VPNSubnetPrefix = 32
	}
	if in.NodeMetrics.IntervalMs <= 0 {
		in.NodeMetrics.IntervalMs = 60000
	}
	if in.NodeMetrics.BatchSize <= 0 {
		in.NodeMetrics.BatchSize = 5
	}
	reserved := in.NetworkReserved
	if len(reserved) == 0 {
		reserved = []string{"172.17.0.0/16"}
	}

	// struct с точным порядком полей
	cfg := struct {
		Secret                 string            `json:"secret"`
		ConnectionString       string            `json:"connectionString"`
		RegistryHost           string            `json:"registryHost"`
		RegistryUser           string            `json:"registryUser"`
		RegistryPassword       string            `json:"registryPassword"`
		RegistryContainer      string            `json:"registryContainer"`
		Debug                  bool              `json:"debug"`
		UseInternalCerts       bool              `json:"useInternalCertificates"`
		NetworkMode            string            `json:"networkMode,omitempty"`
		NetworkSubnet          string            `json:"networkSubnet,omitempty"`
		NetworkPool            string            `json:"networkPool,omitempty"`
		NodeSubnetPrefix       int               `json:"nodeSubnetPrefix,omitempty"`
		NetworkReservedSubnets []string          `json:"networkReservedSubnets"`
		VPNPool                string            `json:"vpnPool,omitempty"`
		VPNSubnetPrefix        int               `json:"vpnSubnetPrefix"`
		VPNUseVti              bool              `json:"vpnUseVti"`
		LeaveSwarm             bool              `json:"leaveSwarm"`
		LeEmail                string            `json:"leEmail,omitempty"`
		LeStaging              bool              `json:"leStaging"`
		AcmeWebroot            string            `json:"acmeWebroot"`
		CADir                  string            `json:"caDir,omitempty"`
		PublicSchema           bool              `json:"publicSchema"`
		AllowUnauthorized      bool              `json:"allowUnauthorized"`
		NoRoot                 bool              `json:"noRoot"`
		CatalogURL             string            `json:"catalogUrl"`
		CatalogServiceKey      string            `json:"catalogServiceKey,omitempty"`
		NodeMetrics            NodeMetricsConfig `json:"nodeMetrics"`
	}{
		Secret:                 in.Secret,
		ConnectionString:       fmt.Sprintf("postgres://%s:%s@localhost:5432/%s", in.DBUser, in.DBPass, in.DBName),
		RegistryHost:           in.RegistryHost,
		RegistryUser:           in.RegistryUser,
		RegistryPassword:       in.RegistryPassword,
		RegistryContainer:      in.RegistryContainer,
		Debug:                  in.Debug,
		UseInternalCerts:       in.InternalCertificates,
		NetworkReservedSubnets: reserved,
		VPNPool:                strings.TrimSpace(in.VPNPool),
		VPNSubnetPrefix:        in.VPNSubnetPrefix,
		VPNUseVti:              in.VPNUseVti,
		LeaveSwarm:             in.LeaveSwarm,
		LeEmail:                strings.TrimSpace(in.LeEmail),
		LeStaging:              in.LeStaging,
		AcmeWebroot:            in.AcmeWebroot,
		CADir:                  strings.TrimSpace(in.CADir),
		PublicSchema:           false,
		AllowUnauthorized:      false,
		NoRoot:                 true, // noRoot=true безопасно и при root-запуске
		CatalogURL:             in.CatalogURL,
		CatalogServiceKey:      strings.TrimSpace(in.CatalogServiceKey),
		NodeMetrics:            in.NodeMetrics,
	}
	if in.NetworkMode == "native" {
		netSubnet := "172.20.0.0/16"
		if in.NetworkSubnet != "" {
			netSubnet = in.NetworkSubnet
		} else if in.NetworkPool != "" {
			// Первый блок пула = подсеть ядра; ноды получают свои из пула (F1).
			netSubnet = in.NetworkPool
		}
		cfg.NetworkMode = "native"
		cfg.NetworkSubnet = netSubnet
		cfg.NetworkPool = in.NetworkPool
		cfg.NodeSubnetPrefix = in.NodeSubnetPrefix
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return string(b) + "\n"
}

// RenderNetmodeDropin — systemd drop-in для ядра: фиксирует сетевой режим и
// пул подсетей в окружении сервиса. Отдельный файл переживает перезапись
// основного юнита установщиком (systemdStep) и подхватывается при рестарте.
func RenderNetmodeDropin(networkMode, networkPool string, nodeSubnetPrefix int) string {
	var b strings.Builder
	b.WriteString("# Megapolos: сетевой режим (генерируется установщиком)\n")
	b.WriteString("[Service]\n")
	fmt.Fprintf(&b, "Environment=MEGAPOLOS_NETWORK_MODE=%s\n", networkMode)
	if networkPool != "" {
		fmt.Fprintf(&b, "Environment=MEGAPOLOS_NETWORK_POOL=%s\n", networkPool)
	}
	fmt.Fprintf(&b, "Environment=MEGAPOLOS_NODE_SUBNET_PREFIX=%d\n", nodeSubnetPrefix)
	return b.String()
}

// RenderGUIConfig — public/config/config.json фронта (читается в рантайме).
func RenderGUIConfig(apiURL string) string {
	b, _ := json.Marshal(map[string]string{"server": apiURL})
	return string(b) + "\n"
}

// RenderCoreUnit — systemd-юнит ядра. Сервис обязан работать от root:
// платформа делает spawn(..., uid: 0) для shell/ansible (Process.ts),
// непривилегированному юзеру ядро возвращает EPERM.
func RenderCoreUnit(coreDir string) string {
	return fmt.Sprintf(`[Unit]
Description=Megapolos Core (GraphQL API :5100)
After=network-online.target postgresql.service docker.service
Wants=network-online.target postgresql.service

[Service]
Type=simple
User=root
Group=root
WorkingDirectory=%s
ExecStart=/usr/bin/npm run prod
Restart=on-failure
RestartSec=5
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
`, coreDir)
}

// RenderNginxSite — nginx-конфиг GUI.
// GUI static nginx слушает 8080/4443: порты 80/443 в госте занимает
// nginx-контейнер ноды (платформа, INIT) — там живут api. и app-виртхосты.
func RenderNginxSite(guiBuildDir string) string {
	return fmt.Sprintf(`server {
    listen 8080 default_server;
    root %s;
    index index.html;
    client_max_body_size 10g;
    location / { try_files $uri $uri/ /index.html; }
}
`, guiBuildDir)
}

// RenderNginxSiteTLS — GUI по HTTPS (443) сертификатом Megapolos Root CA.
// :80 остаётся открытым (curl/health), без редиректа — внешний порт
// проброса известен только хосту, редирект сломал бы его.
func RenderNginxSiteTLS(guiBuildDir, crt, key string) string {
	return fmt.Sprintf(`server {
    listen 8080 default_server;
    listen 4443 ssl default_server;
    server_name _;

    ssl_certificate     %s;
    ssl_certificate_key %s;

    root %s;
    index index.html;
    client_max_body_size 10g;
    location / { try_files $uri $uri/ /index.html; }
}
`, crt, key, guiBuildDir)
}

// RenderAptProxy — apt-конфиг с прокси-кэшем и короткими таймаутами (сеть флакает).
func RenderAptProxy(proxy string) string {
	return fmt.Sprintf(`Acquire::http::Proxy "%s";
Acquire::http::Timeout "15";
Acquire::https::Timeout "15";
Acquire::Retries "1";
`, proxy)
}

// RenderSshdDropin — разрешение root-входа по паролю (для себя-ноды).
func RenderSshdDropin() string {
	return "PermitRootLogin yes\nPasswordAuthentication yes\n"
}

// RenderSudoers — sudo без пароля сервисному юзеру (ansible become: yes).
func RenderSudoers(user string) string {
	return fmt.Sprintf("%s ALL=(ALL) NOPASSWD:ALL\n", user)
}

// RenderMotd — приветствие после установки.
func RenderMotd(token, apiURL, guiURL string) string {
	guiLine := "  GUI:        " + guiURL
	if guiURL == "" {
		guiLine = "  GUI:        (отключён)"
	}
	return fmt.Sprintf(`
  Megapolos установлен.
%s
  API:        %s
  Root-токен: %s
  (токен также в /root/megapolos-token.txt)

`, guiLine, apiURL, token)
}
